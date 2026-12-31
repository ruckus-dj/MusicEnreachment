package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/coordination"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type ProviderCacheRepository struct {
	db                bun.IDB
	libraryArtwork    RiverInserter
	projections       *coordination.Coordinator
	publicationScorer PublicationMatchingScorer
}

func (repository *ProviderCacheRepository) SetPublicationMatchingScorer(scorer PublicationMatchingScorer) {
	repository.publicationScorer = scorer
}

func (repository *ProviderCacheRepository) WithLibraryArtworkJobs(client RiverInserter) *ProviderCacheRepository {
	repository.libraryArtwork = client
	return repository
}

const acoustIDCacheLockNamespace int32 = 0x41434f55 // "ACOU"

// lockAcoustIDCacheKeys serializes reservations, accepted writes, and matching
// publication for each official-source/cache-key pair. Callers must acquire
// these gates before taking provider, operation, or response-cache row locks.
func lockAcoustIDCacheKeys(ctx context.Context, tx bun.IDB, sourceID uuid.UUID, cacheKeys []string, shared bool) error {
	keys := append([]string(nil), cacheKeys...)
	sort.Strings(keys)
	var previous string
	for index, cacheKey := range keys {
		if cacheKey == "" {
			return fmt.Errorf("AcoustID cache key is required")
		}
		if index > 0 && cacheKey == previous {
			continue
		}
		digest := sha256.Sum256([]byte(sourceID.String() + "\x00" + cacheKey))
		key := int32(binary.BigEndian.Uint32(digest[:4]))
		if err := advisoryXactLock(ctx, tx, shared, acoustIDCacheLockNamespace, key); err != nil {
			return fmt.Errorf("lock AcoustID response cache key: %w", err)
		}
		previous = cacheKey
	}
	return nil
}

func officialAcoustIDSourceID() uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("acoustid-source:"+acoustIDOfficialEndpoint))
}

// NormalizeMusicBrainzEndpoint applies the same trailing-slash normalization
// used by the HTTP adapter before deriving provider-source identity.
func NormalizeMusicBrainzEndpoint(endpoint string) string {
	return strings.TrimSuffix(endpoint, "/")
}

// BeginAcoustIDRefresh fences generation reservation against key replacement.
func (repository *ProviderCacheRepository) BeginAcoustIDRefresh(ctx context.Context, sourceID uuid.UUID, cacheKey, expectedRevision string) (ProviderRefreshTicket, error) {
	var ticket ProviderRefreshTicket
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "acoustid-config"); err != nil {
			return err
		}
		if err := lockAcoustIDCacheKeys(ctx, tx, sourceID, []string{cacheKey}, false); err != nil {
			return fmt.Errorf("begin AcoustID refresh: %w", err)
		}
		var revision string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='internal_acoustid_config_identity'`).Scan(ctx, &revision); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("begin AcoustID refresh: read credential revision: %w", err)
		}
		if revision != expectedRevision {
			return fmt.Errorf("begin AcoustID refresh: credential configuration changed")
		}
		var source ProviderSource
		if err := tx.NewRaw(`SELECT id,provider_id,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, sourceID).Scan(ctx, &source); err != nil {
			return err
		}
		if source.ConfigurationIdentity != acoustIDSourceIdentity {
			return fmt.Errorf("begin AcoustID refresh: source changed")
		}
		var generation, fetchOrder int64
		if err := tx.NewRaw(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,generation,fetch_order)
			VALUES(?,?,?,1,nextval('provider_fetch_order_seq')) ON CONFLICT(provider_source_id,cache_key) DO UPDATE
			SET generation=provider_response_cache.generation+1,fetch_order=nextval('provider_fetch_order_seq')
			WHERE provider_response_cache.provider_id=EXCLUDED.provider_id RETURNING generation,fetch_order`, source.ID, source.ProviderID, cacheKey).Scan(ctx, &generation, &fetchOrder); err != nil {
			return fmt.Errorf("begin AcoustID refresh: reserve generation: %w", err)
		}
		ticket = ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, CacheKey: cacheKey, Generation: generation, ConfigurationIdentity: acoustIDSourceIdentity, FetchOrder: fetchOrder}
		return nil
	})
	return ticket, err
}

// ApplyAcoustIDResponse stores a successful raw response only for the captured
// credential revision, source, generation, and active provider delivery.
func (repository *ProviderCacheRepository) ApplyAcoustIDResponse(ctx context.Context, ticket ProviderRefreshTicket, expectedRevision string, fetchedAt time.Time, payload []byte, fence ProviderDeliveryFence) error {
	if ticket.ProviderSourceID == uuid.Nil || ticket.ProviderID == uuid.Nil || ticket.CacheKey == "" || ticket.Generation < 1 || ticket.FetchOrder < 1 || ticket.ConfigurationIdentity != acoustIDSourceIdentity || expectedRevision == "" || fetchedAt.IsZero() || fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return fmt.Errorf("apply AcoustID response: refresh and delivery fences are required")
	}
	if err := validProviderJSON(payload, true); err != nil {
		return fmt.Errorf("apply AcoustID response: invalid payload: %w", err)
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "acoustid-config"); err != nil {
			return err
		}
		if err := lockAcoustIDCacheKeys(ctx, tx, ticket.ProviderSourceID, []string{ticket.CacheKey}, false); err != nil {
			return fmt.Errorf("apply AcoustID response: %w", err)
		}
		var revision string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='internal_acoustid_config_identity'`).Scan(ctx, &revision); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("apply AcoustID response: read credential revision: %w", err)
		}
		if revision != expectedRevision {
			return fmt.Errorf("apply AcoustID response: credential configuration changed")
		}
		var kind, state, identity, key string
		var attempt int
		var jobID sql.NullInt64
		var epoch int64
		var sourceID uuid.UUID
		if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_source_id,provider_configuration_identity,provider_cache_key,provider_execution_epoch
			FROM operation WHERE id=? FOR UPDATE`, fence.OperationID).Scan(ctx, &kind, &state, &attempt, &jobID, &sourceID, &identity, &key, &epoch); err != nil {
			return err
		}
		if kind != "provider_acoustid_lookup" || state != "running" || attempt != fence.Attempt || !jobID.Valid || jobID.Int64 != fence.RiverJobID || epoch != fence.ExecutionEpoch || sourceID != ticket.ProviderSourceID || identity != expectedRevision || key != ticket.CacheKey {
			return fmt.Errorf("apply AcoustID response: operation delivery is stale")
		}
		var sourceIdentity string
		var providerID uuid.UUID
		if err := tx.NewRaw(`SELECT provider_id,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, ticket.ProviderSourceID).Scan(ctx, &providerID, &sourceIdentity); err != nil || providerID != ticket.ProviderID || sourceIdentity != acoustIDSourceIdentity {
			return fmt.Errorf("apply AcoustID response: source configuration changed")
		}
		var generation, order int64
		if err := tx.NewRaw(`SELECT generation,fetch_order FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? FOR UPDATE`, ticket.ProviderSourceID, ticket.CacheKey).Scan(ctx, &generation, &order); err != nil {
			return err
		}
		if generation != ticket.Generation || order != ticket.FetchOrder {
			return fmt.Errorf("apply AcoustID response: refresh generation is stale")
		}
		_, err := tx.NewRaw(`UPDATE provider_response_cache SET payload=?::jsonb,fetched_at=?,revision=NULL WHERE provider_source_id=? AND cache_key=?`, string(payload), fetchedAt, ticket.ProviderSourceID, ticket.CacheKey).Exec(ctx)
		return err
	})
}

func NewProviderCacheRepository(db *bun.DB) *ProviderCacheRepository {
	return &ProviderCacheRepository{db: db, projections: coordination.NewCoordinator()}
}

// ResolveMusicBrainzSource returns the source synchronized with the current
// saved configuration. It is read-only and safe to repeat.
func (repository *ProviderCacheRepository) ResolveMusicBrainzSource(ctx context.Context, endpoint, expectedIdentity string) (ProviderSource, error) {
	if endpoint == "" || expectedIdentity == "" {
		return ProviderSource{}, fmt.Errorf("resolve MusicBrainz provider source: endpoint and configuration identity are required")
	}
	var source ProviderSource
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("resolve MusicBrainz provider source: lock configuration: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("resolve MusicBrainz provider source: read current identity: %w", err)
		}
		if identity != expectedIdentity {
			return fmt.Errorf("resolve MusicBrainz provider source: configuration changed")
		}
		if err := tx.NewRaw(`SELECT id, provider_id, namespace, endpoint, configuration_identity
			FROM provider_source WHERE provider_id=(SELECT id FROM provider WHERE code='musicbrainz')
			AND endpoint=? AND configuration_identity=?`, endpoint, identity).Scan(ctx, &source); err != nil {
			return fmt.Errorf("resolve MusicBrainz provider source: read source: %w", err)
		}
		return nil
	})
	if err != nil {
		return ProviderSource{}, err
	}
	return source, nil
}

// BeginRefresh reserves a generation before network work starts. The repository
// performs no HTTP and holds no transaction open for the caller's request.
func (repository *ProviderCacheRepository) BeginRefresh(ctx context.Context, sourceID uuid.UUID, cacheKey, expectedConfigurationIdentity string) (ProviderRefreshTicket, error) {
	if sourceID == uuid.Nil || cacheKey == "" || expectedConfigurationIdentity == "" {
		return ProviderRefreshTicket{}, fmt.Errorf("begin provider refresh: source, key, and configuration identity are required")
	}
	var ticket ProviderRefreshTicket
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("begin provider refresh: lock configuration: %w", err)
		}
		var currentIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &currentIdentity); err != nil {
			return fmt.Errorf("begin provider refresh: read current configuration: %w", err)
		}
		if currentIdentity != expectedConfigurationIdentity {
			return fmt.Errorf("begin provider refresh: configuration changed")
		}
		var source ProviderSource
		var providerCode string
		if err := tx.NewRaw(`SELECT s.id, s.provider_id, s.namespace, s.endpoint, s.configuration_identity, p.code
			FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id = ? FOR SHARE OF s`, sourceID).
			Scan(ctx, &source.ID, &source.ProviderID, &source.Namespace, &source.Endpoint, &source.ConfigurationIdentity, &providerCode); err != nil {
			return fmt.Errorf("begin provider refresh: read source: %w", err)
		}
		if source.ConfigurationIdentity != expectedConfigurationIdentity {
			return fmt.Errorf("begin provider refresh: source configuration changed")
		}
		if err := CheckCatalogEnabled(ctx, tx, providerCode); err != nil {
			return err
		}
		if providerCode == "musicbrainz" && isMusicBrainzDiscoveryKey(cacheKey) {
			return fmt.Errorf("begin provider refresh: MusicBrainz discovery is request-owned")
		}
		// Reservation changes neither the graph nor accepted evidence. Only
		// the cache ticket competes with a response or fenced replay.
		generation, fetchOrder, err := reserveRefreshCounters(ctx, tx, sourceID, source.ProviderID, expectedConfigurationIdentity, cacheKey)
		if err != nil {
			return fmt.Errorf("begin provider refresh: reserve generation: %w", err)
		}
		ticket = ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: source.ProviderID, CacheKey: cacheKey, Generation: generation, ConfigurationIdentity: expectedConfigurationIdentity, FetchOrder: fetchOrder}
		return nil
	})
	if err != nil {
		return ProviderRefreshTicket{}, err
	}
	return ticket, nil
}

func (repository *ProviderCacheRepository) GetCachedResponse(ctx context.Context, sourceID uuid.UUID, cacheKey string) (*ProviderCachedResponse, error) {
	if strings.HasPrefix(cacheKey, mediaVersionPrefix) {
		return nil, nil
	}
	if sourceID != officialAcoustIDSourceID() {
		response := new(ProviderCachedResponse)
		err := repository.db.NewRaw(`SELECT provider_source_id, provider_id, cache_key, payload, fetched_at, revision, generation, fetch_order
			FROM provider_response_cache WHERE provider_source_id = ? AND cache_key = ? AND (cache_key NOT LIKE 'recording-lookup:%' OR accepted_generation IS NOT NULL)`, sourceID, cacheKey).Scan(ctx, response)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("get cached provider response: %w", err)
		}
		return response, nil
	}
	var response *ProviderCachedResponse
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := lockAcoustIDCacheKeys(ctx, tx, sourceID, []string{cacheKey}, true); err != nil {
			return fmt.Errorf("get cached provider response: %w", err)
		}
		cached := new(ProviderCachedResponse)
		err := tx.NewRaw(`SELECT provider_source_id, provider_id, cache_key, payload, fetched_at, revision, generation, fetch_order
			FROM provider_response_cache WHERE provider_source_id = ? AND cache_key = ?`, sourceID, cacheKey).Scan(ctx, cached)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get cached provider response: %w", err)
		}
		response = cached
		return nil
	})
	return response, err
}

// GetCurrentCachedResponse is a cache-only read fenced by the current saved
// MusicBrainz configuration. It performs no refresh and cannot return a prior
// endpoint's cache after a concurrent configuration switch.
func (repository *ProviderCacheRepository) GetCurrentCachedResponse(ctx context.Context, sourceID uuid.UUID, cacheKey, expectedIdentity string) (*ProviderCachedResponse, error) {
	var response *ProviderCachedResponse
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("get current cached provider response: lock configuration: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("get current cached provider response: read configuration: %w", err)
		}
		if identity != expectedIdentity {
			return fmt.Errorf("get current cached provider response: configuration changed")
		}
		var sourceIdentity string
		if err := tx.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=?`, sourceID).Scan(ctx, &sourceIdentity); err != nil {
			return fmt.Errorf("get current cached provider response: read source: %w", err)
		}
		if sourceIdentity != expectedIdentity {
			return fmt.Errorf("get current cached provider response: source configuration changed")
		}
		result := new(ProviderCachedResponse)
		// The artwork companion is a projection of accepted source relations,
		// not a separately accepted wire response.
		err := tx.NewRaw(`SELECT provider_source_id, provider_id, cache_key, payload, fetched_at, revision, generation, fetch_order
			FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?
			AND (accepted_generation IS NOT NULL OR cache_key LIKE 'release-url-lookup-v1:%')`, sourceID, cacheKey).Scan(ctx, result)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get current cached provider response: read cache: %w", err)
		}
		response = result
		return nil
	})
	return response, err
}

// ReplayManualLookupCapture recognizes an already accepted manual lookup without
// consulting mutable cache or projection data.
func (repository *ProviderCacheRepository) ReplayManualLookupCapture(ctx context.Context, fence ProviderDeliveryFence) (bool, error) {
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return false, fmt.Errorf("replay manual lookup capture: delivery fence is required")
	}
	var manual bool
	if err := repository.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM manual_matching_admission WHERE lookup_operation_id=?)`, fence.OperationID).Scan(ctx, &manual); err != nil || !manual {
		return false, err
	}
	var captured bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("replay manual lookup capture: lock configuration: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("replay manual lookup capture: read configuration: %w", err)
		}
		var kind, state, operationIdentity, cacheKey string
		var attempt int
		var jobID sql.NullInt64
		var epoch int64
		var sourceID uuid.UUID
		if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_execution_epoch,provider_source_id,
			provider_configuration_identity,provider_cache_key FROM operation WHERE id=? FOR UPDATE`, fence.OperationID).
			Scan(ctx, &kind, &state, &attempt, &jobID, &epoch, &sourceID, &operationIdentity, &cacheKey); err != nil {
			return fmt.Errorf("replay manual lookup capture: read delivery: %w", err)
		}
		if kind != "provider_release_lookup" || state != "running" || attempt != fence.Attempt || !jobID.Valid || jobID.Int64 != fence.RiverJobID || epoch != fence.ExecutionEpoch {
			return fmt.Errorf("replay manual lookup capture: delivery is stale")
		}
		var source ProviderSource
		if err := tx.NewRaw(`SELECT id,provider_id,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, sourceID).Scan(ctx, &source); err != nil {
			return fmt.Errorf("replay manual lookup capture: read source: %w", err)
		}
		if identity == "" || operationIdentity != identity || source.ConfigurationIdentity != identity {
			return fmt.Errorf("replay manual lookup capture: provider configuration changed")
		}
		var requestID, selectedMBID uuid.UUID
		var admissionKey string
		if err := tx.NewRaw(`SELECT request_id,selected_release_mbid,cache_key FROM manual_matching_admission WHERE lookup_operation_id=?`,
			fence.OperationID).Scan(ctx, &requestID, &selectedMBID, &admissionKey); err != nil {
			return fmt.Errorf("replay manual lookup capture: read admission: %w", err)
		}
		if selectedMBID == uuid.Nil || admissionKey != cacheKey || cacheKey != "release-lookup:"+selectedMBID.String() {
			return fmt.Errorf("replay manual lookup capture: admission scope changed")
		}
		var storedOperation, storedSource uuid.UUID
		var storedIdentity, storedKey string
		var payloadDigest, projectionDigest []byte
		err := tx.NewRaw(`SELECT lookup_operation_id,provider_source_id,configuration_identity,cache_key,payload_sha256,projection_sha256
			FROM manual_matching_lookup_seal WHERE request_id=?`, requestID).
			Scan(ctx, &storedOperation, &storedSource, &storedIdentity, &storedKey, &payloadDigest, &projectionDigest)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("replay manual lookup capture: read receipt: %w", err)
		}
		if storedOperation != fence.OperationID || storedSource != sourceID || storedIdentity != identity || storedKey != cacheKey ||
			len(payloadDigest) != sha256.Size || len(projectionDigest) != sha256.Size {
			return fmt.Errorf("replay manual lookup capture: receipt scope is invalid")
		}
		captured = true
		return nil
	})
	return captured, err
}

// CaptureSuccessfulManualLookupReuse seals the exact cache response observed by
// a durable manual lookup delivery. The operation row is locked before the
// source and cache rows, matching the successful-response lock order.
func (repository *ProviderCacheRepository) CaptureSuccessfulManualLookupReuse(ctx context.Context, fence ProviderDeliveryFence, expected *ProviderCachedResponse) (bool, error) {
	if expected == nil || fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 || expected.ProviderSourceID == uuid.Nil || expected.CacheKey == "" {
		return false, fmt.Errorf("capture manual lookup cache reuse: delivery and cached response are required")
	}
	var manual bool
	if err := repository.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM manual_matching_admission WHERE lookup_operation_id=? AND cache_key=?)`, fence.OperationID, expected.CacheKey).Scan(ctx, &manual); err != nil {
		return false, fmt.Errorf("capture manual lookup cache reuse: check admission: %w", err)
	}
	if !manual {
		return false, nil
	}
	payloadDigest := sha256.Sum256(expected.Payload)
	var captured bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: lock configuration: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read configuration: %w", err)
		}
		var kind, state, configurationIdentity, cacheKey string
		var attempt int
		var executionEpoch int64
		var riverJobID sql.NullInt64
		var sourceID uuid.UUID
		if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_source_id,provider_configuration_identity,provider_cache_key,provider_execution_epoch
				FROM operation WHERE id=? FOR UPDATE`, fence.OperationID).Scan(ctx, &kind, &state, &attempt, &riverJobID, &sourceID, &configurationIdentity, &cacheKey, &executionEpoch); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read delivery: %w", err)
		}
		if kind != "provider_release_lookup" || state != "running" || attempt != fence.Attempt || !riverJobID.Valid || riverJobID.Int64 != fence.RiverJobID || executionEpoch != fence.ExecutionEpoch || sourceID != expected.ProviderSourceID || configurationIdentity != identity || cacheKey != expected.CacheKey {
			return fmt.Errorf("capture manual lookup cache reuse: delivery is stale")
		}
		var source ProviderSource
		if err := tx.NewRaw(`SELECT id,provider_id,endpoint,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, expected.ProviderSourceID).Scan(ctx, &source); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read source: %w", err)
		}
		if identity == "" || identity != source.ConfigurationIdentity {
			return fmt.Errorf("capture manual lookup cache reuse: provider configuration changed")
		}
		current := new(ProviderCachedResponse)
		if err := tx.NewRaw(`SELECT provider_source_id,provider_id,cache_key,payload,fetched_at,revision,generation,fetch_order
			FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? FOR SHARE`, source.ID, expected.CacheKey).Scan(ctx, current); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read cached response: %w", err)
		}
		if current.ProviderID != expected.ProviderID || current.CacheKey != expected.CacheKey || current.Revision != nil && expected.Revision != nil && *current.Revision != *expected.Revision || (current.Revision == nil) != (expected.Revision == nil) || !equalPayload(current.Payload, expected.Payload) {
			return fmt.Errorf("capture manual lookup cache reuse: cached response changed")
		}
		var requestID, selectedMBID uuid.UUID
		if err := tx.NewRaw(`SELECT request_id,selected_release_mbid FROM manual_matching_admission WHERE lookup_operation_id=? AND cache_key=?`, fence.OperationID, expected.CacheKey).Scan(ctx, &requestID, &selectedMBID); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read manual admission: %w", err)
		}
		if expected.CacheKey != "release-lookup:"+strings.ToLower(selectedMBID.String()) || len(expected.Payload) == 0 {
			return fmt.Errorf("capture manual lookup cache reuse: selected release response is invalid")
		}
		if musicbrainz.ValidateLookupPayload("release", selectedMBID.String(), current.Payload) != nil {
			return nil
		}
		exists, err := verifyManualLookupCapture(ctx, tx, requestID, fence.OperationID, source.ID, identity, expected.CacheKey, payloadDigest[:], expected.Revision)
		if err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: %w", err)
		}
		if exists {
			return nil
		}
		var acceptedGeneration bool
		if err := tx.NewRaw(`SELECT accepted_generation IS NOT NULL FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, source.ID, expected.CacheKey).Scan(ctx, &acceptedGeneration); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read accepted generation: %w", err)
		}
		if !acceptedGeneration {
			return fmt.Errorf("capture manual lookup cache reuse: accepted response changed")
		}
		snapshot, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, identity, []string{selectedMBID.String()}, []string{expected.CacheKey}, false)
		if err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read accepted projection: %w", err)
		}
		if len(snapshot.Releases) != 1 || snapshot.Releases[0].ProviderKey != selectedMBID.String() || !snapshot.Releases[0].Complete {
			return fmt.Errorf("capture manual lookup cache reuse: accepted release projection is incomplete")
		}
		accepted := snapshot.Responses[expected.CacheKey]
		if accepted == nil || !equalPayload(accepted.Payload, expected.Payload) || !equalOptionalString(accepted.Revision, expected.Revision) {
			return fmt.Errorf("capture manual lookup cache reuse: accepted response changed")
		}
		if err := validatePregapReuseProjection(ctx, tx, source, expected.CacheKey, current.Payload); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: %w", err)
		}
		historical, err := readMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, identity, []string{selectedMBID.String()}, []string{expected.CacheKey}, false)
		if err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: read historical projection: %w", err)
		}
		projectionDigest, err := hex.DecodeString(historical.AcceptedProjectionRevision)
		if err != nil || len(projectionDigest) != sha256.Size {
			return fmt.Errorf("capture manual lookup cache reuse: accepted projection revision is invalid")
		}
		canonical, err := json.Marshal(snapshot.CanonicalDependencies)
		if err != nil || string(canonical) == "null" {
			return fmt.Errorf("capture manual lookup cache reuse: canonical dependencies are unavailable")
		}
		result, err := tx.NewRaw(`INSERT INTO manual_matching_lookup_seal
			(request_id,lookup_operation_id,provider_source_id,configuration_identity,cache_key,payload_sha256,cache_revision,projection_sha256,canonical_dependencies)
			VALUES(?,?,?,?,?,?,NULLIF(?,''),?,?::jsonb) ON CONFLICT(request_id) DO NOTHING`, requestID, fence.OperationID, source.ID, identity,
			expected.CacheKey, payloadDigest[:], optionalStringValue(expected.Revision), projectionDigest, string(canonical)).Exec(ctx)
		if err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: save accepted receipt: %w", err)
		}
		if n, err := result.RowsAffected(); err == nil && n == 1 {
			captured = true
		}
		if _, err := verifyManualLookupCapture(ctx, tx, requestID, fence.OperationID, source.ID, identity, expected.CacheKey, payloadDigest[:], expected.Revision); err != nil {
			return fmt.Errorf("capture manual lookup cache reuse: %w", err)
		}
		return nil
	})
	return captured, err
}

// verifyManualLookupCapture checks the immutable response identity without
// comparing the projection to mutable current source data.
func verifyManualLookupCapture(ctx context.Context, tx bun.Tx, requestID, operationID, sourceID uuid.UUID, identity, cacheKey string, payloadDigest []byte, revision *string) (bool, error) {
	var storedOperation, storedSource uuid.UUID
	var storedIdentity, storedKey string
	var storedPayload []byte
	var storedRevision sql.NullString
	err := tx.NewRaw(`SELECT lookup_operation_id,provider_source_id,configuration_identity,cache_key,payload_sha256,cache_revision
		FROM manual_matching_lookup_seal WHERE request_id=?`, requestID).Scan(ctx, &storedOperation, &storedSource, &storedIdentity, &storedKey, &storedPayload, &storedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read accepted receipt: %w", err)
	}
	if storedOperation != operationID || storedSource != sourceID || storedIdentity != identity || storedKey != cacheKey || !equalPayload(storedPayload, payloadDigest) || !equalOptionalString(nullStringPointer(storedRevision), revision) {
		return false, fmt.Errorf("another response is already captured")
	}
	return true, nil
}

func optionalStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func nullStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func equalPayload(left, right []byte) bool {
	return string(left) == string(right)
}

// ApplySuccessfulResponse commits the successful raw response and its normalized
// graph only while both the reserved generation and source configuration remain
// current. Failed requests must not call this method.
func (repository *ProviderCacheRepository) ApplySuccessfulResponse(ctx context.Context, response ProviderSuccessfulResponse) error {
	_, err := repository.ApplySuccessfulResponseWithAcceptedPayload(ctx, response)
	return err
}

// ApplySuccessfulResponseWithAcceptedPayload returns the payload accepted by the
// same transaction, which may be an earlier payload when content is unchanged.
func (repository *ProviderCacheRepository) ApplySuccessfulResponseWithAcceptedPayload(ctx context.Context, response ProviderSuccessfulResponse) ([]byte, error) {
	var accepted []byte
	err := repository.saveProviderProjection(ctx, response, func(attempt ProviderSuccessfulResponse) error {
		var err error
		accepted, err = repository.applyProviderResponse(ctx, attempt)
		return err
	})
	return accepted, err
}

// Retry only a known rollback. Reuse the same HTTP response, ticket and
// delivery fence, but take new database observations and discard remapped IDs
// from the failed attempt. Never repeat an uncertain commit or a stale ticket.
func retryProviderProjection(ctx context.Context, response ProviderSuccessfulResponse, save func(ProviderSuccessfulResponse) error) error {
	return retryProviderDBRollback(ctx, func() error {
		current := response
		current.Graph.Artists = slices.Clone(response.Graph.Artists)
		current.Graph.Releases = slices.Clone(response.Graph.Releases)
		current.Graph.Recordings = slices.Clone(response.Graph.Recordings)
		current.Graph.Tracks = slices.Clone(response.Graph.Tracks)
		current.Graph.Credits = slices.Clone(response.Graph.Credits)
		return save(current)
	})
}

// Each attempt must do only database work and start with fresh observations.
// The allowed errors are evidence of an aborted attempt, even at COMMIT;
// connection failures and other ambiguous outcomes are not.
func retryProviderDBRollback(ctx context.Context, run func() error) error {
	const maxAttempts = 7
	const maxDelay = 80 * time.Millisecond
	delay := 5 * time.Millisecond
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := run()
		if err == nil || attempt == maxAttempts ||
			(!errors.Is(err, errCatalogRefreshBusy) && !errors.Is(err, errMusicBrainzMergeStale) && !isMatchingWriteContention(err) &&
				!errors.Is(err, errMandatoryArtistSearchDispatchRace)) {
			return err
		}
		timer := time.NewTimer(delay/2 + rand.N(delay/2))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, maxDelay)
	}
}

func (repository *ProviderCacheRepository) applyProviderResponse(ctx context.Context, response ProviderSuccessfulResponse) ([]byte, error) {
	ticket := response.Ticket
	if ticket.ProviderSourceID == uuid.Nil || ticket.ProviderID == uuid.Nil || ticket.CacheKey == "" || ticket.Generation < 1 || ticket.FetchOrder < 1 || ticket.ConfigurationIdentity == "" || response.FetchedAt.IsZero() {
		return nil, fmt.Errorf("apply successful provider response: refresh ticket and fetch time are required")
	}
	if err := validProviderJSON(response.Payload, true); err != nil {
		return nil, fmt.Errorf("apply successful provider response: invalid payload: %w", err)
	}
	var acceptedPayload []byte
	kind, mbid, direct := musicBrainzDirectLookupKey(ticket.CacheKey)
	musicBrainzSource := false
	started := time.Now()
	// Compare before/after projections within one catalogue snapshot. A
	// conflicting demand write retries the database work, not the HTTP call.
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		// Freeze absent aliases and target owners before the first snapshot.
		// The source evidence CAS below covers concurrent inbound issues.
		if ticket.recordingIdentity != nil {
			if _, err := tx.ExecContext(ctx, `LOCK TABLE musicbrainz_accepted_alias,provider_local_recording
				IN SHARE MODE NOWAIT`); err != nil {
				return catalogRefreshLockError(err)
			}
		}
		if ticket.catalogRefresh != nil || ticket.recordingIdentity != nil {
			if err := lockCatalogRefreshPolicy(ctx, tx); err != nil {
				return err
			}
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("apply successful provider response: acquire output admission gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("apply successful provider response: lock configuration: %w", err)
		}
		catalogResponse := ticket.catalogRefresh != nil || response.CatalogMatchLookup
		if catalogResponse {
			if err := lockCatalogResponse(ctx, tx, ticket, mbid); err != nil {
				return fmt.Errorf("protect catalog match owners: %w", err)
			}
		}
		var currentIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &currentIdentity); err != nil {
			return fmt.Errorf("apply successful provider response: read current configuration: %w", err)
		}
		if currentIdentity != ticket.ConfigurationIdentity {
			if ticket.catalogRefresh != nil {
				return ErrCatalogMatchStale
			}
			return fmt.Errorf("apply successful provider response: configuration changed")
		}
		var delivery providerDeliveryObservation
		if response.Delivery != nil {
			var err error
			delivery, err = observeProviderDelivery(ctx, tx, ticket, *response.Delivery)
			if err != nil {
				return fmt.Errorf("apply successful provider response: read operation delivery: %w", err)
			}
		}
		deliveryKind := delivery.kind
		if err := delivery.checkRecordingIdentity(ticket); err != nil {
			return err
		}
		if response.CatalogMatchLookup != delivery.catalogMatchLookup() {
			return errors.New("catalog match lookup differs from operation intent")
		}
		refreshTarget, err := delivery.checkCatalogRefresh(ctx, tx, ticket)
		if err != nil {
			return err
		}
		if r := ticket.catalogRefresh; r != nil {
			if err := refreshTarget.invalidate(ctx, tx, r.intent.ReleaseID); err != nil {
				return err
			}
		}
		var source ProviderSource
		var providerCode string
		if err := tx.NewRaw(`SELECT source.id,source.provider_id,source.endpoint,source.configuration_identity,provider.code
			FROM provider_source source JOIN provider ON provider.id=source.provider_id WHERE source.id=? FOR SHARE OF source`, ticket.ProviderSourceID).
			Scan(ctx, &source.ID, &source.ProviderID, &source.Endpoint, &source.ConfigurationIdentity, &providerCode); err != nil {
			return fmt.Errorf("apply successful provider response: read source: %w", err)
		}
		if source.ProviderID != ticket.ProviderID || source.ConfigurationIdentity != ticket.ConfigurationIdentity {
			return fmt.Errorf("apply successful provider response: source configuration changed")
		}
		musicBrainzSource = providerCode == "musicbrainz"
		if providerCode == "musicbrainz" && isMusicBrainzDiscoveryKey(ticket.CacheKey) {
			return fmt.Errorf("apply successful provider response: MusicBrainz discovery is request-owned")
		}
		var directEntity *ProviderSourceEntity
		if response.Browse != nil {
			if !musicBrainzSource || kind != "recording" {
				return musicbrainz.ErrInvalidResponse
			}
			if err := validateRecordingBrowse(ctx, tx, source, response); err != nil {
				return err
			}
			directEntity = &response.Graph.Entities[0]
		} else if providerCode == "musicbrainz" {
			for _, kind := range []string{"artist", "release", "recording"} {
				if key, ok := strings.CutPrefix(ticket.CacheKey, kind+"-lookup:"); ok {
					id, err := uuid.Parse(key)
					if err != nil || id == uuid.Nil || key != id.String() {
						return fmt.Errorf("apply successful provider response: invalid %s lookup key", kind)
					}
					if err := musicbrainz.ValidateLookupPayload(kind, key, response.Payload); err != nil {
						return fmt.Errorf("apply successful provider response: invalid %s lookup: %w", kind, err)
					}
					for _, entity := range response.Graph.Entities {
						if entity.Kind != kind || entity.ProviderKey != key || !providerLookupObjectIdentity(entity.Fields, key) || !providerLookupObjectIdentity(entity.RawSource, key) {
							return fmt.Errorf("apply successful provider response: %s lookup graph identity differs from payload", kind)
						}
					}
					if len(response.Graph.Entities) > 1 {
						return fmt.Errorf("apply successful provider response: %s lookup has multiple source roots", kind)
					}
					if len(response.Graph.Entities) == 1 {
						entity := &response.Graph.Entities[0]
						if entity.Authority != 3 || entity.Name == "" {
							return fmt.Errorf("apply successful provider response: %s lookup source root is not authoritative", kind)
						}
						directEntity = entity
					}
					for _, artist := range response.Graph.Artists {
						if (artist.Name != "" || len(artist.Metadata) != 0 || len(artist.RawSource) != 0) && (kind != "artist" || artist.ProviderKey != key || !providerLookupObjectIdentity(artist.RawSource, key)) {
							return fmt.Errorf("apply successful provider response: artist lookup graph identity differs from payload")
						}
					}
					for _, release := range response.Graph.Releases {
						if (release.Title != "" || len(release.Metadata) != 0 || len(release.RawSource) != 0) && (kind != "release" || release.ProviderKey != key || !providerLookupObjectIdentity(release.RawSource, key)) {
							return fmt.Errorf("apply successful provider response: release lookup graph identity differs from payload")
						}
					}
					for _, recording := range response.Graph.Recordings {
						if (recording.Title != "" || len(recording.Metadata) != 0 || len(recording.RawSource) != 0) && (kind != "recording" || recording.ProviderKey != key || !providerLookupObjectIdentity(recording.RawSource, key)) {
							return fmt.Errorf("apply successful provider response: recording lookup graph identity differs from payload")
						}
					}
				}
			}
			if err := validateDirectRecordingObservation(response, providerCode, deliveryKind); err != nil {
				return err
			}
		}
		var currentGeneration, currentFetchOrder int64
		var acceptedGeneration sql.NullInt64
		var acceptedHash []byte
		var cachedPayload []byte
		var cachedRevision sql.NullString
		if err := tx.NewRaw(`SELECT generation, fetch_order, accepted_generation, accepted_payload_sha256, payload, revision FROM provider_response_cache
			WHERE provider_source_id = ? AND provider_id=? AND cache_key = ?`, ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey).Scan(ctx, &currentGeneration, &currentFetchOrder, &acceptedGeneration, &acceptedHash, &cachedPayload, &cachedRevision); err != nil {
			return fmt.Errorf("apply successful provider response: read refresh generation: %w", err)
		}
		if currentGeneration != ticket.Generation || currentFetchOrder != ticket.FetchOrder {
			return fmt.Errorf("apply successful provider response: refresh generation is stale")
		}
		wireHash := sha256.Sum256(response.Payload)
		replayed := acceptedGeneration.Valid && acceptedGeneration.Int64 == ticket.Generation
		if refreshTarget.Action == "standard" && (replayed || directEntity == nil) {
			return ErrCatalogMatchStale
		}
		if replayed && !bytes.Equal(acceptedHash, wireHash[:]) {
			return fmt.Errorf("apply successful provider response: accepted refresh payload conflicts with ticket")
		}
		if r := ticket.recordingIdentity; r != nil && !replayed {
			if err := r.Intent.lookupDue(ctx, tx, ticket.ProviderSourceID, ticket.ConfigurationIdentity); err != nil {
				return err
			}
		}
		var decision providerContentDecision
		var cards musicBrainzGraphCapture
		if !replayed && musicBrainzSource {
			var err error
			cards, err = observeProviderCards(ctx, tx, ticket.ProviderSourceID, response.Graph)
			if err != nil {
				return err
			}
			if direct {
				if err := cards.observe(ctx, tx, kind, mbid); err != nil {
					return err
				}
			}
			if err := lockMatchingCards(ctx, tx, ticket.ProviderSourceID, cards.observed, false); err != nil {
				return err
			}
		}
		if !replayed && directEntity != nil {
			var err error
			decision, err = inspectProviderContent(ctx, tx, ticket, *directEntity)
			if err != nil {
				return fmt.Errorf("apply successful provider response: inspect content: %w", err)
			}
		}
		if ticket.recordingIdentity != nil && (!musicBrainzSource || kind != "recording" || directEntity == nil ||
			response.Browse != nil || response.RecordingProbe != nil) {
			return ErrRecordingIdentityInvalid
		}
		if response.CatalogMatchLookup && !replayed {
			if !musicBrainzSource || kind != "release" || directEntity == nil {
				return ErrCatalogMatchInvalid
			}
			if err := guardCatalogMatchReplacement(ctx, tx, ticket, mbid); err != nil {
				return err
			}
			decision.catalogMatchLookup = true
		}
		equal := !replayed && directEntity != nil && !decision.Changed
		reuse := equal
		if equal && kind == "recording" {
			var err error
			reuse, err = reusableRecordingProof(ctx, tx, ticket, mbid, response.Browse != nil)
			if err != nil {
				return err
			}
		}
		if reuse && response.Browse == nil && len(cachedPayload) == 0 {
			return fmt.Errorf("apply successful provider response: equal content has no accepted payload")
		}
		if !replayed {
			var claimErr error
			if response.Browse != nil {
				if err := claimRecordingBrowse(ctx, tx, ticket, reuse); err != nil {
					return err
				}
			} else {
				claimErr = claimProviderSuccess(ctx, tx, response, wireHash[:], reuse, directEntity != nil)
			}
			if errors.Is(claimErr, errProviderReservationSettled) {
				// Standard refresh recovers only from its own operation ACK.
				if refreshTarget.Action == "standard" {
					return ErrCatalogMatchStale
				}
				// A concurrent identical delivery may have won after our read.
				// Reuse its accepted content, never the losing wire payload.
				err := tx.NewRaw(`SELECT payload,revision FROM provider_response_cache
					WHERE provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?
					AND accepted_generation=generation AND accepted_payload_sha256=?`,
					ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder,
					wireHash[:]).Scan(ctx, &cachedPayload, &cachedRevision)
				if errors.Is(err, sql.ErrNoRows) {
					return claimErr
				}
				if err != nil {
					return fmt.Errorf("read concurrent provider receipt: %w", err)
				}
				replayed = true
			} else if claimErr != nil {
				return claimErr
			}
			if (catalogResponse || ticket.recordingIdentity != nil) && !replayed {
				var artists []ProviderArtist
				if !equal {
					artists = response.Graph.Artists
				}
				if err := lockCatalogResponseWrites(ctx, tx, ticket.ProviderID, artists); err != nil {
					return err
				}
			}
			// A separate statement sees any issue committed before our cache
			// claim. Replaying a receipt must not clear a later observation.
			if !replayed && providerCode == "musicbrainz" {
				if direct {
					// The receipt, provisional-card reset and content freshness
					// all share this lookup key and its pre-response observation.
					cards.markChanged(kind, mbid)
				}
				if response.Browse == nil {
					if err := reconcileMusicBrainzLookupIssueOnSuccess(ctx, tx, ticket, directEntity != nil, &cards); err != nil {
						return err
					}
				}
			}
		}
		if probe := response.RecordingProbe; probe != nil {
			if replayed || response.Browse != nil || !musicBrainzSource || kind != "recording" || directEntity == nil {
				return errMatchingClaimLost
			}
			if err := probe.accept(ctx, tx, ticket, mbid); err != nil {
				return err
			}
		}
		if replayed || reuse && response.Browse == nil {
			response.Payload = cachedPayload
			response.Revision = cachedRevision.String
		}
		acceptedPayload = append([]byte(nil), response.Payload...)
		if !replayed && !equal {
			if directEntity == nil && strings.HasPrefix(ticket.CacheKey, "release-lookup:") {
				artworkKey := "release-url-lookup-v1:" + strings.TrimPrefix(ticket.CacheKey, "release-lookup:")
				if _, err := tx.NewRaw(`DELETE FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
					ticket.ProviderSourceID, artworkKey).Exec(ctx); err != nil {
					return fmt.Errorf("apply successful provider response: clear artwork lookup: %w", err)
				}
				if response.ReleaseURLRelationsIncluded {
					if _, err := tx.NewRaw(`INSERT INTO provider_response_cache
					(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order)
					SELECT ?,?,?,jsonb_build_object('relations', links),?,?,?
					FROM (SELECT ?::jsonb->'relations' AS links) p WHERE jsonb_typeof(links)='array'`, ticket.ProviderSourceID, ticket.ProviderID, artworkKey,
						response.FetchedAt, ticket.Generation, ticket.FetchOrder, string(response.Payload)).Exec(ctx); err != nil {
						return fmt.Errorf("apply successful provider response: save artwork lookup: %w", err)
					}
				}
			}
		}
		var beforePublication *musicBrainzPublicationCapture
		if !replayed && !equal && directEntity != nil {
			var err error
			beforePublication, err = captureMusicBrainzPublicationBefore(ctx, tx, ticket, source, *directEntity)
			if err != nil {
				return fmt.Errorf("apply successful provider response: capture publication before: %w", err)
			}
		}
		var accepted acceptedProviderSourceChanges
		var secondary []catalogdb.MatchingRelease
		if !replayed && !reuse {
			// A fresh Recording can restore scoring evidence even when its
			// content revision and publication metadata stay unchanged.
			if directEntity != nil && (directEntity.Kind == "recording" || directEntity.Kind == "artist") {
				var err error
				secondary, err = publishedDependencyEditions(ctx, tx, source, *directEntity)
				if err != nil {
					return fmt.Errorf("apply successful provider response: capture dependent editions: %w", err)
				}
			}
			if directEntity != nil && decision.PreviousRevision == 0 {
				// Discovery-only fields are not a direct-lookup baseline.
				var wakes providerLibraryChanges
				if directEntity.Kind == "release" {
					const provisionalReleaseEdges = ` AS edge USING provider_release AS release, provider_source_entity AS entity
							WHERE edge.provider_source_id=? AND edge.provider_id=? AND edge.release_id=release.id
							AND release.provider_id=? AND release.provider_key=?
							AND entity.provider_source_id=edge.provider_source_id AND entity.provider_id=edge.provider_id
							AND entity.entity_kind='release' AND entity.provider_key=release.provider_key AND entity.content_revision IS NULL`
					args := []any{ticket.ProviderSourceID, ticket.ProviderID, ticket.ProviderID, directEntity.ProviderKey}
					credits, err := tx.ExecContext(ctx, `DELETE FROM provider_source_release_artist_credit`+provisionalReleaseEdges, args...)
					if err != nil {
						return fmt.Errorf("apply successful provider response: clear provisional release credits: %w", err)
					}
					tracks, err := writeCatalogEdges(ctx, tx, providerSourceTrackMutation, `DELETE FROM provider_source_release_track`+provisionalReleaseEdges, args...)
					if err != nil {
						return fmt.Errorf("apply successful provider response: clear provisional release tracks: %w", err)
					}
					n, err := credits.RowsAffected()
					if err != nil {
						return fmt.Errorf("count cleared provisional release credits: %w", err)
					}
					if n > 0 || len(tracks) > 0 {
						wakes.releases = append(wakes.releases, directEntity.ProviderKey)
					}
				}
				var priorFields string
				var visibleChanged bool
				err := tx.NewRaw(`UPDATE provider_source_entity SET name='', fields='{}'::jsonb,
					field_evidence='{}'::jsonb, raw_source='{}'::jsonb, authority=0, complete=false
					WHERE provider_source_id=? AND entity_kind=? AND provider_key=? AND content_revision IS NULL
					RETURNING old.fields::text, (old.name,old.fields,old.field_evidence,old.authority,old.complete)
						IS DISTINCT FROM (new.name,new.fields,new.field_evidence,new.authority,new.complete)`,
					ticket.ProviderSourceID, directEntity.Kind, directEntity.ProviderKey).Scan(ctx, &priorFields, &visibleChanged)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("apply successful provider response: initialize direct source: %w", err)
				}
				if visibleChanged {
					wakes.entity(directEntity.Kind, directEntity.ProviderKey, priorFields)
				}
				if err := wakes.notify(ctx, tx, ticket.ProviderID); err != nil {
					return err
				}
			}
			var err error
			accepted, err = applyProviderSourceGraph(ctx, tx, ticket, response.Graph, &cards)
			if err != nil {
				return fmt.Errorf("apply successful provider response: save source projection: %w", err)
			}
			if err := applyProviderGraph(ctx, tx, ticket, response.Graph, accepted); err != nil {
				return fmt.Errorf("apply successful provider response: save graph: %w", err)
			}
			if beforePublication != nil {
				if err := finishMusicBrainzPublicationCapture(ctx, tx, ticket, source, accepted, beforePublication, repository.publicationScorer, response.CatalogMatchLookup || ticket.recordingIdentity != nil); err != nil {
					return fmt.Errorf("apply successful provider response: capture publication after: %w", err)
				}
			}
		}
		if !replayed && directEntity != nil {
			checkedAt := response.FetchedAt
			if err := tx.NewRaw(`SELECT GREATEST(COALESCE(last_successful_check_at, ?), ?)
				FROM provider_source_entity WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`,
				checkedAt, checkedAt, ticket.ProviderSourceID, directEntity.Kind, directEntity.ProviderKey).Scan(ctx, &checkedAt); err != nil {
				return fmt.Errorf("apply successful provider response: read content freshness: %w", err)
			}
			if err := recordProviderContent(ctx, tx, ticket, *directEntity, decision, checkedAt); err != nil {
				return fmt.Errorf("apply successful provider response: record content: %w", err)
			}
			if err := refreshEditionPairs(ctx, tx, source, ticket, secondary); err != nil {
				return fmt.Errorf("apply successful provider response: refresh dependent pairs: %w", err)
			}
			if directEntity.Kind == "release" && directEntity.Complete {
				if _, ok := accepted.TracksReleaseKeys[directEntity.ProviderKey]; ok || equal {
					var directTracks bool
					var revision int64
					if err := tx.NewRaw(`SELECT COALESCE(`+directReleaseTracksSQL+`
						AND (? OR field_evidence#>>'{__tracks,fetch_order}'=?::text),false),
						content_revision
						FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
						equal, ticket.FetchOrder, ticket.ProviderSourceID, directEntity.ProviderKey).Scan(ctx, &directTracks, &revision); err != nil {
						return fmt.Errorf("apply successful provider response: inspect accepted tracklist: %w", err)
					}
					if directTracks {
						if err := recordMusicBrainzEnrichmentIntentTx(ctx, tx, ticket.ProviderSourceID, ticket.ConfigurationIdentity, musicBrainzEnrichmentRelease, uuid.MustParse(directEntity.ProviderKey), revision, equal); err != nil {
							return fmt.Errorf("apply successful provider response: %w", err)
						}
					}
				}
			}
			if directEntity.Kind == "release" && response.ReleaseURLRelationsIncluded {
				if err := syncProviderReleaseArtwork(ctx, tx, ticket, response.FetchedAt); err != nil {
					return fmt.Errorf("apply successful provider response: sync artwork lookup: %w", err)
				}
			}
		}
		if response.Delivery != nil {
			// A replay skipped the original cache claim. Bind its downstream
			// receipts to the still-current reservation before saving them.
			if replayed {
				result, err := tx.ExecContext(ctx, `UPDATE provider_response_cache
					SET delivery_replay_count=delivery_replay_count+1
					WHERE provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?
					AND accepted_generation=generation AND accepted_payload_sha256=?`,
					ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder, wireHash[:])
				if err != nil {
					return fmt.Errorf("record delivery replay: %w", err)
				}
				if n, err := result.RowsAffected(); err != nil {
					return fmt.Errorf("count delivery replays: %w", err)
				} else if n != 1 {
					return errProviderReservationSettled
				}
			}
			if err := delivery.save(ctx, tx, ticket, "response", response.Payload); err != nil {
				return err
			}
			if delivery.kind == "provider_artist_lookup" || delivery.kind == "provider_release_lookup" {
				// delivery.save owns the operation lock through commit. Pin
				// effective links before a newer independent response can win.
				waiting, err := waitingMediaLookup(ctx, tx, delivery.fence.OperationID, delivery.fence.Attempt)
				if err != nil {
					return err
				}
				if waiting {
					op := &Operation{ID: delivery.fence.OperationID, Attempt: delivery.fence.Attempt, Kind: delivery.kind,
						ProviderSourceID: &ticket.ProviderSourceID, ProviderCacheKey: &ticket.CacheKey,
						ProviderConfigurationIdentity: &ticket.ConfigurationIdentity}
					if _, err := pinMediaVersion(ctx, tx, op, true); err != nil {
						return err
					}
				}
			}
			if err := captureMatchingArtistResponse(ctx, tx, *response.Delivery, source, ticket.CacheKey,
				response.Payload, nullablePointer(response.Revision)); err != nil {
				return fmt.Errorf("apply successful provider response: capture accepted artist response: %w", err)
			}
			if err := repository.captureManualPickerSearchResult(ctx, tx, *response.Delivery, ticket, response.Payload, response.Revision); err != nil {
				return fmt.Errorf("apply successful provider response: capture manual picker result: %w", err)
			}
			if err := repository.captureAutomaticFallbackSearchReceipt(ctx, tx, *response.Delivery, ticket, response.Payload, response.Revision); err != nil {
				return fmt.Errorf("apply successful provider response: capture automatic fallback search receipt: %w", err)
			}
			var requestID, selectedMBID uuid.UUID
			manualErr := tx.NewRaw(`SELECT admission.request_id,admission.selected_release_mbid FROM manual_matching_admission admission
				JOIN operation ON operation.id=admission.lookup_operation_id
				WHERE admission.lookup_operation_id=? AND admission.cache_key=? AND operation.kind='provider_release_lookup'`, response.Delivery.OperationID, ticket.CacheKey).Scan(ctx, &requestID, &selectedMBID)
			if manualErr != nil && !errors.Is(manualErr, sql.ErrNoRows) {
				return fmt.Errorf("apply successful provider response: resolve manual lookup: %w", manualErr)
			}
			if manualErr == nil {
				if ticket.CacheKey != "release-lookup:"+strings.ToLower(selectedMBID.String()) || !response.Graph.Complete {
					return fmt.Errorf("apply successful provider response: manual release projection is incomplete or mismatched")
				}
				var manualPayload []byte
				if err := tx.NewRaw(`SELECT payload FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
					ticket.ProviderSourceID, ticket.CacheKey).Scan(ctx, &manualPayload); err != nil {
					return fmt.Errorf("apply successful provider response: read accepted manual response: %w", err)
				}
				payloadDigest := sha256.Sum256(manualPayload)
				exists, err := verifyManualLookupCapture(ctx, tx, requestID, response.Delivery.OperationID, ticket.ProviderSourceID,
					ticket.ConfigurationIdentity, ticket.CacheKey, payloadDigest[:], nullablePointer(response.Revision))
				if err != nil {
					return fmt.Errorf("apply successful provider response: verify manual capture: %w", err)
				}
				if !exists {
					projectionSnapshot, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, ticket.ConfigurationIdentity,
						[]string{selectedMBID.String()}, []string{ticket.CacheKey}, false)
					if err != nil {
						return fmt.Errorf("apply successful provider response: read accepted manual projection: %w", err)
					}
					if len(projectionSnapshot.Releases) != 1 || projectionSnapshot.Releases[0].ProviderKey != selectedMBID.String() || !projectionSnapshot.Releases[0].Complete {
						return fmt.Errorf("apply successful provider response: accepted manual release projection is incomplete")
					}
					acceptedResponse := projectionSnapshot.Responses[ticket.CacheKey]
					if acceptedResponse == nil || len(acceptedResponse.Payload) == 0 {
						return fmt.Errorf("apply successful provider response: accepted manual response is missing")
					}
					if err := validatePregapReuseProjection(ctx, tx, source, ticket.CacheKey, acceptedResponse.Payload); err != nil {
						return fmt.Errorf("apply successful provider response: validate manual projection: %w", err)
					}
					historical, err := readMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, ticket.ConfigurationIdentity,
						[]string{selectedMBID.String()}, []string{ticket.CacheKey}, false)
					if err != nil {
						return fmt.Errorf("apply successful provider response: read historical manual projection: %w", err)
					}
					projectionDigest, err := hex.DecodeString(historical.AcceptedProjectionRevision)
					if err != nil || len(projectionDigest) != sha256.Size {
						return fmt.Errorf("apply successful provider response: accepted manual projection revision is invalid")
					}
					canonical, err := json.Marshal(projectionSnapshot.CanonicalDependencies)
					if err != nil || string(canonical) == "null" {
						return fmt.Errorf("apply successful provider response: manual canonical dependencies are unavailable")
					}
					if _, err := tx.NewRaw(`INSERT INTO manual_matching_lookup_seal
					(request_id,lookup_operation_id,provider_source_id,configuration_identity,cache_key,payload_sha256,cache_revision,projection_sha256,canonical_dependencies)
					SELECT admission.request_id,admission.lookup_operation_id,?,?,?, ?,NULLIF(?,''),?,?::jsonb
					FROM manual_matching_admission admission
					WHERE admission.lookup_operation_id=? AND admission.cache_key=? AND EXISTS (
						SELECT 1 FROM operation WHERE id=admission.lookup_operation_id AND kind='provider_release_lookup')
					ON CONFLICT (request_id) DO NOTHING`, ticket.ProviderSourceID, ticket.ConfigurationIdentity, ticket.CacheKey,
						payloadDigest[:], response.Revision, projectionDigest, string(canonical), response.Delivery.OperationID, ticket.CacheKey).Exec(ctx); err != nil {
						return fmt.Errorf("apply successful provider response: capture manual lookup response: %w", err)
					}
					if _, err := verifyManualLookupCapture(ctx, tx, requestID, response.Delivery.OperationID, ticket.ProviderSourceID,
						ticket.ConfigurationIdentity, ticket.CacheKey, payloadDigest[:], nullablePointer(response.Revision)); err != nil {
						return fmt.Errorf("apply successful provider response: verify manual capture: %w", err)
					}
				}
			}
		}
		if !replayed && !equal {
			if err := requestProviderRefreshPublicationReconciliation(ctx, tx, ticket, accepted); err != nil {
				return fmt.Errorf("apply successful provider response: request publication reconciliation: %w", err)
			}
		}
		if !replayed {
			if err := cards.advanceChanges(ctx, tx); err != nil {
				return err
			}
			return cards.validateCardWrites(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if direct && musicBrainzSource && response.Browse == nil {
		slog.DebugContext(ctx, "musicbrainz direct write completed", "kind", kind, "mbid", mbid, "transaction_duration_ms", time.Since(started).Milliseconds())
	}
	return acceptedPayload, nil
}

var errProviderReservationSettled = errors.New("apply successful provider response: reservation is stale or already settled")

// Equal content consumes the new generation and wire digest, but keeps the
// original payload, revision and fetch time. A lookup issue and a successful
// response compete on this same reservation even after a merge removes the issue.
func claimProviderSuccess(ctx context.Context, tx bun.Tx, response ProviderSuccessfulResponse, digest []byte, equal, canonical bool) error {
	ticket := response.Ticket
	var configuration any
	if canonical {
		configuration = ticket.ConfigurationIdentity
	}
	query := `UPDATE provider_response_cache SET accepted_generation=generation,
		accepted_payload_sha256=?, accepted_configuration_identity=?`
	args := []any{digest, configuration}
	if !equal {
		query += `,payload=?::jsonb,fetched_at=?,revision=NULLIF(?,'')`
		args = append(args, string(response.Payload), response.FetchedAt, response.Revision)
	}
	query += ` WHERE provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?
		AND (accepted_generation IS NULL OR accepted_generation<generation)
		AND (lookup_issue_generation IS NULL OR lookup_issue_generation<generation)`
	args = append(args, ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder)
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("apply successful provider response: save response: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("apply successful provider response: count accepted response: %w", err)
	}
	if n != 1 {
		return errProviderReservationSettled
	}
	return nil
}

// The companion represents effective source relations, not the most recent
// wire payload, which can legitimately omit an already accepted field.
func syncProviderReleaseArtwork(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, fetchedAt time.Time) error {
	artworkKey := "release-url-lookup-v1:" + strings.TrimPrefix(ticket.CacheKey, "release-lookup:")
	_, err := tx.NewRaw(`INSERT INTO provider_response_cache
		(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order)
		SELECT ?,?,?,jsonb_build_object('relations', COALESCE(NULLIF(fields->'relations', 'null'::jsonb), '[]'::jsonb)),?,?,?
		FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?
			AND jsonb_exists(fields, 'relations') AND (field_evidence->'relations'->>'authority')::int=3
		ON CONFLICT (provider_source_id,cache_key) DO UPDATE SET
			payload=EXCLUDED.payload, fetched_at=EXCLUDED.fetched_at,
			generation=EXCLUDED.generation, fetch_order=EXCLUDED.fetch_order
		WHERE provider_response_cache.payload IS DISTINCT FROM EXCLUDED.payload`,
		ticket.ProviderSourceID, ticket.ProviderID, artworkKey, fetchedAt, ticket.Generation, ticket.FetchOrder,
		ticket.ProviderSourceID, strings.TrimPrefix(ticket.CacheKey, "release-lookup:")).Exec(ctx)
	return err
}

func validateDirectRecordingObservation(response ProviderSuccessfulResponse, providerCode, deliveryKind string) error {
	if providerCode != "musicbrainz" {
		return nil
	}
	invalid := errors.New("apply successful provider response: recording evidence requires its direct lookup")
	directKey := ""
	for _, entity := range response.Graph.Entities {
		if _, browse := entity.FieldEvidence[RecordingBrowseEvidence]; browse {
			return invalid
		}
		marker, marked := entity.FieldEvidence[DirectRecordingLookupEvidence]
		if entity.Kind != "recording" && !marked {
			continue
		}
		var payload struct {
			ID string `json:"id"`
		}
		id, err := uuid.Parse(entity.ProviderKey)
		if directKey != "" || entity.Kind != "recording" || !marked || marker.Authority != 3 || err != nil || entity.ProviderKey != id.String() ||
			response.Ticket.CacheKey != "recording-lookup:"+entity.ProviderKey ||
			(deliveryKind != "" && deliveryKind != "provider_recording_lookup") ||
			json.Unmarshal(response.Payload, &payload) != nil || !strings.EqualFold(payload.ID, entity.ProviderKey) {
			return invalid
		}
		directKey = entity.ProviderKey
	}
	for _, recording := range response.Graph.Recordings {
		if (recording.Title != "" || len(recording.Metadata) != 0 || len(recording.RawSource) != 0) &&
			(directKey == "" || recording.ProviderKey != directKey) {
			return invalid
		}
	}
	return nil
}

// Sparse graph fields may omit an ID, but must never assert another identity.
func providerLookupObjectIdentity(raw json.RawMessage, key string) bool {
	if len(raw) == 0 {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return false
	}
	if _, err := musicbrainz.DecodeGenres(fields["genres"]); err != nil {
		return false
	}
	value, present := fields["id"]
	if !present {
		return true
	}
	var id string
	return json.Unmarshal(value, &id) == nil && strings.EqualFold(id, key)
}

func validReleaseLookupReuse(cacheKey string, payload json.RawMessage) bool {
	key, ok := strings.CutPrefix(cacheKey, "release-lookup:")
	id, err := uuid.Parse(key)
	return ok && err == nil && id != uuid.Nil && key == id.String() &&
		musicbrainz.ValidateLookupPayload("release", key, payload) == nil
}

type ManualPickerDelivery struct {
	Registered bool
	Incoming   bool
	Captured   bool
}

// ReadManualPickerDelivery reports whether this currently claimed
// delivery already owns an immutable picker result. It deliberately does not
// consult the mutable response cache: after a crash, a newer cache generation
// must not replace the result captured by the earlier delivery.
func (repository *ProviderCacheRepository) ReadManualPickerDelivery(ctx context.Context, fence ProviderDeliveryFence) (ManualPickerDelivery, error) {
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return ManualPickerDelivery{}, fmt.Errorf("read captured manual picker result: delivery fence is required")
	}
	var page ManualPickerDelivery
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var kind, state, operationIdentity, operationCacheKey string
		var attempt int
		var epoch int64
		var jobID sql.NullInt64
		var sourceID uuid.UUID
		if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_source_id,provider_configuration_identity,provider_cache_key,provider_execution_epoch
			FROM operation WHERE id=? FOR SHARE`, fence.OperationID).Scan(ctx, &kind, &state, &attempt, &jobID, &sourceID, &operationIdentity, &operationCacheKey, &epoch); err != nil {
			return err
		}
		if (kind != "provider_artist_search" && kind != "provider_release_search" && kind != "provider_artist_release_browse") ||
			state != "running" || attempt != fence.Attempt || !jobID.Valid || jobID.Int64 != fence.RiverJobID || epoch != fence.ExecutionEpoch {
			return fmt.Errorf("read captured manual picker result: delivery is stale")
		}
		var payload string
		var group uuid.UUID
		err := tx.NewRaw(`SELECT search.group_id, result.request_id IS NOT NULL,
			CASE WHEN (`+manualPickerPageMatchesSQL+`) IS TRUE
				AND result.group_id=search.group_id AND result.search_kind=search.search_kind
				AND result.provider_source_id=search.provider_source_id
				AND result.configuration_identity=search.configuration_identity AND result.cache_key=search.cache_key
				THEN result.payload::text ELSE '' END
			FROM manual_picker_search search
			LEFT JOIN manual_picker_search_result result USING(request_id)
			WHERE search.operation_id=? AND search.provider_source_id=?
			AND search.configuration_identity=? AND search.cache_key=?
			AND 'provider_' || search.search_kind=?`,
			fence.OperationID, sourceID, operationIdentity, operationCacheKey, kind).Scan(ctx, &group, &page.Captured, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		page.Registered, page.Incoming = true, group != uuid.Nil
		if !page.Captured {
			return nil
		}
		if _, err := musicbrainz.DecodeManualPage(strings.TrimPrefix(kind, "provider_"), []byte(payload), page.Incoming); err != nil {
			return errors.New("invalid captured manual picker page")
		}
		return nil
	})
	if err != nil {
		return ManualPickerDelivery{}, fmt.Errorf("read captured manual picker result: %w", err)
	}
	return page, nil
}

func nullableString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type acceptedProviderSourceChanges struct {
	ReleaseKeys        map[string]struct{}
	RecordingKeys      map[string]struct{}
	ArtistKeys         map[string]struct{}
	TracksReleaseKeys  map[string]struct{}
	CreditsReleaseKeys map[string]struct{}
}

func providerEvidenceForMerge(current []byte, entity ProviderSourceEntity, order int64) (map[string]catalogdb.FieldEvidence, error) {
	stored := make(map[string]catalogdb.FieldEvidence)
	if entity.Kind != "recording" {
		err := json.Unmarshal(current, &stored)
		return stored, err
	}
	// A fresh recording replaces both proof markers. Decode only the fields
	// that still compete on authority, even when an old marker is malformed.
	var previous map[string]json.RawMessage
	if err := json.Unmarshal(current, &previous); err != nil {
		return nil, err
	}
	for _, key := range []string{DirectRecordingLookupEvidence, RecordingBrowseEvidence} {
		delete(previous, key)
		if marker, ok := entity.FieldEvidence[key]; ok {
			marker.FetchOrder = order
			stored[key] = marker
		}
	}
	for key, raw := range previous {
		var field catalogdb.FieldEvidence
		if err := json.Unmarshal(raw, &field); err != nil {
			return nil, err
		}
		stored[key] = field
	}
	return stored, nil
}

func applyProviderSourceGraph(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, graph ProviderGraph, cards *musicBrainzGraphCapture) (acceptedProviderSourceChanges, error) {
	var wakes providerLibraryChanges
	accepted := acceptedProviderSourceChanges{
		ReleaseKeys: make(map[string]struct{}), RecordingKeys: make(map[string]struct{}),
		ArtistKeys: make(map[string]struct{}), TracksReleaseKeys: make(map[string]struct{}), CreditsReleaseKeys: make(map[string]struct{}),
	}
	for _, entity := range graph.Entities {
		if entity.ProviderKey == "" || (entity.Kind != "artist" && entity.Kind != "release" && entity.Kind != "recording") || entity.Authority < 0 {
			return acceptedProviderSourceChanges{}, fmt.Errorf("source entity kind, provider key, and authority are required")
		}
		fields, err := providerJSON(entity.Fields, true)
		if err != nil {
			return acceptedProviderSourceChanges{}, fmt.Errorf("source entity fields: %w", err)
		}
		raw, err := providerJSON(entity.RawSource, false)
		if err != nil {
			return acceptedProviderSourceChanges{}, fmt.Errorf("source entity source: %w", err)
		}
		const snapshotColumns = `fields::text, field_evidence::text, raw_source::text, content_revision, name, authority, complete, fetch_order`
		var currentFields, currentEvidence, currentRaw, currentName string
		var contentRevision sql.NullInt64
		var currentAuthority int
		var currentComplete bool
		var currentFetchOrder int64
		snapshot := []any{&currentFields, &currentEvidence, &currentRaw, &contentRevision, &currentName, &currentAuthority, &currentComplete, &currentFetchOrder}
		err = tx.NewRaw(`SELECT `+snapshotColumns+` FROM provider_source_entity
			WHERE provider_source_id=? AND provider_id=? AND entity_kind=? AND provider_key=?`,
			ticket.ProviderSourceID, ticket.ProviderID, entity.Kind, entity.ProviderKey).Scan(ctx, snapshot...)
		if errors.Is(err, sql.ErrNoRows) {
			initialRaw := raw
			if entity.Kind == "release" {
				// Collection fields are installed only after their shared winner is chosen.
				initialRaw = "{}"
			}
			err = tx.NewRaw(`INSERT INTO provider_source_entity
				(provider_source_id, provider_id, entity_kind, provider_key, name, fields, field_evidence, raw_source, authority, complete, fetch_order)
				VALUES (?, ?, ?, ?, '', '{}'::jsonb, '{}'::jsonb, ?::jsonb, ?, false, ?)
				ON CONFLICT (provider_source_id, entity_kind, provider_key) DO NOTHING RETURNING `+snapshotColumns,
				ticket.ProviderSourceID, ticket.ProviderID, entity.Kind, entity.ProviderKey, initialRaw, entity.Authority, ticket.FetchOrder).Scan(ctx, snapshot...)
			if errors.Is(err, sql.ErrNoRows) {
				return acceptedProviderSourceChanges{}, fmt.Errorf("source entity appeared after projection read: %w", errMusicBrainzMergeStale)
			}
			if err != nil {
				return acceptedProviderSourceChanges{}, fmt.Errorf("initialize source entity projection: %w", err)
			}
			wakes.entity(entity.Kind, entity.ProviderKey)
			if cards.sourceID != uuid.Nil {
				cards.markChanged(entity.Kind, entity.ProviderKey)
			}
		} else if err != nil {
			return acceptedProviderSourceChanges{}, fmt.Errorf("read source entity projection: %w", err)
		}
		if contentRevision.Valid && ticket.CacheKey != entity.Kind+"-lookup:"+entity.ProviderKey {
			continue
		}
		storedFields := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(currentFields), &storedFields); err != nil {
			return acceptedProviderSourceChanges{}, err
		}
		storedEvidence, err := providerEvidenceForMerge([]byte(currentEvidence), entity, ticket.FetchOrder)
		if err != nil {
			return acceptedProviderSourceChanges{}, err
		}
		incomingFields := map[string]json.RawMessage{}
		if err := json.Unmarshal(json.RawMessage(fields), &incomingFields); err != nil {
			return acceptedProviderSourceChanges{}, err
		}
		providerEffectiveName(entity, incomingFields)
		var previousTitle *string
		if entity.Kind == "release" {
			previousTitle, _ = acceptedAlbumTitle(storedFields, storedEvidence)
		}
		changed := false
		acceptedFieldChanged := false
		collectionFields := map[string]string{
			"normalized_tracks":         "__tracks",
			"normalized_artist_credits": "__credits",
		}
		collectionInput := map[string]string{
			"normalized_tracks":         "media",
			"normalized_artist_credits": "artist-credit",
		}
		acceptedCollections := make(map[string]bool)
		if entity.Kind == "release" {
			for field, marker := range collectionFields {
				if !providerJSONArray(incomingFields[field]) || !providerJSONArray(incomingFields[collectionInput[field]]) {
					continue
				}
				authority := entity.Authority
				if evidence, ok := entity.FieldEvidence[field]; ok {
					authority = evidence.Authority
				}
				wins := true
				for _, key := range []string{field, marker, collectionInput[field]} {
					previous, exists := storedEvidence[key]
					if exists && (authority < previous.Authority || authority == previous.Authority && ticket.FetchOrder <= previous.FetchOrder) {
						wins = false
					}
				}
				if wins {
					storedFields[field] = incomingFields[field]
					storedFields[collectionInput[field]] = incomingFields[collectionInput[field]]
					evidence := catalogdb.FieldEvidence{Authority: authority, FetchOrder: ticket.FetchOrder}
					storedEvidence[field], storedEvidence[marker], storedEvidence[collectionInput[field]] = evidence, evidence, evidence
					acceptedCollections[marker] = true
					changed, acceptedFieldChanged = true, true
				}
			}
		}
		applyField := func(key string, value json.RawMessage, supplied bool) {
			if !supplied {
				return
			}
			incomingAuthority := entity.Authority
			evidenceKey := key
			if key == "name" && entity.Name != "" && (entity.Kind == "release" || entity.Kind == "recording") {
				if _, ok := entity.FieldEvidence["title"]; ok {
					evidenceKey = "title"
				}
			}
			if evidence, ok := entity.FieldEvidence[evidenceKey]; ok {
				incomingAuthority = evidence.Authority
			}
			previous, exists := storedEvidence[key]
			if !exists || incomingAuthority > previous.Authority ||
				(incomingAuthority == previous.Authority && ticket.FetchOrder > previous.FetchOrder) {
				storedFields[key] = value
				storedEvidence[key] = catalogdb.FieldEvidence{Authority: incomingAuthority, FetchOrder: ticket.FetchOrder}
				changed = true
				acceptedFieldChanged = true
			}
		}
		for key, value := range incomingFields {
			if _, collection := collectionFields[key]; entity.Kind == "release" && (collection || key == "media" || key == "artist-credit" || key == "__tracks" || key == "__credits") {
				continue
			}
			applyField(key, value, true)
		}
		if entity.Kind == "release" {
			var oldRaw, newRaw map[string]json.RawMessage
			if json.Unmarshal([]byte(currentRaw), &oldRaw) != nil || json.Unmarshal([]byte(raw), &newRaw) != nil || newRaw == nil {
				return acceptedProviderSourceChanges{}, fmt.Errorf("invalid release raw source")
			}
			for field, marker := range map[string]string{"media": "__tracks", "artist-credit": "__credits"} {
				if !acceptedCollections[marker] {
					if value, ok := oldRaw[field]; ok {
						newRaw[field] = value
					} else {
						delete(newRaw, field)
					}
				}
			}
			encoded, err := json.Marshal(newRaw)
			if err != nil {
				return acceptedProviderSourceChanges{}, err
			}
			raw = string(encoded)
		}
		encodedFields, err := json.Marshal(storedFields)
		if err != nil {
			return acceptedProviderSourceChanges{}, err
		}
		encodedEvidence, err := json.Marshal(storedEvidence)
		if err != nil {
			return acceptedProviderSourceChanges{}, err
		}
		if changed || (entity.Complete && !currentComplete) {
			// Compare the original projection, not the maps mutated during
			// winner selection. An accepted field or collection requires a
			// successful write before downstream code may publish it.
			set := `complete=true`
			var args []any
			if changed {
				// Don't send an identical raw document both as a value and
				// as part of the original projection in the predicate.
				var rawUpdate any
				if raw != currentRaw {
					rawUpdate = raw
				}
				set = `fields=?::jsonb, field_evidence=?::jsonb,
					name=COALESCE(NULLIF((?::jsonb->>'name'), ''), name), raw_source=COALESCE(?::jsonb, raw_source),
					authority=GREATEST(authority, ?), complete=complete OR ?, fetch_order=GREATEST(fetch_order, ?), updated_at=now()`
				args = []any{string(encodedFields), string(encodedEvidence), string(encodedFields), rawUpdate,
					entity.Authority, entity.Complete, ticket.FetchOrder}
			}
			args = append(args, ticket.ProviderSourceID, ticket.ProviderID, entity.Kind, entity.ProviderKey,
				currentFields, currentEvidence, currentRaw, contentRevision, currentName, currentAuthority, currentComplete, currentFetchOrder)
			// The graph fence also observes raw source and fetch order, but
			// changes limited to those columns do not wake library readers.
			var effectiveChange, visibleChanged bool
			err := tx.NewRaw(`UPDATE provider_source_entity SET `+set+`
				WHERE provider_source_id=? AND provider_id=? AND entity_kind=? AND provider_key=?
				AND fields::text=? AND field_evidence::text=? AND raw_source::text=? AND content_revision IS NOT DISTINCT FROM ?::bigint
				AND name=? AND authority=? AND complete=? AND fetch_order=?
				RETURNING (old.name,old.fields,old.field_evidence,old.raw_source,old.authority,old.complete,old.fetch_order)
				IS DISTINCT FROM (new.name,new.fields,new.field_evidence,new.raw_source,new.authority,new.complete,new.fetch_order),
				(old.name,old.fields,old.field_evidence,old.authority,old.complete)
				IS DISTINCT FROM (new.name,new.fields,new.field_evidence,new.authority,new.complete)`, args...).Scan(ctx, &effectiveChange, &visibleChanged)
			if errors.Is(err, sql.ErrNoRows) {
				return acceptedProviderSourceChanges{}, fmt.Errorf("source entity projection changed: %w", errMusicBrainzMergeStale)
			}
			if err != nil {
				return acceptedProviderSourceChanges{}, fmt.Errorf("update source entity projection: %w", err)
			}
			if effectiveChange && cards.sourceID != uuid.Nil {
				cards.markChanged(entity.Kind, entity.ProviderKey)
			}
			if visibleChanged {
				wakes.entity(entity.Kind, entity.ProviderKey, currentFields, string(encodedFields))
				if previousTitle != nil {
					after, _ := acceptedAlbumTitle(storedFields, storedEvidence)
					if err := refreshMatchedReleaseTitle(ctx, tx, ticket, entity.ProviderKey, previousTitle, after); err != nil {
						return acceptedProviderSourceChanges{}, err
					}
				}
			}
		}
		if acceptedFieldChanged {
			switch entity.Kind {
			case "release":
				accepted.ReleaseKeys[entity.ProviderKey] = struct{}{}
			case "recording":
				accepted.RecordingKeys[entity.ProviderKey] = struct{}{}
			case "artist":
				accepted.ArtistKeys[entity.ProviderKey] = struct{}{}
			}
		}
		if acceptedCollections["__tracks"] {
			accepted.TracksReleaseKeys[entity.ProviderKey] = struct{}{}
		}
		if acceptedCollections["__credits"] {
			accepted.CreditsReleaseKeys[entity.ProviderKey] = struct{}{}
		}
	}
	return accepted, wakes.notify(ctx, tx, ticket.ProviderID)
}

func providerJSONArray(value json.RawMessage) bool {
	var values []json.RawMessage
	return len(value) > 0 && string(bytes.TrimSpace(value)) != "null" && json.Unmarshal(value, &values) == nil
}

func validProviderJSON(value json.RawMessage, allowArray bool) error {
	if len(value) == 0 || !json.Valid(value) {
		return fmt.Errorf("JSON value is required")
	}
	var decoded any
	if err := json.Unmarshal(value, &decoded); err != nil {
		return err
	}
	switch decoded.(type) {
	case map[string]any:
		return nil
	case []any:
		if allowArray {
			return nil
		}
	}
	return fmt.Errorf("expected JSON object or array")
}

func providerJSON(value json.RawMessage, objectOnly bool) (string, error) {
	if len(value) == 0 {
		return "{}", nil
	}
	if err := validProviderJSON(value, !objectOnly); err != nil {
		return "", err
	}
	return string(value), nil
}

func applyProviderGraph(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, graph ProviderGraph, changes acceptedProviderSourceChanges) error {
	if len(graph.Entities) == 0 {
		for _, recording := range graph.Recordings {
			if recording.Title != "" || len(recording.Metadata) > 0 || len(recording.RawSource) > 0 {
				return fmt.Errorf("provider graph entities are required for an observed recording")
			}
		}
		for _, artist := range graph.Artists {
			if len(artist.Metadata) > 0 || len(artist.RawSource) > 0 {
				return fmt.Errorf("provider graph entities are required for an observed artist")
			}
		}
		if len(graph.Releases) > 0 || len(graph.Credits) > 0 || len(graph.Tracks) > 0 {
			return fmt.Errorf("provider graph entities are required for a nonempty graph")
		}
		if len(graph.Recordings) == 0 && len(graph.Artists) == 0 {
			// A valid empty search response carries no graph rows to project.
			return nil
		}
	}
	providerID := ticket.ProviderID
	registry := musicBrainzGraphCapture{providerID: providerID}
	for _, group := range providerGraphRegistryKeys(graph) {
		if err := registry.observe(ctx, tx, group.kind, group.keys...); err != nil {
			return err
		}
	}
	identities, err := readProviderGraphIdentities(ctx, tx, providerID, graph)
	if err != nil {
		return err
	}
	searchOrBrowse := strings.Contains(ticket.CacheKey, "-search:") ||
		strings.HasPrefix(ticket.CacheKey, "artist-release-browse:")
	artistLookup := strings.HasPrefix(ticket.CacheKey, "artist-lookup:")
	releaseLookup := strings.HasPrefix(ticket.CacheKey, "release-lookup:")
	artistIDs := make(map[uuid.UUID]uuid.UUID, len(graph.Artists))
	releaseIDs := make(map[uuid.UUID]uuid.UUID, len(graph.Releases))
	recordingIDs := make(map[uuid.UUID]uuid.UUID, len(graph.Recordings))
	directRecordings := make(map[string]bool)
	for _, entity := range graph.Entities {
		if _, marked := entity.FieldEvidence[DirectRecordingLookupEvidence]; entity.Kind == "recording" && marked {
			directRecordings[entity.ProviderKey] = true
		}
	}
	for index := range graph.Artists {
		artist := &graph.Artists[index]
		if artist.ID == uuid.Nil || artist.ProviderKey == "" {
			return fmt.Errorf("artist id and provider key are required")
		}
		metadata, err := providerJSON(artist.Metadata, true)
		if err != nil {
			return fmt.Errorf("artist metadata: %w", err)
		}
		raw, err := providerJSON(artist.RawSource, false)
		if err != nil {
			return fmt.Errorf("artist source: %w", err)
		}
		insertName, insertMetadata, insertRaw := artist.Name, metadata, raw
		if searchOrBrowse {
			insertName, insertMetadata, insertRaw = "", "{}", "{}"
		}
		updateMetadata := !searchOrBrowse && len(artist.Metadata) > 0
		updateRaw := !searchOrBrowse && len(artist.RawSource) > 0
		updateName := artistLookup && artist.Name != ""
		inputID := artist.ID
		// A resolved identity-only observation needs no registry write. Keep
		// the original path for display/JSON values the insert would validate.
		if id, ok := identities[graphIdentity{"artist", artist.ProviderKey}]; ok && insertName == "" && !updateName && !updateMetadata && !updateRaw {
			artist.ID = id
			artistIDs[inputID] = id
			continue
		}
		if err := registry.writeRegistry(ctx, tx, "artist", artist.ProviderKey, artist.ID, `INSERT INTO provider_artist(id, provider_id, provider_key, name, metadata, raw_source)
			VALUES (?, ?, ?, ?, ?::jsonb, ?::jsonb)
			ON CONFLICT (provider_id, provider_key) DO UPDATE SET
			name=CASE WHEN ? THEN EXCLUDED.name ELSE provider_artist.name END,
			metadata=CASE WHEN ? THEN EXCLUDED.metadata ELSE provider_artist.metadata END,
			raw_source=CASE WHEN ? THEN EXCLUDED.raw_source ELSE provider_artist.raw_source END, updated_at=now()
			WHERE (? OR ? OR ?) AND NOT (? AND EXISTS (SELECT 1 FROM provider_source_entity
				WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=EXCLUDED.provider_key AND content_revision IS NOT NULL))
			RETURNING old.id IS NULL`,
			artist.ID, providerID, artist.ProviderKey, insertName, insertMetadata, insertRaw,
			artistLookup, updateMetadata, updateRaw,
			updateName, updateMetadata, updateRaw,
			searchOrBrowse, ticket.ProviderSourceID); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT id FROM provider_artist WHERE provider_id=? AND provider_key=?`, providerID, artist.ProviderKey).Scan(ctx, &artist.ID); err != nil {
			return err
		}
		artistIDs[inputID] = artist.ID
	}
	for index := range graph.Releases {
		release := &graph.Releases[index]
		if release.ID == uuid.Nil || release.ProviderKey == "" {
			return fmt.Errorf("release id and provider key are required")
		}
		metadata, err := providerJSON(release.Metadata, true)
		if err != nil {
			return fmt.Errorf("release metadata: %w", err)
		}
		raw, err := providerJSON(release.RawSource, false)
		if err != nil {
			return fmt.Errorf("release source: %w", err)
		}
		insertTitle, insertMetadata, insertRaw := release.Title, metadata, raw
		if searchOrBrowse {
			insertTitle, insertMetadata, insertRaw = "", "{}", "{}"
		}
		updateMetadata := !searchOrBrowse && len(release.Metadata) > 0
		updateRaw := !searchOrBrowse && len(release.RawSource) > 0
		updateTitle := releaseLookup && release.Title != ""
		inputID := release.ID
		if id, ok := identities[graphIdentity{"release", release.ProviderKey}]; ok && insertTitle == "" && !updateTitle && !updateMetadata && !updateRaw {
			release.ID = id
			releaseIDs[inputID] = id
			continue
		}
		if err := registry.writeRegistry(ctx, tx, "release", release.ProviderKey, release.ID, `INSERT INTO provider_release(id, provider_id, provider_key, title, metadata, raw_source)
			VALUES (?, ?, ?, ?, ?::jsonb, ?::jsonb)
			ON CONFLICT (provider_id, provider_key) DO UPDATE SET
			title=CASE WHEN ? THEN EXCLUDED.title ELSE provider_release.title END,
			metadata=CASE WHEN ? THEN EXCLUDED.metadata ELSE provider_release.metadata END,
			raw_source=CASE WHEN ? THEN EXCLUDED.raw_source ELSE provider_release.raw_source END, updated_at=now()
			WHERE (? OR ? OR ?) AND NOT (? AND EXISTS (SELECT 1 FROM provider_source_entity
				WHERE provider_source_id=? AND entity_kind='release' AND provider_key=EXCLUDED.provider_key AND content_revision IS NOT NULL))
			RETURNING old.id IS NULL`,
			release.ID, providerID, release.ProviderKey, insertTitle, insertMetadata, insertRaw,
			releaseLookup, updateMetadata, updateRaw,
			updateTitle, updateMetadata, updateRaw,
			searchOrBrowse, ticket.ProviderSourceID); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, providerID, release.ProviderKey).Scan(ctx, &release.ID); err != nil {
			return err
		}
		releaseIDs[inputID] = release.ID
	}
	for index := range graph.Recordings {
		recording := &graph.Recordings[index]
		if recording.ID == uuid.Nil || recording.ProviderKey == "" {
			return fmt.Errorf("recording id and provider key are required")
		}
		inputID := recording.ID
		updateContent := recording.Title != "" || len(recording.Metadata) > 0 || len(recording.RawSource) > 0
		if id, ok := identities[graphIdentity{"recording", recording.ProviderKey}]; ok && !updateContent {
			recording.ID = id
			recordingIDs[inputID] = id
			continue
		}
		// Every recording named by a graph needs an identity row so release
		// tracks and local bindings can reference it. Search hits and embedded
		// release tracks stop at identity; only a direct observation supplies
		// the provider-wide title, metadata, and raw source.
		if err := registry.writeRegistry(ctx, tx, "recording", recording.ProviderKey, recording.ID, `INSERT INTO provider_recording(id, provider_id, provider_key, title)
			VALUES (?, ?, ?, '') ON CONFLICT (provider_id, provider_key) DO NOTHING RETURNING true`,
			recording.ID, providerID, recording.ProviderKey); err != nil {
			return err
		}
		if updateContent {
			metadata, err := providerJSON(recording.Metadata, true)
			if err != nil {
				return fmt.Errorf("recording metadata: %w", err)
			}
			raw, err := providerJSON(recording.RawSource, false)
			if err != nil {
				return fmt.Errorf("recording source: %w", err)
			}
			if _, err := tx.NewRaw(`UPDATE provider_recording SET
				title=CASE WHEN ? <> '' THEN ? ELSE title END,
				metadata=CASE WHEN ? THEN ?::jsonb ELSE metadata END,
				raw_source=CASE WHEN ? THEN ?::jsonb ELSE raw_source END,
				updated_at=now()
				WHERE provider_id=? AND provider_key=?`,
				recording.Title, recording.Title,
				len(recording.Metadata) > 0 || directRecordings[recording.ProviderKey], metadata,
				len(recording.RawSource) > 0, raw,
				providerID, recording.ProviderKey).Exec(ctx); err != nil {
				return err
			}
		}
		if err := tx.NewRaw(`SELECT id FROM provider_recording WHERE provider_id=? AND provider_key=?`, providerID, recording.ProviderKey).Scan(ctx, &recording.ID); err != nil {
			return err
		}
		recordingIDs[inputID] = recording.ID
	}
	for index := range graph.Credits {
		credit := &graph.Credits[index]
		if id, ok := releaseIDs[credit.ReleaseID]; ok {
			credit.ReleaseID = id
		}
		if id, ok := artistIDs[credit.ArtistID]; ok {
			credit.ArtistID = id
		}
	}
	for index := range graph.Tracks {
		track := &graph.Tracks[index]
		if id, ok := releaseIDs[track.ReleaseID]; ok {
			track.ReleaseID = id
		}
		if id, ok := recordingIDs[track.RecordingID]; ok {
			track.RecordingID = id
		}
	}
	type acceptedCollection struct {
		releaseID       uuid.UUID
		creditAuthority int
		trackAuthority  int
		credits         bool
		tracks          bool
		exactRelease    bool
	}
	acceptedCollections := make(map[uuid.UUID]acceptedCollection)
	for _, entity := range graph.Entities {
		if entity.Kind == "release" {
			_, creditsAccepted := changes.CreditsReleaseKeys[entity.ProviderKey]
			_, tracksAccepted := changes.TracksReleaseKeys[entity.ProviderKey]
			if !creditsAccepted && !tracksAccepted {
				continue
			}
			var releaseID uuid.UUID
			if err := tx.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, providerID, entity.ProviderKey).Scan(ctx, &releaseID); err != nil {
				return err
			}
			var raw string
			if err := tx.NewRaw(`SELECT field_evidence FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, ticket.ProviderSourceID, entity.ProviderKey).Scan(ctx, &raw); err != nil {
				return err
			}
			var evidence map[string]catalogdb.FieldEvidence
			if err := json.Unmarshal([]byte(raw), &evidence); err != nil {
				return err
			}
			credits := evidence["__credits"]
			tracks := evidence["__tracks"]
			// Discovery collections remain available in the source fields for
			// shortlists, but their provisional identities cannot back the
			// permanent track registry or its foreign-keyed source edges.
			canonicalTracks := tracksAccepted && !searchOrBrowse
			if strings.HasPrefix(ticket.CacheKey, "release-lookup:") && tracks.Authority < 3 {
				canonicalTracks = false
			}
			acceptedCollections[releaseID] = acceptedCollection{
				releaseID:       releaseID,
				creditAuthority: credits.Authority,
				trackAuthority:  tracks.Authority,
				credits:         creditsAccepted,
				tracks:          canonicalTracks,
				exactRelease:    ticket.CacheKey == "release-lookup:"+entity.ProviderKey && tracks.Authority >= 3,
			}
		}
	}
	// Keep the global track table as an identity registry only. Collection order
	// and presence belong to the source projection below, never to this row.
	aliasProof := musicBrainzGraphCapture{providerID: providerID}
	for _, track := range graph.Tracks {
		if track.ID == uuid.Nil || track.ReleaseID == uuid.Nil || track.RecordingID == uuid.Nil || track.Medium < 0 || track.Position < 0 {
			return fmt.Errorf("valid release track position is required")
		}
		accepted, ok := acceptedCollections[track.ReleaseID]
		if !ok || !accepted.tracks {
			continue
		}
		if id, ok := releaseIDs[track.ReleaseID]; ok {
			track.ReleaseID = id
		}
		if id, ok := recordingIDs[track.RecordingID]; ok {
			track.RecordingID = id
		}
		if _, err := writeCatalogEdges(ctx, tx, providerTrackMutation, `INSERT INTO provider_release_track(id, provider_id, release_id, recording_id, medium, position, displayed_number, present, authority, fetch_order)
			VALUES (?, ?, ?, ?, NULL, NULL, ?, false, 0, 0) ON CONFLICT (provider_id, id) DO NOTHING`,
			track.ID, providerID, track.ReleaseID, track.RecordingID, track.DisplayedNumber); err != nil {
			return err
		}
		var identity struct {
			ReleaseID   uuid.UUID `bun:"release_id"`
			RecordingID uuid.UUID `bun:"recording_id"`
		}
		if err := tx.NewRaw(`SELECT release_id, recording_id FROM provider_release_track WHERE provider_id=? AND id=?`, providerID, track.ID).Scan(ctx, &identity); err != nil {
			return err
		}
		if identity.ReleaseID != track.ReleaseID {
			return fmt.Errorf("provider track identity conflicts with its existing provider key")
		}
		if identity.RecordingID != track.RecordingID {
			if !accepted.exactRelease {
				return fmt.Errorf("provider track identity conflicts with its existing provider key")
			}
			equal, err := compareRecordingAliases(ctx, tx, providerID, identity.RecordingID, track.RecordingID, &aliasProof)
			if err != nil {
				return err
			}
			if !equal {
				return fmt.Errorf("provider track identity conflicts with its existing provider key")
			}
		}
	}
	for _, credit := range graph.Credits {
		if credit.ReleaseID == uuid.Nil || credit.ArtistID == uuid.Nil || credit.Position < 0 {
			return fmt.Errorf("valid ordered release credit is required")
		}
	}
	var wakes providerLibraryChanges
	for _, accepted := range acceptedCollections {
		if accepted.credits {
			result, err := tx.NewRaw(`DELETE FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?`, ticket.ProviderSourceID, accepted.releaseID).Exec(ctx)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				wakes.releaseEdges = append(wakes.releaseEdges, accepted.releaseID)
			}
		}
		if accepted.tracks {
			removed, err := writeCatalogEdges(ctx, tx, providerSourceTrackMutation, `DELETE FROM provider_source_release_track WHERE provider_source_id=? AND release_id=?`, ticket.ProviderSourceID, accepted.releaseID)
			if err != nil {
				return err
			}
			if len(removed) > 0 {
				wakes.releaseEdges = append(wakes.releaseEdges, accepted.releaseID)
			}
		}
	}
	for _, credit := range graph.Credits {
		if id, ok := releaseIDs[credit.ReleaseID]; ok {
			credit.ReleaseID = id
		}
		if id, ok := artistIDs[credit.ArtistID]; ok {
			credit.ArtistID = id
		}
		accepted, ok := acceptedCollections[credit.ReleaseID]
		if !ok || !accepted.credits {
			continue
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_source_release_artist_credit(provider_source_id, provider_id, release_id, position, artist_id, name, name_join_phrase, authority, fetch_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, ticket.ProviderSourceID, providerID, credit.ReleaseID, credit.Position, credit.ArtistID, credit.Name, credit.NameJoinPhrase, accepted.creditAuthority, ticket.FetchOrder).Exec(ctx); err != nil {
			return err
		}
		wakes.releaseEdges = append(wakes.releaseEdges, credit.ReleaseID)
	}
	for _, track := range graph.Tracks {
		if id, ok := releaseIDs[track.ReleaseID]; ok {
			track.ReleaseID = id
		}
		if id, ok := recordingIDs[track.RecordingID]; ok {
			track.RecordingID = id
		}
		accepted, ok := acceptedCollections[track.ReleaseID]
		if !ok || !accepted.tracks {
			continue
		}
		if _, err := writeCatalogEdges(ctx, tx, providerSourceTrackMutation, `INSERT INTO provider_source_release_track(provider_source_id, provider_id, track_id, release_id, recording_id, medium, position, displayed_number, authority, fetch_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, ticket.ProviderSourceID, providerID, track.ID, track.ReleaseID, track.RecordingID, track.Medium, track.Position, track.DisplayedNumber, accepted.trackAuthority, ticket.FetchOrder); err != nil {
			return err
		}
		wakes.releaseEdges = append(wakes.releaseEdges, track.ReleaseID)
	}
	if err := wakes.notify(ctx, tx, providerID); err != nil {
		return err
	}
	if err := registry.advanceChanges(ctx, tx); err != nil {
		return err
	}
	return aliasProof.advance(ctx, tx)
}
