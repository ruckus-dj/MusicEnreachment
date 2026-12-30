package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var ErrMusicBrainzConfigurationMissing = errors.New("MusicBrainz provider configuration is not saved")
var ErrMusicBrainzMetadataFresh = errors.New("MusicBrainz metadata is already fresh")
var ErrMusicBrainzMetadataCooling = errors.New("MusicBrainz metadata refresh is cooling down")

// ErrInvalidArtistDiscographyEvidence identifies a structurally incomplete
// browse, as distinct from transport and configuration failures.
var ErrInvalidArtistDiscographyEvidence = mbcatalog.ErrInvalidArtistDiscographyEvidence
var errArtistDiscographyYield = errors.New("artist discography yielded to pending provider work")

// ProviderFetchService performs only caller-requested MusicBrainz network
// operations. Cache reads are separate and never trigger a refresh.
type ProviderFetchService struct {
	registry   *settings.Registry
	factory    *ProviderFactory
	cache      *persistence.ProviderCacheRepository
	now        func() time.Time
	operations durableProviderOperationRepository
	river      persistence.RiverInserter
	fetchGate  providerFetchGate
}

type durableProviderOperationRepository interface {
	identificationRepository
	CreateOperationAndEnqueue(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) error
	StartOrReuseAcoustIDLookup(context.Context, uuid.UUID, bool, persistence.RiverInserter, *river.InsertOpts, persistence.AcoustIDOperationBuilder) (*persistence.Operation, error)
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ClaimProviderOperationDelivery(context.Context, uuid.UUID, int, int64) (int64, bool, error)
}

// activeProviderOperationStarter atomically starts or reuses a durable request
// so concurrent explicit actions share one delivery.
type activeProviderOperationStarter interface {
	StartOrReuseActiveProviderOperation(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs) (*persistence.Operation, error)
}

type musicBrainzTTLStarter interface {
	AdmitMusicBrainzTTL(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs, time.Duration, time.Time, int) (persistence.MusicBrainzTTLAdmission, error)
}

const (
	AcoustIDFetchQueue = "provider-acoustid"

	acoustIDLookupOperationKind = "provider_acoustid_lookup"

	// artistDiscographyOperationKind reuses the single artist-release browse
	// operation kind. The intent flag selects the compound, multi-page fetch so
	// existing operation routing, retry and delivery fencing keep working.
	artistDiscographyOperationKind = "provider_artist_release_browse"
)

func acoustIDFetchInsertOpts() *river.InsertOpts {
	return &river.InsertOpts{Queue: AcoustIDFetchQueue}
}

// ProviderFetchOperationArgs intentionally contains no request data or credentials.
// Workers reload the typed intent and captured source configuration from operation.
type ProviderFetchOperationArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
	// Discography disables the ordinary River deadline for a compound
	// multi-page artist fetch, mirroring the background artwork worker.
	Discography bool `json:"discography,omitempty"`
}

func (ProviderFetchOperationArgs) Kind() string { return "provider_fetch_v1" }

func (ProviderFetchOperationArgs) KindAliases() []string {
	return []string{persistence.MusicBrainzTTLBackgroundJobKind}
}

func (ProviderFetchOperationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: persistence.MusicBrainzFetchQueue}
}

// MusicBrainzTTLBackgroundArgs uses the same worker but cannot claim the
// slot reserved for foreground lookups in the shared queue.
type MusicBrainzTTLBackgroundArgs ProviderFetchOperationArgs

func (MusicBrainzTTLBackgroundArgs) Kind() string { return persistence.MusicBrainzTTLBackgroundJobKind }

func (MusicBrainzTTLBackgroundArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: persistence.MusicBrainzFetchQueue, Priority: 4}
}

type providerFetchIntent struct {
	MediaCutoff   *time.Time `json:"media_cutoff,omitempty"`
	SchemaVersion int        `json:"schema_version"`
	Query         string     `json:"query,omitempty"`
	MBID          string     `json:"mbid,omitempty"`
	Offset        int        `json:"offset,omitempty"`
	Limit         int        `json:"limit,omitempty"`
	// Discography marks the compound artist-release browse that records the
	// complete discography instead of caching one page. It reuses the artist
	// release browse operation kind so no new River or operation schema exists.
	Discography bool `json:"discography,omitempty"`
	// TTLRefresh is distinct from an explicit forced provider lookup.
	TTLRefresh bool `json:"ttl_refresh,omitempty"`
	// InitialAcquisition requires a canonical direct release card, not merely
	// a successful legacy raw cache response.
	InitialAcquisition bool `json:"initial_acquisition,omitempty"`
	// RematchCandidate requires a fresh direct release or artist observation.
	RematchCandidate bool `json:"rematch_candidate,omitempty"`
	// Published catalog lookup has no incumbent MBID or rematch authority.
	CatalogMatchReleaseID *uuid.UUID                             `json:"catalog_match_release_id,omitempty"`
	CatalogMatchRefresh   *persistence.CatalogMatchRefreshIntent `json:"catalog_match_refresh,omitempty"`
	RecordingIdentity     *persistence.RecordingIdentityIntent   `json:"recording_identity,omitempty"`
}

func NewProviderFetchService(registry *settings.Registry, factory *ProviderFactory, cache *persistence.ProviderCacheRepository) *ProviderFetchService {
	return &ProviderFetchService{registry: registry, factory: factory, cache: cache, now: time.Now}
}

// WithDurableOperations enables explicit provider requests to be admitted as
// durable operations. The cache-only CachedResponse API remains independent.
func (service *ProviderFetchService) WithDurableOperations(repository durableProviderOperationRepository, client persistence.RiverInserter) *ProviderFetchService {
	service.operations, service.river = repository, client
	return service
}

// PrepareOperation validates and captures an explicit provider request without
// enqueueing it. Coordinators use this to create the provider operation and
// their own durable plan in one transaction.
func (service *ProviderFetchService) PrepareOperation(ctx context.Context, kind, queryOrMBID string, offset, limit int, explicitRefresh bool) (*persistence.Operation, error) {
	source, err := service.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		return nil, err
	}
	return prepareMusicBrainzOperation(source, kind, queryOrMBID, offset, limit, explicitRefresh)
}

func prepareMusicBrainzOperation(source persistence.AutomaticFallbackProviderSource, kind, queryOrMBID string, offset, limit int, explicitRefresh bool) (*persistence.Operation, error) {
	intent := providerFetchIntent{SchemaVersion: 1}
	var key string
	switch kind {
	case "artist_lookup":
		intent.MBID = strings.ToLower(strings.TrimSpace(queryOrMBID))
		if !validProviderMBID(intent.MBID) || offset != 0 || limit != 0 {
			return nil, fmt.Errorf("invalid MusicBrainz artist id")
		}
		key = mbcatalog.LookupKey("artist", intent.MBID)
	case "release_lookup":
		intent.MBID = strings.ToLower(strings.TrimSpace(queryOrMBID))
		if !validProviderMBID(intent.MBID) {
			return nil, fmt.Errorf("invalid MusicBrainz release id")
		}
		key = mbcatalog.LookupKey("release", intent.MBID)
	case "recording_lookup":
		intent.MBID = strings.ToLower(strings.TrimSpace(queryOrMBID))
		if !validProviderMBID(intent.MBID) {
			return nil, fmt.Errorf("invalid MusicBrainz recording id")
		}
		key = mbcatalog.LookupKey("recording", intent.MBID)
	case "release_summary":
		if !validProviderMBID(queryOrMBID) || offset != 0 || limit < 1 || limit > 100 {
			return nil, fmt.Errorf("invalid MusicBrainz release summary parameters")
		}
		// A one-item discovery page has the same delivery and replay fences as
		// text search, but can never share a key with a query or a full lookup.
		kind = "release_search"
		intent.MBID, intent.Limit = queryOrMBID, limit
		key = "release-search:edition:" + intent.MBID
	case "release_search":
		if strings.TrimSpace(queryOrMBID) == "" || offset < 0 || limit < 1 || limit > 100 {
			return nil, fmt.Errorf("invalid MusicBrainz search parameters")
		}
		intent.Query, intent.Offset, intent.Limit = queryOrMBID, offset, limit
		key = mbcatalog.SearchKey("release", offset, limit, queryOrMBID)
	case "recording_search":
		if strings.TrimSpace(queryOrMBID) == "" || offset < 0 || limit < 1 || limit > 100 {
			return nil, fmt.Errorf("invalid MusicBrainz search parameters")
		}
		intent.Query, intent.Offset, intent.Limit = queryOrMBID, offset, limit
		key = mbcatalog.SearchKey("recording", offset, limit, queryOrMBID)
	case "artist_search":
		query := strings.TrimSpace(queryOrMBID)
		if query == "" || offset < 0 || limit < 1 || limit > 100 {
			return nil, fmt.Errorf("invalid MusicBrainz search parameters")
		}
		intent.Query, intent.Offset, intent.Limit = query, offset, limit
		key = mbcatalog.SearchKey("artist", offset, limit, query)
	case "artist_release_browse":
		intent.MBID = strings.ToLower(strings.TrimSpace(queryOrMBID))
		if !validProviderMBID(intent.MBID) || offset < 0 || limit < 1 || limit > 100 {
			return nil, fmt.Errorf("invalid MusicBrainz artist browse parameters")
		}
		intent.Offset, intent.Limit = offset, limit
		key = mbcatalog.ArtistReleaseBrowseKey(intent.MBID, offset, limit)
	case "artist_discography":
		intent.MBID = strings.ToLower(strings.TrimSpace(queryOrMBID))
		if !validProviderMBID(intent.MBID) || offset != 0 || limit != mbcatalog.ArtistDiscographyPageSize {
			return nil, fmt.Errorf("invalid MusicBrainz artist discography parameters")
		}
		intent.Offset, intent.Limit, intent.Discography = offset, limit, true
		key = mbcatalog.ArtistDiscographyKey(intent.MBID)
	default:
		return nil, fmt.Errorf("unsupported provider operation")
	}
	snapshot, err := json.Marshal(intent)
	if err != nil {
		return nil, fmt.Errorf("encode provider operation intent: %w", err)
	}
	operationKind := "provider_" + kind
	if intent.Discography {
		operationKind = artistDiscographyOperationKind
	}
	identity, cacheKey, sourceID := source.ConfigurationIdentity, key, source.ID
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: operationKind, State: "queued", Stage: "queued", InputSnapshot: snapshot,
		ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity,
		ProviderID: &source.ProviderID, ProviderEndpoint: source.Endpoint,
		ProviderCacheKey: &cacheKey, ProviderExplicitRefresh: explicitRefresh,
	}
	return operation, nil
}

// ResolveCurrentMusicBrainzSource captures the saved source identity without
// preparing a provider request or performing network I/O.
func (service *ProviderFetchService) ResolveCurrentMusicBrainzSource(ctx context.Context) (persistence.AutomaticFallbackProviderSource, error) {
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return persistence.AutomaticFallbackProviderSource{}, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	return service.resolveMusicBrainzSource(ctx, config)
}

func (service *ProviderFetchService) resolveMusicBrainzSource(ctx context.Context, config settings.MusicBrainzConfig) (persistence.AutomaticFallbackProviderSource, error) {
	if config.Identity == "" {
		return persistence.AutomaticFallbackProviderSource{}, ErrMusicBrainzConfigurationMissing
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return persistence.AutomaticFallbackProviderSource{}, err
	}
	return persistence.AutomaticFallbackProviderSource{ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity}, nil
}

// StartProviderOperation records a bounded lookup or search request atomically
// with its River delivery. A missing successful cache entry is fetched on the
// worker; setting explicitRefresh requests an intentional refresh.
func (service *ProviderFetchService) StartProviderOperation(ctx context.Context, kind, queryOrMBID string, offset, limit int, explicitRefresh bool) (*persistence.Operation, error) {
	if service.operations == nil || service.river == nil {
		return nil, fmt.Errorf("durable provider operations are unavailable")
	}
	operation, err := service.PrepareOperation(ctx, kind, queryOrMBID, offset, limit, explicitRefresh)
	if err != nil {
		return nil, err
	}
	if err := service.operations.CreateOperationAndEnqueue(ctx, operation, service.river, ProviderFetchOperationArgs{OperationID: operation.ID}, nil); err != nil {
		return nil, err
	}
	return operation, nil
}

// StartMusicBrainzRematchCandidate acquires an exact release independently of
// any local release binding. The caller is responsible for authorizing scope.
func (service *ProviderFetchService) StartMusicBrainzRematchCandidate(ctx context.Context, localID, oldMBID, mbid uuid.UUID) (*persistence.Operation, error) {
	return service.startRematchCandidate(ctx, localID, oldMBID, mbid, nil)
}

func (service *ProviderFetchService) startRematchCandidate(ctx context.Context, localID, oldMBID, mbid uuid.UUID, config *settings.MusicBrainzConfig) (*persistence.Operation, error) {
	if localID == uuid.Nil || oldMBID == uuid.Nil || mbid == uuid.Nil || oldMBID == mbid {
		return nil, errors.New("invalid MusicBrainz release id")
	}
	starter, ok := service.operations.(activeProviderOperationStarter)
	if !ok || service.river == nil {
		return nil, errors.New("durable provider operations are unavailable")
	}
	var source persistence.AutomaticFallbackProviderSource
	var err error
	if config == nil {
		source, err = service.ResolveCurrentMusicBrainzSource(ctx)
	} else {
		source, err = service.resolveMusicBrainzSource(ctx, *config)
	}
	if err != nil {
		return nil, err
	}
	operation, err := prepareMusicBrainzOperation(source, "release_lookup", mbid.String(), 0, 0, false)
	if err != nil {
		return nil, err
	}
	operation.InputSnapshot, err = json.Marshal(providerFetchIntent{SchemaVersion: 1, MBID: mbid.String(), RematchCandidate: true})
	if err != nil {
		return nil, fmt.Errorf("encode provider operation intent: %w", err)
	}
	operation.RematchAdmission = &persistence.LibraryReleaseRematchAdmission{LocalReleaseID: localID, OldMBID: oldMBID}
	return starter.StartOrReuseActiveProviderOperation(ctx, operation, service.river, ProviderFetchOperationArgs{OperationID: operation.ID})
}

// StartMusicBrainzEntityRematchCandidate acquires an exact artist
// after the repository reauthorizes the unresolved local binding.
func (service *ProviderFetchService) StartMusicBrainzEntityRematchCandidate(ctx context.Context, kind string, localID, oldMBID, targetMBID uuid.UUID) (*persistence.Operation, error) {
	if !validMusicBrainzEntityRematch(kind, localID, oldMBID, targetMBID) {
		return nil, errors.New("invalid MusicBrainz entity rematch selection")
	}
	starter, ok := service.operations.(activeProviderOperationStarter)
	if !ok || service.river == nil {
		return nil, errors.New("durable provider operations are unavailable")
	}
	operation, err := service.PrepareOperation(ctx, kind+"_lookup", targetMBID.String(), 0, 0, false)
	if err != nil {
		return nil, err
	}
	operation.InputSnapshot, err = json.Marshal(providerFetchIntent{SchemaVersion: 1, MBID: targetMBID.String(), RematchCandidate: true})
	if err != nil {
		return nil, fmt.Errorf("encode provider operation intent: %w", err)
	}
	operation.EntityRematchAdmission = &persistence.LibraryMusicBrainzEntityRematchAdmission{Kind: kind, LocalID: localID, OldMBID: oldMBID}
	return starter.StartOrReuseActiveProviderOperation(ctx, operation, service.river, ProviderFetchOperationArgs{OperationID: operation.ID})
}

// StartRecordingIdentityLookup only acquires evidence. A subsequent preview
// must read the stored card independently of the operation's terminal state.
func (service *ProviderFetchService) StartRecordingIdentityLookup(ctx context.Context, i persistence.RecordingIdentityIntent) (*persistence.Operation, error) {
	if i.Provider != "musicbrainz" || i.ReleaseID == uuid.Nil || i.RecordingID == uuid.Nil ||
		i.CurrentID == uuid.Nil || i.TargetID == uuid.Nil || i.CurrentID == i.TargetID {
		return nil, persistence.ErrRecordingIdentityInvalid
	}
	starter, ok := service.operations.(activeProviderOperationStarter)
	if !ok || service.river == nil {
		return nil, errors.New("durable provider operations are unavailable")
	}
	op, err := service.PrepareOperation(ctx, "recording_lookup", i.TargetID.String(), 0, 0, false)
	if err != nil {
		return nil, err
	}
	op.InputSnapshot, err = json.Marshal(providerFetchIntent{SchemaVersion: 1, MBID: i.TargetID.String(), RecordingIdentity: &i})
	if err != nil {
		return nil, err
	}
	result, err := starter.StartOrReuseActiveProviderOperation(ctx, op, service.river, ProviderFetchOperationArgs{OperationID: op.ID})
	if deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err)) {
		return nil, persistence.ErrRecordingIdentityStale
	}
	return result, err
}

// StartMusicBrainzReleaseRefresh admits a release lookup using the MBID resolved
// from a local binding. The binding is revalidated transactionally by the
// repository before the durable provider job is inserted.
func (service *ProviderFetchService) StartMusicBrainzReleaseRefresh(ctx context.Context, releaseID uuid.UUID, mbid string) (*persistence.Operation, error) {
	if service.operations == nil || service.river == nil {
		return nil, fmt.Errorf("durable provider operations are unavailable")
	}
	starter, ok := service.operations.(musicBrainzTTLStarter)
	if !ok {
		return nil, errors.New("MusicBrainz TTL admission is unavailable")
	}
	operation, err := service.PrepareOperation(ctx, "release_lookup", mbid, 0, 0, false)
	if err != nil {
		return nil, err
	}
	operation.MusicBrainzReleaseBinding = &persistence.MusicBrainzReleaseBinding{LocalReleaseID: releaseID, MBID: strings.ToLower(mbid)}
	var intent providerFetchIntent
	if err := json.Unmarshal(operation.InputSnapshot, &intent); err != nil {
		return nil, err
	}
	intent.TTLRefresh = true
	operation.InputSnapshot, err = json.Marshal(intent)
	if err != nil {
		return nil, err
	}
	hours, err := service.registry.GetMusicBrainzMetadataTTLHours(ctx)
	if err != nil {
		return nil, err
	}
	for {
		result, err := starter.AdmitMusicBrainzTTL(ctx, operation, service.river, ProviderFetchOperationArgs{OperationID: operation.ID}, time.Duration(hours)*time.Hour, service.now().UTC(), 1)
		if err != nil {
			return nil, err
		}
		switch result.Status {
		case persistence.MusicBrainzTTLAdmitted, persistence.MusicBrainzTTLReused:
			return result.Operation, nil
		case persistence.MusicBrainzTTLFresh:
			return nil, ErrMusicBrainzMetadataFresh
		case persistence.MusicBrainzTTLCooling:
			return nil, ErrMusicBrainzMetadataCooling
		case persistence.MusicBrainzTTLDeferred:
			// Wait outside the transaction. Recheck binding, configuration,
			// freshness and cooldown before admitting independent work.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		default:
			return nil, errors.New("invalid MusicBrainz TTL admission result")
		}
	}
}

func validProviderMBID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed != uuid.Nil && strings.EqualFold(value, parsed.String())
}

// Only a fully validated compound intent bypasses the local cache-key gate;
// ordinary browse pages still acquire the gate.
func isCompoundDiscographyOperation(operation *persistence.Operation) bool {
	if operation.Kind != artistDiscographyOperationKind || operation.ProviderSourceID == nil || *operation.ProviderSourceID == uuid.Nil ||
		operation.ProviderConfigurationIdentity == nil || *operation.ProviderConfigurationIdentity == "" || operation.ProviderCacheKey == nil {
		return false
	}
	var intent providerFetchIntent
	decoder := json.NewDecoder(strings.NewReader(string(operation.InputSnapshot)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&intent) != nil || intent.SchemaVersion != 1 || !intent.Discography ||
		intent.Query != "" || intent.Offset != 0 || intent.Limit != mbcatalog.ArtistDiscographyPageSize || decoder.Decode(new(any)) != io.EOF {
		return false
	}
	artist := strings.ToLower(strings.TrimSpace(intent.MBID))
	return validProviderMBID(artist) && *operation.ProviderCacheKey == mbcatalog.ArtistDiscographyKey(artist)
}

// ExecuteDurableOperation reloads immutable intent from persistence and only
// applies provider data while the saved configuration/source fence still matches.
func (service *ProviderFetchService) ExecuteDurableOperation(ctx context.Context, operations *Operations, id uuid.UUID, jobID int64) error {
	return service.ExecuteDurableOperationDelivery(ctx, operations, id, jobID, 0, 0)
}

// ExecuteDurableOperationDelivery fences one physical delivery of the operation.
func (service *ProviderFetchService) ExecuteDurableOperationDelivery(ctx context.Context, operations *Operations, id uuid.UUID, jobID int64, riverAttempt, riverMaxAttempts int) error {
	operation, err := service.operations.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	if operation.RiverJobID == nil || *operation.RiverJobID != jobID || operation.State == "succeeded" || operation.State == "failed" {
		return nil
	}
	if operation.MandatoryArtistSearch {
		return service.executeMandatoryArtistSearch(ctx, operations, operation, jobID, riverAttempt)
	}
	if operation.State == "running" && savedCatalogMatchResponse(operation) {
		return operations.SucceedForProviderDelivery(ctx, operation, operation.ProviderExecutionEpoch, "provider_response_saved")
	}
	compoundDiscography := isCompoundDiscographyOperation(operation)
	boundedLookup := isDirectMusicBrainzLookupKind(operation.Kind) && riverAttempt > 0 && riverMaxAttempts > 0
	if operation.Kind != acoustIDLookupOperationKind && operation.ProviderSourceID != nil && operation.ProviderConfigurationIdentity != nil &&
		operation.ProviderCacheKey != nil && !mbcatalog.IsDiscoveryKey(*operation.ProviderCacheKey) && !compoundDiscography {
		key := providerFetchKey{*operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, *operation.ProviderCacheKey}
		release, err := service.fetchGate.acquire(ctx, key)
		if err != nil {
			return err
		}
		defer release()
		if delay := service.fetchGate.cooldownRemaining(key); delay > 0 && !boundedLookup {
			if !musicbrainz.HasDelivery(ctx) {
				return ErrMusicBrainzMetadataCooling
			}
			ctx = musicbrainz.WithRequestLimits(ctx, 0, time.Time{}, operations.now().Add(delay))
		}
	}
	epoch, claimed, err := service.operations.ClaimProviderOperationDelivery(ctx, id, operation.Attempt, jobID)
	if err != nil {
		return err
	}
	if !claimed {
		// The response may have committed between GetOperation and the
		// conditional claim. Finish only the delivery that owns that ACK.
		if catalogMatchDelivery(operation) {
			current, err := service.operations.GetOperation(ctx, id)
			if err != nil {
				return err
			}
			if current.RiverJobID != nil && *current.RiverJobID == jobID && current.Attempt == operation.Attempt &&
				savedCatalogMatchResponse(current) {
				switch current.State {
				case "succeeded", "failed":
					return nil
				case "running":
					return operations.SucceedForProviderDelivery(ctx, current, current.ProviderExecutionEpoch, "provider_response_saved")
				}
			}
		}
		return fmt.Errorf("provider operation delivery is already claimed")
	}
	delivery := provideractivity.Delivery{OperationID: operation.ID, RiverJobID: jobID, Attempt: riverAttempt, ExecutionEpoch: epoch}
	ctx = provideractivity.WithDelivery(ctx, delivery)
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageReadingCache)
	defer provideractivity.ClearDelivery(delivery)
	if operation.Kind == acoustIDLookupOperationKind {
		return service.executeAcoustIDOperation(ctx, operations, operation, epoch, jobID)
	}
	if operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, fmt.Errorf("provider operation intent is incomplete"))
	}
	var intent providerFetchIntent
	decoder := json.NewDecoder(strings.NewReader(string(operation.InputSnapshot)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil || intent.SchemaVersion != 1 {
		return service.failProviderOperation(ctx, operations, operation, epoch, fmt.Errorf("provider operation intent is invalid"))
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return service.failProviderOperation(ctx, operations, operation, epoch, fmt.Errorf("provider operation intent has trailing data"))
	}
	rematchKind := strings.TrimSuffix(strings.TrimPrefix(operation.Kind, "provider_"), "_lookup")
	if id := intent.CatalogMatchReleaseID; id != nil && (*id == uuid.Nil || intent.RematchCandidate || operation.Kind != "provider_release_lookup") {
		return service.failProviderOperation(ctx, operations, operation, epoch, errors.New("invalid catalog match lookup"))
	}
	refresh := intent.CatalogMatchRefresh
	if refresh != nil && (operation.Kind != "provider_release_lookup" || intent.RematchCandidate ||
		(refresh.Authority != "standard" && refresh.Authority != "accepted") ||
		!operation.ProviderExplicitRefresh || intent.TTLRefresh || intent.InitialAcquisition ||
		*operation.ProviderCacheKey != "release-lookup:"+intent.MBID ||
		intent.CatalogMatchReleaseID != nil || operation.ID != catalogRefreshOperationID(refresh.RequestID)) {
		return service.failProviderOperation(ctx, operations, operation, epoch, persistence.ErrCatalogMatchStale)
	}
	recording := intent.RecordingIdentity
	if recording != nil && (operation.Kind != "provider_recording_lookup" || intent.RematchCandidate ||
		intent.MBID != recording.TargetID.String() || recording.Provider != "musicbrainz") {
		return service.failProviderOperation(ctx, operations, operation, epoch, persistence.ErrRecordingIdentityInvalid)
	}
	requireFreshCard := intent.RematchCandidate || intent.CatalogMatchReleaseID != nil || refresh != nil || recording != nil
	if requireFreshCard && (intent.TTLRefresh || intent.InitialAcquisition || intent.Discography ||
		intent.Query != "" || intent.Offset != 0 || intent.Limit != 0 || operation.ProviderExplicitRefresh != (refresh != nil) ||
		(rematchKind != "release" && rematchKind != "artist" && recording == nil) ||
		operation.Kind != "provider_"+rematchKind+"_lookup" || !validProviderMBID(intent.MBID) ||
		*operation.ProviderCacheKey != mbcatalog.LookupKey(rematchKind, intent.MBID)) {
		return service.failProviderOperation(ctx, operations, operation, epoch, errors.New("invalid rematch candidate intent"))
	}
	if intent.Discography {
		if !compoundDiscography {
			return service.failProviderOperation(ctx, operations, operation, epoch, fmt.Errorf("provider operation intent is invalid"))
		}
		return service.executeArtistDiscographyOperation(ctx, operations, operation, epoch, intent.MBID, intent.TTLRefresh)
	}
	if err := operations.RunningForProviderDelivery(ctx, operation, epoch, "fetching_provider"); err != nil {
		return err
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if config.Identity != *operation.ProviderConfigurationIdentity {
		return service.failProviderOperation(ctx, operations, operation, epoch, errProviderConfigurationChanged)
	}
	if intent.InitialAcquisition {
		if intent.TTLRefresh || operation.Kind != "provider_release_lookup" || !validProviderMBID(intent.MBID) ||
			*operation.ProviderCacheKey != mbcatalog.LookupKey("release", intent.MBID) {
			return service.failProviderOperation(ctx, operations, operation, epoch, errors.New("invalid initial acquisition intent"))
		}
		source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
		if err != nil || source.ID != *operation.ProviderSourceID {
			return service.failProviderOperation(ctx, operations, operation, epoch, errProviderConfigurationChanged)
		}
		data, err := service.cache.ReadCanonicalMatchingData(ctx, persistence.MatchingCanonicalScope{
			ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity,
		}, []persistence.MatchingCanonicalKey{{Kind: "release", MBID: intent.MBID}}, nil)
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if len(data.Missing) == 0 {
			return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_cache_reused")
		}
	}
	succeed := func(stage string) error {
		return operations.SucceedForProviderDelivery(ctx, operation, epoch, stage)
	}
	artistResponseKind := operation.Kind == "provider_artist_lookup" || operation.Kind == "provider_artist_search" ||
		operation.Kind == "provider_artist_release_browse" || operation.Kind == "provider_release_lookup"
	artistDelivery := persistence.ProviderDeliveryFence{
		OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch,
	}
	if artistResponseKind && !intent.InitialAcquisition && !requireFreshCard {
		replayed, err := service.cache.ReplayMatchingArtistResponse(ctx, artistDelivery)
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if replayed {
			return succeed("provider_result_reused")
		}
	}
	var fallbackReleaseLookup bool
	if operation.Kind == "provider_release_search" || operation.Kind == "provider_recording_search" ||
		operation.Kind == "provider_release_lookup" && refresh == nil {
		receipt, direct, err := service.cache.ReplayAutomaticFallbackSearchReceipt(ctx, artistDelivery)
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if receipt != nil {
			return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_fallback_result_reused")
		}
		fallbackReleaseLookup = direct
	}
	if operation.Kind == "provider_recording_search" {
		captured, err := service.cache.HasCapturedLibraryRecordingSearchResult(ctx, artistDelivery)
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if captured {
			err := operations.succeedLibraryRecordingReplay(ctx, operation, epoch, "provider_result_reused")
			if errors.Is(err, persistence.ErrLibraryRecordingSearchConfigurationChanged) || errors.Is(err, persistence.ErrLibraryRecordingSearchCacheUnavailable) {
				return service.failProviderOperation(ctx, operations, operation, epoch, err)
			}
			return err
		}
	}
	if operation.Kind == "provider_release_lookup" && !intent.InitialAcquisition && !requireFreshCard {
		captured, err := service.cache.ReplayManualLookupCapture(ctx, artistDelivery)
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if captured {
			return succeed("provider_result_reused")
		}
	}
	if operation.Kind == "provider_artist_search" || operation.Kind == "provider_release_search" || operation.Kind == "provider_artist_release_browse" {
		captured, err := service.cache.HasCapturedManualPickerSearchResult(ctx, persistence.ProviderDeliveryFence{
			OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch,
		})
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if captured {
			return succeed("provider_result_reused")
		}
	}
	if !persistence.MusicBrainzReplayOnly(ctx) && !fallbackReleaseLookup && !intent.TTLRefresh && !intent.InitialAcquisition && !requireFreshCard &&
		!mbcatalog.IsDiscoveryKey(*operation.ProviderCacheKey) {
		response, err := service.cache.GetCurrentCachedResponse(ctx, *operation.ProviderSourceID, *operation.ProviderCacheKey, *operation.ProviderConfigurationIdentity)
		if err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		cacheUsable := response != nil && len(response.Payload) != 0 && !operation.ProviderExplicitRefresh
		if cacheUsable && intent.MediaCutoff != nil {
			checked, err := service.cache.MusicBrainzCardCheckedAt(ctx, *operation.ProviderSourceID, config.Identity, rematchKind, intent.MBID)
			if err != nil {
				return err
			}
			var fields struct {
				Relations []json.RawMessage `json:"relations"`
			}
			cacheUsable = checked != nil && checked.After(*intent.MediaCutoff) &&
				json.Unmarshal(response.Payload, &fields) == nil && fields.Relations != nil
		}
		if cacheUsable {
			switch operation.Kind {
			case "provider_release_lookup":
				cacheUsable = musicbrainz.ValidateLookupPayload("release", intent.MBID, response.Payload) == nil
			case "provider_recording_lookup":
				cacheUsable = musicbrainz.ValidateLookupPayload("recording", intent.MBID, response.Payload) == nil
				if cacheUsable {
					cacheUsable, err = service.cache.CanReuseRecordingLookupForMatching(ctx, operation.ID, response, intent.MBID, *operation.ProviderConfigurationIdentity)
					if err != nil {
						return service.failProviderOperation(ctx, operations, operation, epoch, err)
					}
				}
			case "provider_artist_lookup":
				cacheUsable = musicbrainz.ValidateLookupPayload("artist", intent.MBID, response.Payload) == nil
				if cacheUsable {
					cacheUsable, err = service.cache.HasAcceptedArtistCard(ctx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, intent.MBID, response.Payload)
					if err != nil {
						return service.failProviderOperation(ctx, operations, operation, epoch, err)
					}
				}
			}
		}
		if cacheUsable {
			if artistResponseKind {
				captured, err := service.cache.CaptureMatchingArtistResponseReuse(ctx, artistDelivery, response)
				if err != nil {
					return service.failProviderOperation(ctx, operations, operation, epoch, err)
				}
				if captured {
					return succeed("provider_cache_reused")
				}
			}
			_, err := service.cache.CaptureSuccessfulManualLookupReuse(ctx, persistence.ProviderDeliveryFence{
				OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch,
			}, response)
			if err != nil {
				return service.failProviderOperation(ctx, operations, operation, epoch, err)
			}
			return succeed("provider_cache_reused")
		}
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if source.ID != *operation.ProviderSourceID {
		return service.failProviderOperation(ctx, operations, operation, epoch, errProviderConfigurationChanged)
	}
	fetchKey := providerFetchKey{source.ID, config.Identity, *operation.ProviderCacheKey}
	var lookupDeadline, notBefore time.Time
	if boundedLookup && !persistence.MusicBrainzReplayOnly(ctx) {
		started := operations.now()
		if operation.StartedAt != nil {
			started = *operation.StartedAt
		}
		// This deadline is per durable attempt, not per River delivery. StartedAt is
		// retained across retries except when a disabled catalog pauses the job.
		// Queue waits between deliveries, admission and HTTP share this outer bound.
		// The transport still gives each admitted request at most 60 seconds.
		lookupDeadline = started.Add(persistence.MusicBrainzLookupRetryWindow)
		if !operations.now().Before(lookupDeadline) {
			return service.failProviderOperation(ctx, operations, operation, epoch, errMusicBrainzLookupDeadline)
		}
		if delay := service.fetchGate.cooldownRemaining(fetchKey); delay > 0 {
			if refresh != nil {
				return service.failProviderOperation(ctx, operations, operation, epoch, ErrMusicBrainzMetadataCooling)
			}
			notBefore = operations.now().Add(delay)
		}
	}
	ctx = persistence.WithMusicBrainzTickets(ctx)
	ticket := persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, CacheKey: *operation.ProviderCacheKey, ConfigurationIdentity: config.Identity}
	provider, err := service.factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if intent.TTLRefresh || intent.InitialAcquisition || requireFreshCard {
		kind := strings.TrimPrefix(operation.Kind, "provider_")
		kind = strings.TrimSuffix(kind, "_lookup")
		if (kind != "artist" && kind != "release" && kind != "recording") ||
			!validProviderMBID(intent.MBID) || *operation.ProviderCacheKey != mbcatalog.LookupKey(kind, intent.MBID) {
			return service.failProviderOperation(ctx, operations, operation, epoch, errors.New("invalid MusicBrainz TTL intent"))
		}
		ctx = musicbrainz.WithTicketReservation(ctx, func(ctx context.Context) error {
			provideractivity.MarkStage(ctx, provideractivity.StageReadingCache)
			mode := persistence.MusicBrainzReserveTTL
			if intent.InitialAcquisition {
				mode = persistence.MusicBrainzReserveInitialRelease
			} else if intent.CatalogMatchReleaseID != nil {
				mode = persistence.MusicBrainzReserveCatalogMatch
			} else if intent.RematchCandidate {
				mode = persistence.MusicBrainzReserveRematchCandidate
			}
			var fresh bool
			var err error
			if recording != nil {
				ticket, fresh, err = service.cache.ReserveRecordingIdentityLookup(ctx, source.ID, config.Identity, *recording, artistDelivery)
			} else if refresh != nil {
				ticket, fresh, err = service.cache.ReserveCatalogMatchRefresh(ctx, source.ID, config.Identity, intent.MBID, artistDelivery, *refresh)
			} else {
				ticket, fresh, err = service.cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, config.Identity, kind, intent.MBID, mode)
			}
			if err != nil {
				return err
			}
			if fresh {
				return ErrMusicBrainzMetadataFresh
			}
			return nil
		})
	}
	if !intent.TTLRefresh && !intent.InitialAcquisition && !requireFreshCard && !mbcatalog.IsDiscoveryKey(ticket.CacheKey) {
		ctx = musicbrainz.WithTicketReservation(ctx, func(ctx context.Context) error {
			provideractivity.MarkStage(ctx, provideractivity.StageReadingCache)
			var err error
			ticket, err = service.cache.BeginRefresh(ctx, source.ID, *operation.ProviderCacheKey, config.Identity)
			return err
		})
	}
	var payload []byte
	var revision string
	var graph persistence.ProviderGraph
	requestCtx := ctx
	if refresh != nil {
		requestCtx = musicbrainz.WithDurableLookupRetries(ctx)
		riverMaxAttempts = 1
	}
	if boundedLookup && !persistence.MusicBrainzReplayOnly(ctx) {
		var cancel context.CancelFunc
		limited := musicbrainz.WithRequestLimits(ctx, riverMaxAttempts, lookupDeadline, notBefore)
		requestCtx, cancel = context.WithDeadlineCause(musicbrainz.WithDurableLookupRetries(limited), lookupDeadline, errMusicBrainzLookupDeadline)
		defer cancel()
	}
	switch operation.Kind {
	case "provider_artist_lookup":
		result, fetchErr := provider.LookupArtist(requestCtx, intent.MBID)
		err = fetchErr
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload = result.Raw
			if err = musicbrainz.ValidateLookupPayload("artist", intent.MBID, payload); err == nil {
				graph, err = NormalizeMusicBrainzArtistLookup(result)
			}
		}
	case "provider_release_lookup":
		result, fetchErr := provider.LookupRelease(requestCtx, intent.MBID)
		err = fetchErr
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload = result.Raw
			if err = musicbrainz.ValidateLookupPayload("release", intent.MBID, payload); err == nil {
				graph, err = NormalizeMusicBrainzReleaseLookup(result)
			}
		}
	case "provider_recording_lookup":
		result, fetchErr := provider.LookupRecording(requestCtx, intent.MBID)
		err = fetchErr
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload = result.Raw
			if err = musicbrainz.ValidateLookupPayload("recording", intent.MBID, payload); err == nil {
				graph, err = NormalizeMusicBrainzRecordingLookup(result)
			}
		}
	case "provider_release_search":
		var result musicbrainz.SearchResult
		if intent.MBID != "" {
			result, err = provider.ReleaseSummary(ctx, intent.MBID)
		} else {
			result, err = provider.SearchReleases(ctx, intent.Query, intent.Offset, intent.Limit)
			revision = result.Created.UTC().Format(time.RFC3339Nano)
		}
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload = result.Raw
			if intent.MBID != "" {
				// Reject an unreadable card before recording a successful delivery.
				if _, err = mbcatalog.ManualPage("release_search", payload); err != nil {
					break
				}
			}
			graph, err = NormalizeMusicBrainzReleaseSearch(result)
		}
	case "provider_recording_search":
		result, fetchErr := provider.SearchRecordings(ctx, intent.Query, intent.Offset, intent.Limit)
		err = fetchErr
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload, revision = result.Raw, result.Created.UTC().Format(time.RFC3339Nano)
			graph, err = NormalizeMusicBrainzRecordingSearch(result)
		}
	case "provider_artist_search":
		result, fetchErr := provider.SearchArtists(ctx, intent.Query, intent.Offset, intent.Limit)
		err = fetchErr
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload, revision = result.Raw, result.Created.UTC().Format(time.RFC3339Nano)
			graph, err = NormalizeMusicBrainzArtistSearch(result)
		}
	case "provider_artist_release_browse":
		result, fetchErr := provider.BrowseReleasesByArtist(ctx, intent.MBID, intent.Offset, intent.Limit)
		err = fetchErr
		if err == nil {
			provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
			payload = result.Raw
			graph, err = NormalizeMusicBrainzArtistReleaseBrowse(result)
		}
	default:
		err = fmt.Errorf("unsupported provider operation kind")
	}
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil && !errors.Is(stop, persistence.ErrCatalogDisabled) {
		return stop
	}
	if errors.Is(err, persistence.ErrCatalogDisabled) {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if err != nil && len(payload) != 0 {
		err = fmt.Errorf("%w: %w", musicbrainz.ErrInvalidResponse, err)
	}
	if errors.Is(err, ErrMusicBrainzMetadataFresh) {
		return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_cache_fresh")
	}
	if fallbackReleaseLookup && errors.Is(err, musicbrainz.ErrEntityNotFound) {
		issue := persistence.MusicBrainzLookupIssue{
			Status: persistence.MusicBrainzLookupNotFound, ObservedAt: persistence.MusicBrainzFetchedAt(ctx, service.now().UTC()),
		}
		if err := service.cache.RecordMusicBrainzLookupIssue(ctx, ticket, &artistDelivery, issue); err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, fmt.Errorf("%w: %w", errProviderResultSave, err))
		}
		return succeed("provider_fallback_release_not_found")
	}
	if err != nil && !mbcatalog.IsDiscoveryKey(ticket.CacheKey) {
		// A candidate redirect must never become input to automatic merge.
		var replacement *musicbrainz.EntityReplacementError
		if recording != nil && errors.As(err, &replacement) {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		if handled, issueErr := service.failMusicBrainzLookupIssue(ctx, operations, operation, epoch, ticket, err); handled {
			return issueErr
		}
	}
	if boundedLookup && err != nil && (errors.Is(context.Cause(requestCtx), errMusicBrainzLookupDeadline) ||
		errors.Is(err, musicbrainz.ErrDeliveryDeadline)) {
		return service.failProviderOperation(ctx, operations, operation, epoch, errMusicBrainzLookupDeadline)
	}
	if !intent.TTLRefresh && (refresh == nil || refresh.Authority != "standard") &&
		ctx.Err() == nil && errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) && !mbcatalog.IsDiscoveryKey(fetchKey.cacheKey) {
		service.fetchGate.pause(fetchKey)
	}
	if err == nil && len(payload) == 0 {
		err = musicbrainz.ErrEmptyResponse
	}
	if err == nil {
		provideractivity.MarkStage(ctx, provideractivity.StageSavingResult)
		response := persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: persistence.MusicBrainzFetchedAt(ctx, service.now().UTC()), Revision: revision, Payload: payload, Graph: graph,
			CatalogMatchLookup:          intent.CatalogMatchReleaseID != nil,
			Delivery:                    &persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch},
			ReleaseURLRelationsIncluded: operation.Kind == "provider_release_lookup",
		}
		switch {
		case operation.Kind == "provider_artist_release_browse":
			err = service.cache.ApplySuccessfulArtistBrowse(ctx, response, service.river)
		case mbcatalog.IsDiscoveryKey(ticket.CacheKey):
			err = service.cache.ApplySuccessfulDiscovery(ctx, response)
		default:
			err = service.cache.ApplySuccessfulResponse(ctx, response)
		}
		if response.CatalogMatchLookup && errors.Is(err, persistence.ErrCatalogMatchRefreshRequired) {
			return service.finishCatalogMatchRefreshRequired(ctx, operations, operation, epoch)
		}
		if recording != nil && errors.Is(err, persistence.ErrCatalogMatchRefreshRequired) {
			return service.failProviderOperation(ctx, operations, operation, epoch, persistence.ErrRecordingIdentityBlocked)
		}
		if err != nil {
			err = fmt.Errorf("%w: %w", errProviderResultSave, err)
		}
	}
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	return succeed("provider_response_saved")
}

func (service *ProviderFetchService) failProviderOperation(ctx context.Context, operations *Operations, operation *persistence.Operation, epoch int64, cause error) error {
	if operation.ProviderExplicitRefresh && (errors.Is(cause, persistence.ErrCatalogDisabled) || errors.Is(cause, errProviderConfigurationChanged)) {
		var intent providerFetchIntent
		if json.Unmarshal(operation.InputSnapshot, &intent) == nil && intent.CatalogMatchRefresh != nil {
			cause = persistence.ErrCatalogMatchStale
		}
	}
	if errors.Is(cause, persistence.ErrCatalogDisabled) && !operation.MandatoryArtistSearch {
		fence := persistence.ProviderDeliveryFence{
			OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch,
		}
		return service.pauseMusicBrainzDelivery(ctx, func(ctx context.Context, retryAt time.Time) (bool, error) {
			return service.cache.PauseMusicBrainzDelivery(ctx, fence, nil, 0, retryAt)
		})
	}
	stage := "provider_fetch_failed"
	delivery, tracked := provideractivity.DeliveryFromContext(ctx)
	activeStage, hasStage := provideractivity.CurrentStage(delivery)
	if !hasStage {
		activeStage = provideractivity.FailedStage(ctx)
		hasStage = activeStage != ""
	}
	code, status, safe := musicbrainz.FailureDiagnostic(cause)
	var replacement *musicbrainz.EntityReplacementError
	switch reason := musicbrainz.UnavailableReason(cause); {
	case operation.Kind == "provider_recording_lookup" && errors.As(cause, &replacement):
		stage, code = "provider_entity_replaced", "provider_result_replaced"
		safe = "MusicBrainz redirected the selected recording. No replacement was applied."
	case errors.Is(cause, persistence.ErrRecordingIdentityBlocked), errors.Is(cause, persistence.ErrRecordingIdentityStale):
		code, safe = "reason_unknown", "The recording selection could not be verified. Request a new preview."
	case errors.Is(cause, persistence.ErrMusicBrainzTTLCooling):
		code, safe = "provider_cooldown", "MusicBrainz lookup is cooling down. Try again later."
	case errors.Is(cause, persistence.ErrCatalogMatchStale):
		stage, code = "catalog_match_stale", "provider_configuration_changed"
		safe = "The accepted edition or MusicBrainz refresh authorization changed. Request a new preview."
	case reason != "" && ctx.Err() == nil:
		stage = persistence.MusicBrainzUnavailableStage
		if code == "" {
			code = "provider_unavailable"
		}
		safe = reason
		if errors.Is(cause, musicbrainz.ErrAttemptsExhausted) {
			safe += " Retry limit reached."
		}
		safe += " Cached data was retained. Retry the operation when MusicBrainz is available."
	case errors.Is(cause, musicbrainz.ErrLookupAdmissionTimeout):
		code, safe = musicBrainzAdmissionDiagnostic(activeStage)
		safe += " Cached data was retained. Retry when provider load is lower."
	case errors.Is(cause, errMusicBrainzLookupDeadline):
		code = "retry_window_expired"
		safe = "The MusicBrainz lookup retry window expired. Cached data was retained. Retry when MusicBrainz is available."
	case errors.Is(cause, errProviderResultSave):
		code = "provider_result_save_failed"
		safe = "The MusicBrainz result could not be saved. Cached data was retained."
	case errors.Is(cause, context.DeadlineExceeded):
		switch activeStage {
		case provideractivity.StageWaitingHTTPSlot, provideractivity.StageWaitingRateLimit:
			code, safe = musicBrainzAdmissionDiagnostic(activeStage)
		case provideractivity.StageHTTPRequest:
			code, safe = "http_deadline", "The MusicBrainz HTTP request timed out."
		default:
			code, safe = "deadline_exceeded", "The MusicBrainz lookup exceeded its allowed time."
		}
		safe += " Cached data was retained."
	case errors.Is(cause, errProviderConfigurationChanged):
		code = "provider_configuration_changed"
		safe = "MusicBrainz configuration changed before this request could run. Cached data was retained."
	case errors.Is(cause, ErrInvalidArtistDiscographyEvidence):
		code = "invalid_response"
		safe = "MusicBrainz returned inconsistent artist discography data. Cached data was retained."
	case safe == "" && providerDatabaseFailure(cause):
		code = "database_error"
		safe = "The MusicBrainz lookup could not access saved data. Cached data was retained."
	case safe == "":
		code = "reason_unknown"
		safe = "MusicBrainz lookup failed for an unknown reason. Cached data was retained."
	default:
		safe += " Cached data was retained."
	}
	outcome := providerOutcomeAtStage(providerOutcomeWithCause(code, status, cause), deliverydiagnostic.Stage(activeStage))
	attrs := []any{"operation_id", operation.ID, "execution_epoch", epoch, "reason", outcome.Reason}
	if tracked {
		attrs = append(attrs, "job_id", delivery.RiverJobID, "attempt", delivery.Attempt)
		if hasStage {
			attrs = append(attrs, "stage", activeStage)
		}
	}
	if outcome.HTTPStatus != 0 {
		attrs = append(attrs, "http_status", outcome.HTTPStatus)
	}
	if operation.MandatoryArtistSearch {
		err := operations.failMandatoryArtistSearchDelivery(ctx, operation, epoch, stage, safe, outcome)
		if err != nil {
			return mandatoryArtistSearchJournalError(err)
		}
		slog.WarnContext(ctx, "MusicBrainz operation failed", attrs...)
		return nil
	}
	slog.WarnContext(ctx, "MusicBrainz operation failed", attrs...)
	return operations.FailForProviderDelivery(ctx, operation, epoch, stage, safe, outcome)
}

const musicBrainzLookupAdmissionTimeoutMessage = "The MusicBrainz lookup timed out waiting for provider capacity."

var (
	errMusicBrainzLookupDeadline    = errors.New("MusicBrainz lookup retry window expired")
	errProviderResultSave           = errors.New("provider result save failed")
	errProviderConfigurationChanged = errors.New("provider configuration changed")
)

func isDirectMusicBrainzLookupKind(kind string) bool {
	switch kind {
	case "provider_release_lookup", "provider_recording_lookup", "provider_artist_lookup":
		return true
	default:
		return false
	}
}

// executeArtistDiscographyOperation performs the compound artist-release browse
// under the captured provider configuration. It writes only accepted pages and
// the completion marker; no HTTP request runs on the admission request.
func (service *ProviderFetchService) executeArtistDiscographyOperation(ctx context.Context, operations *Operations, operation *persistence.Operation, epoch int64, artistMBID string, ttlRefresh bool) error {
	artistID := strings.ToLower(strings.TrimSpace(artistMBID))
	if err := operations.RunningForProviderDelivery(ctx, operation, epoch, "fetching_provider"); err != nil {
		return err
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if config.Identity != *operation.ProviderConfigurationIdentity {
		return service.failProviderOperation(ctx, operations, operation, epoch, errProviderConfigurationChanged)
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if source.ID != *operation.ProviderSourceID {
		return service.failProviderOperation(ctx, operations, operation, epoch, errProviderConfigurationChanged)
	}
	owner := &persistence.ArtistDiscographyOwner{Operation: &persistence.ProviderDeliveryFence{
		OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch,
	}}
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artistID}
	replayed, err := service.cache.ReplayMatchingArtistResponse(ctx, *owner.Operation)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if replayed {
		// The capture method propagates the immutable receipt to any newly
		// attached matching dependents without consulting the mutable catalog.
		if err := service.cache.CaptureMatchingArtistDiscography(ctx, *owner.Operation, persistence.ArtistDiscographySnapshot{Key: key}); err != nil {
			return service.failProviderOperation(ctx, operations, operation, epoch, err)
		}
		return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_result_reused")
	}
	err = service.ensureArtistDiscographyForConfigTTL(ctx, config, source, artistID, owner, ttlRefresh)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil && !errors.Is(stop, persistence.ErrCatalogDisabled) {
		return stop
	}
	if errors.Is(err, ErrMusicBrainzMetadataFresh) {
		return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_cache_fresh")
	}
	if err != nil {
		recoverSave := musicbrainz.HasDelivery(ctx) && errors.Is(err, errProviderResultSave)
		if recoverSave || errors.Is(err, persistence.ErrArtistDiscographyBusy) || errors.Is(err, errArtistDiscographyYield) {
			if _, releaseErr := service.cache.ReleaseBusyArtistDiscographyDelivery(ctx, *owner.Operation, mbcatalog.ArtistDiscographyKey(artistID)); releaseErr != nil {
				return releaseErr
			}
			if recoverSave {
				// River can reapply the committed page or complete its checkpoint.
				return providerRetryError{cause: err, code: "provider_result_save_failed", safe: "The MusicBrainz result could not be saved."}
			}
			return providerRetryError{
				cause: river.JobSnooze(time.Second), code: "resource_busy", safe: "Artist discography retrieval is already active.",
			}
		}
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	snapshot, err := service.cache.ReadArtistDiscography(ctx, key)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	if snapshot == nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, errors.New("artist discography snapshot is unavailable"))
	}
	if err := service.cache.CaptureMatchingArtistDiscography(ctx, *owner.Operation, *snapshot); err != nil {
		return service.failProviderOperation(ctx, operations, operation, epoch, err)
	}
	return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_response_saved")
}

func (service *ProviderFetchService) SearchReleases(ctx context.Context, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	return fetchProviderResponse(service, ctx, mbcatalog.SearchKey("release", offset, limit, query), func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.SearchReleases(ctx, query, offset, limit)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzReleaseSearch(result)
		return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
	})
}

func (service *ProviderFetchService) SearchRecordings(ctx context.Context, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	return fetchProviderResponse(service, ctx, mbcatalog.SearchKey("recording", offset, limit, query), func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.SearchRecordings(ctx, query, offset, limit)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzRecordingSearch(result)
		return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
	})
}

func (service *ProviderFetchService) SearchArtists(ctx context.Context, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	canonicalQuery := strings.TrimSpace(query)
	return fetchProviderResponse(service, ctx, mbcatalog.SearchKey("artist", offset, limit, canonicalQuery), func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.SearchArtists(ctx, canonicalQuery, offset, limit)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzArtistSearch(result)
		return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
	})
}

func (service *ProviderFetchService) BrowseReleasesByArtist(ctx context.Context, artistID string, offset, limit int) (musicbrainz.SearchResult, error) {
	canonicalID := strings.ToLower(strings.TrimSpace(artistID))
	return fetchProviderResponse(service, ctx, mbcatalog.ArtistReleaseBrowseKey(canonicalID, offset, limit), func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.BrowseReleasesByArtist(ctx, canonicalID, offset, limit)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzArtistReleaseBrowse(result)
		return result, graph, result.Raw, "", err
	})
}

// ensureCatalogDiscography refuses to follow a configuration
// change after the caller has pinned its provider source.
func (service *ProviderFetchService) ensureCatalogDiscography(ctx context.Context, key persistence.ArtistDiscographyKey, force bool) (*persistence.ArtistDiscographySnapshot, error) {
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	if config.Identity == "" || config.Identity != key.ConfigurationIdentity {
		return nil, errors.New("MusicBrainz configuration changed")
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return nil, err
	}
	if source.ID != key.ProviderSourceID {
		return nil, errors.New("provider source changed")
	}
	artistID := strings.ToLower(strings.TrimSpace(key.ArtistMBID))
	if !validProviderMBID(artistID) {
		return nil, errors.New("invalid MusicBrainz artist id")
	}
	if !force {
		return service.ensureArtistDiscographySnapshotForConfig(ctx, config, source, artistID, true)
	}
	return service.readDiscographySnapshot(ctx, config, source, artistID, true, true)
}

func (service *ProviderFetchService) ensureArtistDiscographySnapshotForConfig(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, artistID string, wait bool) (*persistence.ArtistDiscographySnapshot, error) {
	return service.readDiscographySnapshot(ctx, config, source, artistID, wait, false)
}

func (service *ProviderFetchService) readDiscographySnapshot(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, artistID string, wait bool, force bool) (*persistence.ArtistDiscographySnapshot, error) {
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artistID}
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	var err error
	for {
		if force {
			err = service.loadDiscography(ctx, config, source, artistID, nil, false, true)
		} else {
			err = service.ensureArtistDiscographyForConfig(ctx, config, source, artistID, nil)
		}
		if !errors.Is(err, persistence.ErrArtistDiscographyBusy) || !wait || musicbrainz.HasDelivery(ctx) {
			break
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-deadline.C:
			timer.Stop()
			return nil, err
		case <-timer.C:
		}
	}
	if err != nil {
		return nil, err
	}
	snapshot, err := service.cache.ReadArtistDiscography(ctx, key)
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, errors.New("artist discography snapshot is unavailable")
	}
	return snapshot, nil
}

func (service *ProviderFetchService) ensureArtistDiscographyForConfig(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, artistID string, owner *persistence.ArtistDiscographyOwner) error {
	return service.ensureArtistDiscographyForConfigTTL(ctx, config, source, artistID, owner, false)
}

func (service *ProviderFetchService) ensureArtistDiscographyForConfigTTL(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, artistID string, owner *persistence.ArtistDiscographyOwner, ttlRefresh bool) error {
	return service.loadDiscography(ctx, config, source, artistID, owner, ttlRefresh, false)
}

func (service *ProviderFetchService) loadDiscography(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, artistID string, owner *persistence.ArtistDiscographyOwner, ttlRefresh bool, force bool) error {
	if owner == nil {
		var err error
		owner, err = persistence.InlineDiscographyOwner(ctx, source.ID, artistID)
		if err != nil {
			return err
		}
	}
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artistID}
	var verifiedAfter time.Time
	if force {
		verifiedAfter = service.now().Add(time.Nanosecond)
	} else if ttlRefresh {
		hours, err := service.registry.GetMusicBrainzMetadataTTLHours(ctx)
		if err != nil {
			return err
		}
		verifiedAfter = service.now().Add(-time.Duration(hours) * time.Hour).Add(time.Nanosecond)
	}
	claim, snapshot, err := service.cache.ClaimArtistDiscography(ctx, key, *owner, verifiedAfter)
	if err != nil {
		return err
	}
	if snapshot != nil {
		if ttlRefresh {
			return ErrMusicBrainzMetadataFresh
		}
		if service.river != nil {
			return service.cache.EnqueueArtistCardForDiscographyOwner(ctx, service.river, persistence.MusicBrainzArtistCardArgs{
				SourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artistID,
			}, *owner)
		}
		return nil
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = service.cache.ReleaseArtistDiscographyClaim(cleanup, claim)
	}()
	if ttlRefresh {
		if err := service.checkMusicBrainzTTLBeforeWire(ctx, config, source, "artist_discography", artistID); err != nil {
			return err
		}
	}
	total := -1
	offset := 0
	releaseKeys := make([]string, 0)
	seen := make(map[string]struct{})
	resumedComplete := false
	resumed := false
	if owner != nil {
		progress, err := service.cache.LoadArtistDiscographyProgress(ctx, *owner, source.ID, config.Identity, artistID)
		if err != nil {
			return err
		}
		if progress != nil {
			total = progress.Total
			releaseKeys = progress.ReleaseKeys
			offset = len(releaseKeys)
			for _, key := range releaseKeys {
				if _, duplicate := seen[key]; duplicate || !validProviderMBID(key) {
					return errors.New("artist discography checkpoint contains invalid releases")
				}
				seen[key] = struct{}{}
			}
			resumedComplete = offset == total
			resumed = offset > 0
		}
	}
	if ttlRefresh {
		ctx = musicbrainz.WithPreWireCheck(ctx, func(ctx context.Context) error {
			provideractivity.MarkStage(ctx, provideractivity.StageReadingCache)
			return service.checkMusicBrainzTTLBeforeWire(ctx, config, source, "artist_discography", artistID)
		})
	}
	for !resumedComplete {
		provideractivity.MarkStage(ctx, provideractivity.StageReadingCache)
		pageCtx := persistence.WithDiscographyTickets(ctx, *owner, claim)
		var result musicbrainz.SearchResult
		var graph persistence.ProviderGraph
		if err = service.cache.RenewArtistDiscographyClaim(ctx, claim, *owner); err == nil {
			var provider *musicbrainz.Provider
			provider, err = service.factory.MusicBrainzForConfig(ctx, config)
			if err == nil {
				result, err = provider.BrowseReleasesByArtist(pageCtx, artistID, offset, mbcatalog.ArtistDiscographyPageSize)
			}
			if err == nil {
				provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
				graph, err = NormalizeMusicBrainzArtistReleaseBrowse(result)
				if err != nil {
					return fmt.Errorf("%w: %w: normalize artist browse: %v", ErrInvalidArtistDiscographyEvidence, musicbrainz.ErrInvalidResponse, err)
				}
			}
		}
		if err != nil {
			if errors.Is(err, musicbrainz.ErrInvalidArtistBrowseResponse) {
				return fmt.Errorf("%w: %v", ErrInvalidArtistDiscographyEvidence, err)
			}
			return fmt.Errorf("browse MusicBrainz artist releases at offset %d: %w", offset, err)
		}
		// In a journaled walk an accepted offset cannot be fetched again.
		// A changed total or a duplicate makes this walk inconsistent.
		restart, err := validateDiscographyPage(result, offset, total, seen, resumed && !musicbrainz.HasDelivery(ctx))
		if err != nil {
			return err
		}
		if restart {
			if err := service.cache.ResetArtistDiscographyProgress(ctx, claim, *owner); err != nil {
				return fmt.Errorf("reset artist discography checkpoint: %w", err)
			}
			total, offset, resumed = -1, 0, false
			releaseKeys = make([]string, 0)
			seen = make(map[string]struct{})
			continue
		}
		total = result.Count
		for _, entity := range result.Items {
			key := strings.ToLower(entity.ID)
			seen[key] = struct{}{}
			releaseKeys = append(releaseKeys, key)
		}
		if owner != nil {
			provideractivity.MarkStage(ctx, provideractivity.StageSavingResult)
			// Page acceptance renews the lease atomically with the checkpoint.
			err = service.cache.ApplySuccessfulDiscographyPage(pageCtx, persistence.ProviderSuccessfulResponse{
				Ticket: persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID,
					ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artistID, offset, mbcatalog.ArtistDiscographyPageSize)},
				FetchedAt: persistence.MusicBrainzFetchedAt(pageCtx, service.now().UTC()), Payload: result.Raw, Graph: graph,
			}, *owner, artistID, persistence.ArtistDiscographyProgress{Total: total, ReleaseKeys: releaseKeys}, offset, claim)
			if err != nil {
				return fmt.Errorf("%w: accept artist discography page: %w", errProviderResultSave, err)
			}
		}
		offset += len(result.Items)
		if offset < total {
			if ttlRefresh && owner.Operation != nil {
				ready, err := service.cache.RequiredMusicBrainzWorkReady(ctx)
				if err != nil {
					return err
				}
				if ready {
					if !musicbrainz.HasDelivery(ctx) {
						return errArtistDiscographyYield
					}
					// The next page must yield to foreground work even when
					// this delivery has already committed the previous page.
					ctx = musicbrainz.WithRequestLimits(ctx, 0, time.Time{}, service.now().Add(time.Second))
				}
			}
			continue
		}
		break
	}
	if len(seen) != total {
		return fmt.Errorf("%w: accepted %d releases, provider reported %d", ErrInvalidArtistDiscographyEvidence, len(seen), total)
	}
	var artistCardInserter persistence.RiverInserter
	if !ttlRefresh {
		artistCardInserter = service.river
	}
	provideractivity.MarkStage(ctx, provideractivity.StageSavingResult)
	if err := service.cache.CompleteArtistDiscography(ctx, persistence.ArtistDiscographyCompletion{
		ProviderSourceID:      source.ID,
		ProviderID:            source.ProviderID,
		ConfigurationIdentity: config.Identity,
		ArtistMBID:            artistID,
		ReleaseCount:          total,
		ReleaseKeys:           releaseKeys,
		Owner:                 owner,
		Claim:                 claim,
		ArtistCardInserter:    artistCardInserter,
	}); err != nil {
		return fmt.Errorf("%w: complete artist discography: %w", errProviderResultSave, err)
	}
	return nil
}

// ExecuteArtistCard ignores stale configuration snapshots before performing HTTP.
func (service *ProviderFetchService) ExecuteArtistCard(ctx context.Context, args persistence.MusicBrainzArtistCardArgs) error {
	if args.SourceID == uuid.Nil || args.ConfigurationIdentity == "" || !validProviderMBID(args.ArtistMBID) {
		return errors.New("invalid MusicBrainz artist card job")
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return err
	}
	if config.Identity != args.ConfigurationIdentity {
		return nil
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		current, readErr := service.registry.GetMusicBrainzConfig(ctx)
		if readErr == nil && current.Identity != args.ConfigurationIdentity {
			return nil
		}
		return err
	}
	if source.ID != args.SourceID {
		return nil
	}
	return service.ensureArtistCardForConfig(ctx, config, source, args.ArtistMBID)
}

func (service *ProviderFetchService) ensureArtistCardForConfig(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, artistID string) error {
	key := mbcatalog.LookupKey("artist", strings.ToLower(artistID))
	current, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return err
	}
	if current.ID != source.ID {
		return fmt.Errorf("MusicBrainz provider source changed")
	}
	_, err = fetchProviderResponsePinnedAcceptedMissingOnly(service, ctx, config, source, key,
		func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.LookupArtist(ctx, artistID)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzArtistLookup(result)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", musicbrainz.ErrInvalidResponse
			}
			return result, graph, result.Raw, "", nil
		}, nil, true)
	return err
}

func (service *ProviderFetchService) LookupRelease(ctx context.Context, mbid string) (musicbrainz.LookupResult, error) {
	return fetchProviderResponse(service, ctx, mbcatalog.LookupKey("release", strings.ToLower(mbid)), func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.LookupRelease(ctx, mbid)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzReleaseLookup(result)
		return result, graph, result.Raw, "", err
	})
}

// LookupReleaseURLRelations reuses an accepted exact-edition lookup before
// fetching one. An empty relation list is still a successful lookup.
func (service *ProviderFetchService) LookupReleaseURLRelations(ctx context.Context, mbid string) ([]musicbrainz.URLRelation, error) {
	id := strings.ToLower(strings.TrimSpace(mbid))
	if !validProviderMBID(id) {
		return nil, errors.New("invalid MusicBrainz release id")
	}
	if persistence.MediaDeliveryID(ctx) != 0 {
		config, err := service.registry.GetMusicBrainzConfig(ctx)
		if err != nil {
			return nil, err
		}
		if raw, handled, err := persistence.MediaLookupResult(ctx, config.Identity, "release", id); handled {
			if err != nil {
				return nil, err
			}
			if len(raw) == 0 {
				return nil, musicbrainz.ErrTemporarilyUnavailable
			}
			return musicbrainz.LookupURLRelations(raw)
		}
	}
	return releaseURLRelations(ctx, id, service.CachedResponse, service.LookupRelease)
}

func hasLookupRelations(raw []byte) bool {
	var fields struct {
		Relations json.RawMessage `json:"relations"`
	}
	return json.Unmarshal(raw, &fields) == nil && len(fields.Relations) > 0
}

func releaseURLRelations(
	ctx context.Context,
	mbid string,
	cachedResponse func(context.Context, string) (*persistence.ProviderCachedResponse, error),
	lookup func(context.Context, string) (musicbrainz.LookupResult, error),
) ([]musicbrainz.URLRelation, error) {
	cached, err := cachedResponse(ctx, "release-url-lookup-v1:"+strings.ToLower(mbid))
	if err != nil {
		return nil, err
	}
	if cached != nil && cached.FetchedAt != nil && hasLookupRelations(cached.Payload) {
		return musicbrainz.LookupURLRelations(cached.Payload)
	}
	result, err := lookup(ctx, mbid)
	if err != nil {
		return nil, err
	}
	return musicbrainz.LookupURLRelations(result.Raw)
}

func (service *ProviderFetchService) LookupRecording(ctx context.Context, mbid string) (musicbrainz.LookupResult, error) {
	return fetchProviderResponse(service, ctx, mbcatalog.LookupKey("recording", strings.ToLower(mbid)), func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.LookupRecording(ctx, mbid)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzRecordingLookup(result)
		return result, graph, result.Raw, "", err
	})
}

// CachedResponse is a pure cache read. It never starts provider I/O.
func (service *ProviderFetchService) CachedResponse(ctx context.Context, cacheKey string) (*persistence.ProviderCachedResponse, error) {
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return nil, err
	}
	cached, err := service.cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, config.Identity)
	if err != nil || cached == nil {
		return cached, err
	}
	prefix, _, _ := strings.Cut(cacheKey, ":")
	payload, changed := releasePayload(strings.ReplaceAll(prefix, "-", "_"), cached.Payload)
	if !changed {
		return cached, nil
	}
	view := *cached
	view.Payload = payload
	return &view, nil
}

func fetchProviderResponse[T any](service *ProviderFetchService, ctx context.Context, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error),
) (T, error) {
	var zero T
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return zero, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	if config.Identity == "" {
		return zero, fmt.Errorf("MusicBrainz provider configuration is not saved")
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return zero, err
	}
	return fetchProviderResponsePinned(service, ctx, config, source, cacheKey, request)
}

// fetchProviderResponseForConfig is the reusable pinned-configuration fetch
// used outside the ordinary request path. It performs no refresh when the
// captured configuration or source is no longer current.
func fetchProviderResponseForConfig[T any](service *ProviderFetchService, ctx context.Context,
	config settings.MusicBrainzConfig, source persistence.ProviderSource, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error),
) (T, error) {
	return fetchProviderResponseForConfigAccepted(service, ctx, config, source, cacheKey, request, nil)
}

func fetchProviderResponseForConfigAccepted[T any](service *ProviderFetchService, ctx context.Context,
	config settings.MusicBrainzConfig, source persistence.ProviderSource, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error), acceptedPayload *[]byte,
) (T, error) {
	var zero T
	if config.Identity == "" || source.ID == uuid.Nil {
		return zero, fmt.Errorf("MusicBrainz pinned provider configuration is incomplete")
	}
	current, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return zero, err
	}
	if current.ID != source.ID {
		return zero, fmt.Errorf("MusicBrainz provider source changed")
	}
	return fetchProviderResponsePinnedAccepted(service, ctx, config, current, cacheKey, request, acceptedPayload)
}

func fetchProviderResponsePinned[T any](service *ProviderFetchService, ctx context.Context,
	config settings.MusicBrainzConfig, source persistence.ProviderSource, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error),
) (T, error) {
	return fetchProviderResponsePinnedAccepted(service, ctx, config, source, cacheKey, request, nil)
}

func fetchProviderResponsePinnedAccepted[T any](service *ProviderFetchService, ctx context.Context,
	config settings.MusicBrainzConfig, source persistence.ProviderSource, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error), acceptedPayload *[]byte,
) (T, error) {
	return fetchProviderResponsePinnedAcceptedMissingOnly(service, ctx, config, source, cacheKey, request, acceptedPayload, false)
}

func fetchProviderResponsePinnedAcceptedMissingOnly[T any](service *ProviderFetchService, ctx context.Context,
	config settings.MusicBrainzConfig, source persistence.ProviderSource, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error), acceptedPayload *[]byte,
	missingOnly bool,
) (T, error) {
	mode := providerReadReuse
	if missingOnly {
		mode = providerReadMissingOnly
	}
	return fetchProviderResponsePinnedWithMode(service, ctx, config, source, cacheKey, request, acceptedPayload, mode)
}

type providerReadMode int

const (
	providerReadReuse providerReadMode = iota
	providerReadMissingOnly
	providerReadFresh
)

func fetchProviderResponsePinnedWithMode[T any](service *ProviderFetchService, ctx context.Context,
	config settings.MusicBrainzConfig, source persistence.ProviderSource, cacheKey string,
	request func(context.Context, *musicbrainz.Provider) (T, persistence.ProviderGraph, []byte, string, error), acceptedPayload *[]byte,
	mode providerReadMode,
) (T, error) {
	var zero T
	ctx = persistence.WithMusicBrainzTickets(ctx)
	if mbcatalog.IsDiscoveryKey(cacheKey) {
		provider, err := service.factory.MusicBrainzForConfig(ctx, config)
		if err != nil {
			return zero, err
		}
		result, graph, payload, revision, err := request(ctx, provider)
		if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
			return zero, stop
		}
		if err != nil {
			return zero, err
		}
		if len(payload) == 0 {
			return zero, fmt.Errorf("MusicBrainz response body is missing")
		}
		err = service.cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
			Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, CacheKey: cacheKey, ConfigurationIdentity: config.Identity},
			FetchedAt: persistence.MusicBrainzFetchedAt(ctx, service.now().UTC()), Revision: revision, Payload: payload, Graph: graph,
		})
		if err != nil {
			return zero, fmt.Errorf("apply MusicBrainz discovery: %w", err)
		}
		if acceptedPayload != nil {
			*acceptedPayload = append([]byte(nil), payload...)
		}
		return result, nil
	}
	key := providerFetchKey{source.ID, config.Identity, cacheKey}
	release, err := service.fetchGate.acquire(ctx, key)
	if err != nil {
		return zero, err
	}
	defer release()
	var cutoff time.Time
	if mode == providerReadMissingOnly {
		kind, mbid, ok := mbcatalog.CutLookupKey(cacheKey)
		if !ok || (kind != "artist" && kind != "release" && kind != "recording") {
			return zero, fmt.Errorf("invalid MusicBrainz catalog entity cache key")
		}
		if kind == "artist" {
			cached, err := service.cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, config.Identity)
			if err != nil {
				return zero, err
			}
			if cached != nil && cached.FetchedAt != nil && musicbrainz.ValidateLookupPayload(kind, mbid, cached.Payload) == nil {
				ready, err := service.cache.HasAcceptedArtistCard(ctx, source.ID, config.Identity, mbid, cached.Payload)
				if err != nil || ready {
					return zero, err
				}
			}
		} else {
			ready, err := service.cache.MusicBrainzCatalogEntityReady(ctx, source.ID, config.Identity, kind, mbid)
			if err != nil {
				return zero, err
			}
			if ready {
				return zero, nil
			}
		}
	} else if kind, mbid, ok := mbcatalog.CutLookupKey(cacheKey); mode == providerReadReuse && ok && validProviderMBID(mbid) {
		checked, err := service.cache.MusicBrainzCardCheckedAt(ctx, source.ID, config.Identity, kind, mbid)
		if err != nil {
			return zero, err
		}
		if checked != nil || persistence.MediaDeliveryID(ctx) != 0 {
			hours, err := service.registry.GetMusicBrainzMetadataTTLHours(ctx)
			if err != nil {
				return zero, err
			}
			cutoff = service.now().Add(-time.Duration(hours) * time.Hour)
			if checked != nil && checked.After(cutoff) {
				result, found, err := reuseMusicBrainzLookup[T](service, ctx, config, source, cacheKey, acceptedPayload)
				if err != nil {
					return zero, err
				}
				if found {
					return result, nil
				}
			}
		}
	}
	readLastGood := func(outage error) (T, error) {
		if mode == providerReadReuse && ctx.Err() == nil {
			previous, found, reuseErr := reuseMusicBrainzLookup[T](service, ctx, config, source, cacheKey, acceptedPayload)
			if reuseErr != nil {
				return zero, errors.Join(musicbrainz.ErrTemporarilyUnavailable, reuseErr)
			}
			if found {
				return previous, nil
			}
		}
		return zero, outage
	}
	if delay := service.fetchGate.cooldownRemaining(key); mode != providerReadMissingOnly && delay > 0 {
		previous, err := readLastGood(musicbrainz.ErrTemporarilyUnavailable)
		if err != musicbrainz.ErrTemporarilyUnavailable || !musicbrainz.HasDelivery(ctx) {
			return previous, err
		}
		// Consult the journal before the cooldown can mask a settled failure.
		ctx = musicbrainz.WithRequestLimits(ctx, 0, time.Time{}, service.now().Add(delay))
	}
	if persistence.MediaDeliveryID(ctx) != 0 {
		kind, id, valid := mbcatalog.CutLookupKey(cacheKey)
		if !valid || mode != providerReadReuse {
			return zero, persistence.ErrMediaStorage
		}
		return zero, persistence.DeferMediaLookup(ctx, source.ID, config.Identity, kind, id, cutoff)
	}
	var ticket persistence.ProviderRefreshTicket
	ctx = musicbrainz.WithTicketReservation(ctx, func(ctx context.Context) error {
		var err error
		ticket, err = service.cache.BeginRefresh(ctx, source.ID, cacheKey, config.Identity)
		return err
	})
	provider, err := service.factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		return zero, err
	}
	result, graph, payload, revision, err := request(ctx, provider)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
		return zero, stop
	}
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
			// A consumer with last-good data can continue while the durable TTL
			// sweep retries. A cold consumer still receives the outage.
			service.fetchGate.pause(key)
			return readLastGood(err)
		}
		return zero, service.recordMusicBrainzLookupIssue(ctx, ticket, err)
	}
	if len(payload) == 0 {
		return zero, fmt.Errorf("MusicBrainz response body is missing")
	}
	accepted, err := service.cache.ApplySuccessfulResponseWithAcceptedPayload(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: persistence.MusicBrainzFetchedAt(ctx, service.now().UTC()), Revision: revision, Payload: payload, Graph: graph,
		ReleaseURLRelationsIncluded: mbcatalog.IsReleaseLookupKey(cacheKey),
	})
	if err != nil {
		return zero, fmt.Errorf("apply MusicBrainz response: %w", err)
	}
	if acceptedPayload != nil {
		*acceptedPayload = accepted
	}
	return result, nil
}

func reuseMusicBrainzLookup[T any](service *ProviderFetchService, ctx context.Context, config settings.MusicBrainzConfig,
	source persistence.ProviderSource, key string, acceptedPayload *[]byte,
) (T, bool, error) {
	var zero T
	kind, mbid, ok := mbcatalog.CutLookupKey(key)
	if !ok {
		return zero, false, nil
	}
	cached, err := service.cache.GetCurrentCachedResponse(ctx, source.ID, key, config.Identity)
	if err != nil || cached == nil {
		return zero, false, err
	}
	result, err := musicbrainz.ProjectAcceptedLookup(kind, mbid, cached.Payload)
	if err != nil {
		return zero, false, nil
	}
	if persistence.MediaDeliveryID(ctx) != 0 && !hasLookupRelations(result.Raw) {
		return zero, false, nil
	}
	shared, ok := any(result).(T)
	if !ok {
		return zero, false, errors.New("unexpected MusicBrainz lookup result type")
	}
	if acceptedPayload != nil {
		*acceptedPayload = result.Raw
	}
	return shared, true, nil
}

func musicBrainzEndpoint(config settings.MusicBrainzConfig) string {
	return mbcatalog.Endpoint(config)
}
