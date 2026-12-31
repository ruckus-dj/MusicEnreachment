package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

func validMatchingDiscographySnapshot(snapshot ArtistDiscographySnapshot) bool {
	if validateDiscographyKey(snapshot.Key) != nil || snapshot.LastVerifiedAt.IsZero() ||
		snapshot.ReleaseKeys == nil || snapshot.ReleaseHints == nil || len(snapshot.ReleaseKeys) != len(snapshot.ReleaseHints) {
		return false
	}
	seen := make(map[string]bool, len(snapshot.ReleaseKeys))
	for i, key := range snapshot.ReleaseKeys {
		if !validCanonicalID(key) || seen[key] || snapshot.ReleaseHints[i].ReleaseID != key {
			return false
		}
		seen[key] = true
	}
	return true
}

// CaptureMatchingArtistDiscography freezes the completed compound catalog for
// matching owners before the provider delivery is settled.
func (repository *ProviderCacheRepository) CaptureMatchingArtistDiscography(ctx context.Context, fence ProviderDeliveryFence, snapshot ArtistDiscographySnapshot) error {
	key := "artist-discography:" + snapshot.Key.ArtistMBID
	var needed bool
	if err := repository.db.NewRaw(`SELECT EXISTS(SELECT 1 `+artistResponseScope+`
		AND dependency.request_id=? AND child.kind='provider_artist_release_browse'
		AND dependency.cache_key LIKE 'artist-discography:%')`, fence.OperationID).Scan(ctx, &needed); err != nil || !needed {
		return err
	}
	if validateDiscographyKey(snapshot.Key) != nil {
		return errors.New("matching discography snapshot is invalid")
	}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		owner := ArtistDiscographyOwner{Operation: &fence}
		if err := observeArtistDiscographyOwner(ctx, tx, owner, snapshot.Key.ProviderSourceID, snapshot.Key.ConfigurationIdentity, snapshot.Key.ArtistMBID); err != nil {
			return err
		}
		var source ProviderSource
		if err := tx.NewRaw(`SELECT source.id,source.provider_id,source.endpoint,source.configuration_identity FROM provider_source source
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=source.configuration_identity
			WHERE source.id=? AND source.configuration_identity=? FOR SHARE OF source`,
			snapshot.Key.ProviderSourceID, snapshot.Key.ConfigurationIdentity).Scan(ctx, &source); err != nil {
			return fmt.Errorf("lock matching discography source: %w", err)
		}
		// Once captured, retries keep the original immutable receipt even if the
		// shared catalog was subsequently refreshed.
		receipt, err := getMatchingArtistResponse(ctx, tx, uuid.Nil, fence.OperationID, key, &fence)
		if err != nil {
			return err
		}
		batch := artistReceiptBatch{confirm: func() error {
			return confirmArtistDiscographyOwner(ctx, tx, source.ID, source.ConfigurationIdentity, snapshot.Key.ArtistMBID, owner)
		}}
		if receipt != nil {
			var saved ArtistDiscographySnapshot
			if receipt.Kind != "provider_artist_release_browse" || json.Unmarshal(receipt.Payload, &saved) != nil ||
				saved.Key != snapshot.Key || !validMatchingDiscographySnapshot(saved) {
				return errors.New("saved matching discography receipt is invalid")
			}
			if err := batch.capture(ctx, tx, fence, source, key, receipt.Payload, receipt.Revision); err != nil {
				return err
			}
			current, err := getMatchingArtistResponse(ctx, tx, uuid.Nil, fence.OperationID, key, &fence)
			if err != nil {
				return err
			}
			if current == nil {
				return errors.New("matching discography lost its delivery")
			}
			return batch.replayStatus()
		}
		if !validMatchingDiscographySnapshot(snapshot) {
			return errors.New("matching discography snapshot is invalid")
		}
		payload, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		if err := batch.capture(ctx, tx, fence, source, key, payload, nil); err != nil {
			return err
		}
		if batch.wrote {
			// A verification can change hints without changing membership.
			// Check the returned version's complete projection before commit.
			result, err := tx.NewRaw(`UPDATE provider_artist_discography SET receipt_capture_count=receipt_capture_count+1
				WHERE provider_source_id=? AND provider_id=? AND configuration_identity=? AND artist_mbid=?
				AND content_revision=? AND last_verified_at=? AND release_count=?`,
				source.ID, source.ProviderID, source.ConfigurationIdentity, snapshot.Key.ArtistMBID,
				snapshot.ContentRevision, snapshot.LastVerifiedAt, len(snapshot.ReleaseKeys)).Exec(ctx)
			if err != nil {
				return fmt.Errorf("record matching discography capture: %w", err)
			}
			if err := requireRowsAffected(result, 1, "matching discography snapshot changed before capture"); err != nil {
				return err
			}
			current, err := readDiscographySnapshot(ctx, tx, snapshot.Key)
			if err != nil {
				return err
			}
			if current == nil || !reflect.DeepEqual(*current, snapshot) {
				return errors.New("matching discography snapshot changed before capture")
			}
		}
		receipt, err = getMatchingArtistResponse(ctx, tx, uuid.Nil, fence.OperationID, key, &fence)
		if err != nil {
			return err
		}
		if receipt == nil {
			return errors.New("matching discography lost its delivery")
		}
		return batch.replayStatus()
	})
	if errors.Is(err, errArtistReceiptAlreadyCaptured) {
		return nil
	}
	return err
}

// SelectedReleaseDependencies checks ownership before the selected layout is used.
func (projection *ProviderMatchingSnapshot) SelectedReleaseDependencies(id string) (*MatchingCanonicalDependencies, error) {
	deps := projection.CanonicalDependencies
	if projection.ReleaseProjectionVersion != 1 || deps == nil || len(deps.Entities) != 1 || len(deps.Discographies) != 0 || len(projection.ProjectionEntities) != 1 {
		return nil, errors.New("selected canonical release projection is invalid")
	}
	ref, entity := deps.Entities[0], projection.ProjectionEntities[0]
	if ref.Kind != "release" || ref.MBID != id || ref.Absent || ref.ContentRevision <= 0 ||
		entity.Kind != ref.Kind || entity.ProviderKey != id || !validCanonicalID(id) {
		return nil, errors.New("selected canonical release reference is invalid")
	}
	return deps, nil
}

func appendCanonicalArtistProjection(result *ProviderMatchingSnapshot, entities map[MatchingCanonicalKey]MatchingProjectionEntity,
	sets *[]MatchingCanonicalDependencies, receipt *MatchingArtistResponse, sourceID, providerID uuid.UUID, identity, releaseID string,
) error {
	if receipt == nil || receipt.Kind != "provider_release_lookup" || receipt.Role != "" || receipt.Projection == nil {
		return errors.New("canonical artist selected receipt is not a full release lookup")
	}
	projection := receipt.Projection
	deps, err := projection.SelectedReleaseDependencies(releaseID)
	if err != nil {
		return err
	}
	key := "release-lookup:" + releaseID
	response := projection.Responses[key]
	if receipt.CacheKey != key || projection.Source.ID != sourceID || projection.Source.ProviderID != providerID ||
		projection.Source.ConfigurationIdentity != identity ||
		deps.Scope != (MatchingCanonicalScope{ProviderSourceID: sourceID, ConfigurationIdentity: identity}) ||
		len(projection.Releases) != 1 || projection.Releases[0].ID == uuid.Nil ||
		projection.Releases[0].ProviderKey != releaseID || !projection.Releases[0].Complete ||
		response == nil || response.ProviderSourceID != sourceID || response.ProviderID != providerID ||
		response.CacheKey != key || !matchingJSONEqual(response.Payload, receipt.Payload) ||
		!equalOptionalString(response.Revision, receipt.Revision) {
		return errors.New("canonical artist selected receipt projection is invalid")
	}
	if len(result.Releases) == 0 {
		result.Source = projection.Source
	} else if result.Source.ID != projection.Source.ID || result.Source.ProviderID != projection.Source.ProviderID ||
		result.Source.Namespace != projection.Source.Namespace || result.Source.Endpoint != projection.Source.Endpoint ||
		result.Source.ConfigurationIdentity != projection.Source.ConfigurationIdentity {
		return errors.New("canonical artist selected receipt sources differ")
	}
	if !canonicalMatchingReleaseComplete(projection.Releases[0]) {
		return errors.New("canonical artist selected receipt lacks an owned release layout")
	}
	entityKey := MatchingCanonicalKey{Kind: "release", MBID: releaseID}
	if _, ok := entities[entityKey]; !ok {
		entities[entityKey] = projection.ProjectionEntities[0]
	}
	result.Releases = append(result.Releases, projection.Releases[0])
	result.Responses[key] = response
	*sets = append(*sets, *deps)
	return nil
}

func validateAcceptedMatchingArtistResponse(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, response matchingAcquisitionResponseProvenance,
) (*MatchingArtistResponse, error) {
	if response.RequestID == uuid.Nil || response.CacheKey == "" || len(response.PayloadSHA) != sha256.Size*2 {
		return nil, errors.New("artist response provenance is incomplete")
	}
	accepted, err := getMatchingArtistResponse(ctx, tx, runID, response.RequestID, response.CacheKey, nil)
	if err != nil {
		return nil, err
	}
	if accepted == nil || fmt.Sprintf("%x", sha256.Sum256(accepted.Payload)) != response.PayloadSHA {
		return nil, errors.New("accepted artist matching response does not match its provenance")
	}
	return accepted, nil
}

// MatchingArtistResponse preserves one accepted search, browse, or release
// lookup. The dependency key owns it; cache replacement cannot change it.
type MatchingArtistResponse struct {
	// SearchDelivery is only set for the mandatory initial artist search.
	SearchDelivery *matchingArtistSearchDelivery  `json:"search_delivery,omitempty"`
	Kind           string                         `json:"kind"`
	CacheKey       string                         `json:"cache_key"`
	Role           string                         `json:"role,omitempty"`
	Payload        json.RawMessage                `json:"payload,omitempty"`
	Revision       *string                        `json:"revision,omitempty"`
	Projection     *ProviderMatchingSnapshot      `json:"projection,omitempty"`
	Canonical      *MatchingCanonicalDependencies `json:"canonical,omitempty"`
}

type matchingArtistSearchDelivery struct {
	OperationID uuid.UUID `json:"operation_id"`
	Attempt     int       `json:"attempt"`
}

const artistResponseTables = `
	FROM matching_provider_dependency dependency
	JOIN matching_run run ON run.id=dependency.parent_run_id
	JOIN matching_acquisition acquisition ON acquisition.run_id=run.id`

const artistResponseRunScope = `
	` + matchingArtistIntentSQL + ` AND jsonb_typeof(acquisition.intent->'layout_target')='object'
		AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
		AND run.immutable_plan->>'mode'='automatic'
		AND EXISTS (SELECT 1 FROM matching_acquisition_phase admitted
			WHERE admitted.run_id=run.id AND admitted.revision=0 AND admitted.phase='admitted'
				AND admitted.output->>'canonical_mode'='canonical_artist_v1')`

const artistResponseOwner = `
	child.kind IN ('provider_artist_search','provider_artist_lookup','provider_artist_release_browse','provider_release_lookup')
		AND child.provider_source_id=run.provider_source_id
		AND child.provider_configuration_identity=run.provider_configuration_identity
		AND child.provider_cache_key=dependency.cache_key`

const artistResponseScope = artistResponseTables + `
	JOIN operation child ON child.id=dependency.request_id
	WHERE ` + artistResponseRunScope + ` AND ` + artistResponseOwner

func (repository *SetupManagerRepository) GetMatchingArtistResponse(ctx context.Context, runID, requestID uuid.UUID) (*MatchingArtistResponse, error) {
	return getMatchingArtistResponse(ctx, repository.db, runID, requestID, "", nil)
}

func getMatchingArtistResponse(ctx context.Context, db bun.IDB, runID, requestID uuid.UUID, cacheKey string, fence *ProviderDeliveryFence) (*MatchingArtistResponse, error) {
	query := `SELECT dependency.accepted_artist_response::text, child.kind, dependency.cache_key,
		child.provider_source_id, child.provider_configuration_identity, dependency.parent_run_id, child.mandatory_artist_search ` + artistResponseScope + `
		AND dependency.request_id=? AND dependency.accepted_artist_response IS NOT NULL`
	args := []any{requestID}
	if runID != uuid.Nil && fence == nil {
		// Only settled reads may outlive the provider operation. Capture and
		// delivery replay always require the live owner and its execution fence.
		query = `SELECT dependency.accepted_artist_response::text,
			COALESCE(child.kind, dependency.accepted_artist_response->>'kind'), dependency.cache_key,
			run.provider_source_id, run.provider_configuration_identity, dependency.parent_run_id,
            (acquisition.intent->'initial_provider_inputs'->0->>'operation_id' = dependency.request_id::text) ` + artistResponseTables + `
			LEFT JOIN operation child ON child.id=dependency.request_id
			WHERE ` + artistResponseRunScope + `
			AND dependency.request_id=? AND dependency.parent_run_id=?
			AND dependency.accepted_artist_response IS NOT NULL AND dependency.terminal_outcome='succeeded'
			AND ((child.state='succeeded' AND ` + artistResponseOwner + `)
				OR (child.id IS NULL AND run.state='succeeded'))`
		args = append(args, runID)
	}
	if fence != nil {
		query += ` AND dependency.terminal_outcome IS NULL AND NOT child.mandatory_artist_search
			AND child.state='running' AND child.attempt=? AND child.river_job_id=? AND child.provider_execution_epoch=?`
		args = append(args, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch)
	}
	if cacheKey != "" {
		query += ` AND dependency.cache_key=?`
		args = append(args, cacheKey)
	}
	var encoded, kind, savedKey string
	var sourceID uuid.UUID
	var savedRunID uuid.UUID
	var mandatorySearch bool
	var identity string
	if err := db.NewRaw(query, args...).Scan(ctx, &encoded, &kind, &savedKey, &sourceID, &identity, &savedRunID, &mandatorySearch); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read accepted artist matching response: %w", err)
	}
	var receipt MatchingArtistResponse
	if err := json.Unmarshal([]byte(encoded), &receipt); err != nil {
		return nil, fmt.Errorf("decode accepted artist matching response: %w", err)
	}
	if mandatorySearch && (kind != "provider_artist_search" || receipt.SearchDelivery == nil ||
		receipt.SearchDelivery.OperationID != requestID || receipt.SearchDelivery.Attempt < 1) {
		return nil, errors.New("accepted artist search delivery differs from dependency")
	}
	if receipt.Kind != kind || receipt.CacheKey != savedKey {
		return nil, errors.New("accepted artist matching response identity differs from dependency")
	}
	if kind == "provider_artist_search" {
		if err := validateSavedArtistPage(savedKey, receipt.Payload); err != nil {
			return nil, err
		}
	}
	if kind == "provider_artist_release_browse" && strings.HasPrefix(savedKey, "artist-discography:") {
		var snapshot ArtistDiscographySnapshot
		if json.Unmarshal(receipt.Payload, &snapshot) != nil || !validMatchingDiscographySnapshot(snapshot) ||
			savedKey != "artist-discography:"+snapshot.Key.ArtistMBID {
			return nil, errors.New("invalid saved artist discography")
		}
	}
	if receipt.Role != "" {
		role, err := canonicalArtistLookupRole(ctx, db, savedRunID, requestID, savedKey, true)
		if err != nil {
			return nil, err
		}
		if receipt.Role != "canonical_header" || role != receipt.Role ||
			!validCanonicalHeaderReceipt(receipt, sourceID, identity) {
			return nil, errors.New("accepted canonical header receipt is invalid")
		}
	}
	if kind == "provider_artist_lookup" && (receipt.Canonical == nil ||
		receipt.Canonical.Scope.ProviderSourceID != sourceID ||
		receipt.Canonical.Scope.ConfigurationIdentity != identity) {
		return nil, errors.New("accepted artist card scope differs from dependency")
	}
	return &receipt, nil
}

func validateSavedArtistPage(key string, payload json.RawMessage) error {
	// The provider key pins the requested window even after operation cleanup.
	parts := strings.SplitN(key, ":", 4)
	if len(parts) != 4 || parts[0] != "artist-search" || parts[1] != "0" {
		return musicbrainz.ErrInvalidResponse
	}
	limit, err := strconv.Atoi(parts[2])
	if err != nil {
		return musicbrainz.ErrInvalidResponse
	}
	return musicbrainz.ValidateArtistSearchPayload(payload, 0, limit)
}

func (repository *ProviderCacheRepository) ReplayMatchingArtistResponse(ctx context.Context, fence ProviderDeliveryFence) (bool, error) {
	receipt, err := getMatchingArtistResponse(ctx, repository.db, uuid.Nil, fence.OperationID, "", &fence)
	if receipt != nil && receipt.Kind == "provider_release_lookup" && receipt.Role != "canonical_header" {
		if !validReleaseLookupReuse(receipt.CacheKey, receipt.Payload) {
			return false, errors.New("accepted artist matching lookup receipt payload is invalid")
		}
	}
	if receipt != nil && receipt.Kind == "provider_artist_lookup" {
		id := strings.TrimPrefix(receipt.CacheKey, "artist-lookup:")
		if receipt.CacheKey != "artist-lookup:"+id || musicbrainz.ValidateLookupPayload("artist", id, receipt.Payload) != nil ||
			receipt.Canonical == nil || len(receipt.Canonical.Entities) != 1 ||
			receipt.Canonical.Entities[0].Kind != "artist" || receipt.Canonical.Entities[0].MBID != id ||
			receipt.Canonical.Entities[0].ContentRevision <= 0 {
			return false, errors.New("accepted artist card receipt is invalid")
		}
	}
	return receipt != nil, err
}

// SettleAcceptedMandatoryArtistSearch replays a receipt from this application
// attempt without a network request or another budget charge.
func (repository *ProviderCacheRepository) SettleAcceptedMandatoryArtistSearch(ctx context.Context, fence ProviderDeliveryFence, client RiverInserter, stage string) (bool, error) {
	var settled bool
	err := runLiveMandatoryArtistSearchTx(ctx, repository.db, func(ctx context.Context, tx bun.Tx, retry *mandatoryArtistSearchRetry) error {
		settled = false
		scope, err := retry.observe(ctx, tx, fence.OperationID)
		if err != nil {
			return err
		}
		if scope == nil {
			return ErrMandatoryArtistSearchStale
		}
		if err := scope.validateDelivery(fence); err != nil {
			return err
		}
		settled, err = settleAcceptedMandatoryArtistSearch(ctx, tx, scope, client, stage)
		return err
	})
	return settled && err == nil, err
}

func acceptedMandatoryArtistSearch(scope *mandatoryArtistSearchScope) (*MatchingArtistResponse, error) {
	if !scope.Receipt.Valid {
		return nil, nil
	}
	var receipt MatchingArtistResponse
	if err := json.Unmarshal([]byte(scope.Receipt.String), &receipt); err != nil {
		return nil, fmt.Errorf("decode mandatory artist search receipt: %w", err)
	}
	child := scope.Operation
	if receipt.SearchDelivery == nil || receipt.SearchDelivery.OperationID != child.ID || receipt.SearchDelivery.Attempt != child.Attempt {
		return nil, nil
	}
	if child.MandatoryArtistSearchAttempts < 1 || receipt.Kind != child.Kind || receipt.CacheKey != *child.ProviderCacheKey || receipt.Role != "" ||
		receipt.Projection != nil || receipt.Canonical != nil || validateSavedArtistPage(receipt.CacheKey, receipt.Payload) != nil {
		return nil, errors.New("mandatory artist search receipt does not match the saved request")
	}
	return &receipt, nil
}

func captureMandatoryArtistSearch(ctx context.Context, tx bun.Tx, scope *mandatoryArtistSearchScope, payload []byte, revision *string) error {
	if err := validateSavedArtistPage(*scope.Operation.ProviderCacheKey, payload); err != nil {
		return fmt.Errorf("validate mandatory artist search page: %w", err)
	}
	child := scope.Operation
	saved, err := acceptedMandatoryArtistSearch(scope)
	if err != nil {
		return err
	}
	const activeEdge = ` WHERE parent_run_id=? AND request_id=? AND cache_key=? AND terminal_outcome IS NULL`
	if saved != nil {
		if !matchingJSONEqual(saved.Payload, payload) || !equalOptionalString(saved.Revision, revision) {
			return errors.New("mandatory artist search response conflicts with saved receipt")
		}
	} else {
		raw, err := json.Marshal(MatchingArtistResponse{
			SearchDelivery: &matchingArtistSearchDelivery{OperationID: child.ID, Attempt: child.Attempt},
			Kind:           child.Kind, CacheKey: *child.ProviderCacheKey,
			Payload: payload, Revision: revision,
		})
		if err != nil {
			return err
		}
		// Only the running mandatory search registered in the frozen intent may
		// replace a receipt, and only if the observed receipt is not its own.
		result, err := artistSearchWrite(tx, artistSearchDependencyMutation, `UPDATE matching_provider_dependency SET accepted_artist_response=?::jsonb`+activeEdge+`
			AND accepted_artist_response IS NOT DISTINCT FROM ?::jsonb
			AND (accepted_artist_response IS NULL OR EXISTS (
				SELECT 1 FROM operation child
				JOIN matching_acquisition acquisition ON acquisition.run_id=matching_provider_dependency.parent_run_id
				WHERE child.id=matching_provider_dependency.request_id
					AND child.mandatory_artist_search AND child.state='running' AND child.attempt=?
					AND acquisition.intent->'initial_provider_inputs'->0->>'operation_id'=child.id::text
					AND accepted_artist_response->'search_delivery' IS DISTINCT FROM
						jsonb_build_object('operation_id',child.id,'attempt',child.attempt)
			))`,
			string(raw), scope.RunID, child.ID, *child.ProviderCacheKey, scope.Receipt, child.Attempt).Exec(ctx)
		if err != nil {
			return fmt.Errorf("capture mandatory artist search receipt: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count captured mandatory artist search receipts: %w", err)
		}
		if count == 1 {
			return nil
		}
		if count != 0 {
			return fmt.Errorf("captured %d mandatory artist search receipts for one dependency", count)
		}
	}

	// A compatible winner already committed the response. No write from
	// this attempt may survive, including the provisional graph and result.
	current := *scope
	err = tx.NewRaw(`SELECT accepted_artist_response::text FROM matching_provider_dependency`+activeEdge,
		scope.RunID, child.ID, *child.ProviderCacheKey).Scan(ctx, &current.Receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMandatoryArtistSearchStale
	}
	if err != nil {
		return fmt.Errorf("read winning mandatory artist search receipt: %w", err)
	}
	winner, err := acceptedMandatoryArtistSearch(&current)
	if err != nil {
		return err
	}
	if winner == nil || !matchingJSONEqual(winner.Payload, payload) || !equalOptionalString(winner.Revision, revision) {
		return errors.New("mandatory artist search response conflicts with saved receipt")
	}
	return errArtistReceiptAlreadyCaptured
}

// settleAcceptedMandatoryArtistSearch requires an observed current scope. The
// caller establishes worker or terminal River authority in the same tx.
func settleAcceptedMandatoryArtistSearch(ctx context.Context, tx bun.Tx, scope *mandatoryArtistSearchScope, client RiverInserter, stage string) (bool, error) {
	child := scope.Operation
	if scope.Outcome.Valid || !scope.parentActive() || (child.State != "queued" && child.State != "running") {
		return false, ErrMandatoryArtistSearchStale
	}
	receipt, err := acceptedMandatoryArtistSearch(scope)
	if err != nil || receipt == nil {
		return false, err
	}
	if client == nil {
		return false, errors.New("mandatory artist search settlement requires a River client")
	}
	args := append([]any{stage}, mandatoryArtistSearchCASArgs(child)...)
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='succeeded', stage=?, safe_error=NULL,
		finished_at=now(), updated_at=now(), provider_delivery_claimed_at=NULL`+mandatoryArtistSearchCASWhere), args...).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("settle mandatory artist search operation: %w", err)
	}
	if err := requireRowsAffected(result, 1, "settle mandatory artist search operation"); err != nil {
		return false, err
	}
	completed := *child
	completed.State = "succeeded"
	if err := settleMandatoryArtistSearchDependency(ctx, tx, client, &completed, scope); err != nil {
		return false, err
	}
	return true, nil
}

// canonicalArtistLookupRole derives authority from committed phase manifests,
// never from a provider job's arguments or the run's current phase.
func canonicalArtistLookupRole(ctx context.Context, db bun.IDB, runID, requestID uuid.UUID, key string, headerOnly bool) (string, error) {
	var phases []struct {
		Phase  string `bun:"phase"`
		Input  []byte `bun:"input"`
		Output []byte `bun:"output"`
	}
	if err := db.NewRaw(`SELECT phase, input, output FROM matching_acquisition_phase
		WHERE run_id=? AND phase IN ('artist_release_headers', ?) ORDER BY revision`,
		runID, MatchingAcquisitionReleaseHydration).Scan(ctx, &phases); err != nil {
		return "", fmt.Errorf("read canonical artist lookup registration: %w", err)
	}
	role := ""
	for _, phase := range phases {
		var output struct {
			CanonicalMode string `json:"canonical_mode"`
			Lookups       []struct {
				ReleaseID string    `json:"release_id"`
				RequestID uuid.UUID `json:"request_id"`
				CacheKey  string    `json:"cache_key"`
			} `json:"lookups"`
		}
		if json.Unmarshal(phase.Output, &output) != nil {
			continue
		}
		for _, lookup := range output.Lookups {
			if lookup.RequestID != requestID || lookup.CacheKey != key ||
				!validCanonicalID(lookup.ReleaseID) || key != "release-lookup:"+lookup.ReleaseID {
				continue
			}
			if phase.Phase == MatchingAcquisitionReleaseHydration {
				if !headerOnly {
					var input struct {
						CanonicalMode string `json:"canonical_mode"`
					}
					if json.Unmarshal(phase.Input, &input) == nil && input.CanonicalMode == "canonical_artist_v1" {
						return "canonical_selected", nil
					}
					return "", fmt.Errorf("unsupported noncanonical artist release hydration")
				}
				continue
			}
			if output.CanonicalMode == "canonical_artist_v1" {
				role = "canonical_header"
			}
		}
	}
	return role, nil
}

func validCanonicalHeaderReceipt(receipt MatchingArtistResponse, sourceID uuid.UUID, identity string) bool {
	id := strings.TrimPrefix(receipt.CacheKey, "release-lookup:")
	deps := receipt.Canonical
	return receipt.Kind == "provider_release_lookup" && receipt.CacheKey == "release-lookup:"+id &&
		validCanonicalID(id) && len(receipt.Payload) == 0 && receipt.Revision == nil && receipt.Projection == nil &&
		deps != nil && deps.SchemaVersion == MatchingCanonicalDependenciesSchemaVersion &&
		validCanonicalScope(deps.Scope) &&
		deps.Scope.ProviderSourceID == sourceID && deps.Scope.ConfigurationIdentity == identity &&
		len(deps.Entities) == 1 && len(deps.Discographies) == 0 &&
		deps.Entities[0].Kind == "release" && deps.Entities[0].MBID == id &&
		!deps.Entities[0].Absent && deps.Entities[0].ContentRevision > 0
}

func captureMatchingArtistResponse(ctx context.Context, tx bun.Tx, fence ProviderDeliveryFence, source ProviderSource, key string, payload []byte, revision *string) error {
	// Provider response writers have already confirmed the operation.
	var batch artistReceiptBatch
	return batch.capture(ctx, tx, fence, source, key, payload, revision)
}

type artistReceiptBatch struct {
	confirm func() error
	wrote   bool
}

var errArtistReceiptAlreadyCaptured = errors.New("matching artist receipt won by concurrent delivery")

// If confirmation wrote operation progress but every receipt was already
// supplied by a compatible winner, roll back the provisional progress too.
func (batch *artistReceiptBatch) replayStatus() error {
	if batch.confirm == nil && !batch.wrote {
		return errArtistReceiptAlreadyCaptured
	}
	return nil
}

func (batch *artistReceiptBatch) capture(ctx context.Context, tx bun.Tx, fence ProviderDeliveryFence, source ProviderSource, key string, payload []byte, revision *string) error {
	type dependency struct {
		RunID    uuid.UUID      `bun:"parent_run_id"`
		Kind     string         `bun:"kind"`
		Existing sql.NullString `bun:"accepted_artist_response"`
	}
	const readDependencies = `SELECT dependency.parent_run_id,child.kind,dependency.accepted_artist_response::text AS accepted_artist_response ` + artistResponseScope + `
		AND dependency.request_id=? AND dependency.cache_key=? AND dependency.terminal_outcome IS NULL
		AND NOT child.mandatory_artist_search
		AND child.state='running' AND child.attempt=? AND child.river_job_id=? AND child.provider_execution_epoch=?
		AND run.provider_source_id=? AND run.provider_configuration_identity=?`
	args := []any{fence.OperationID, key, fence.Attempt, fence.RiverJobID,
		fence.ExecutionEpoch, source.ID, source.ConfigurationIdentity}
	var rows []dependency
	if err := tx.NewRaw(readDependencies+` ORDER BY dependency.parent_run_id`, args...).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("read accepted artist matching dependencies: %w", err)
	}
	for _, row := range rows {
		role := ""
		if row.Kind == "provider_release_lookup" {
			var err error
			role, err = canonicalArtistLookupRole(ctx, tx, row.RunID, fence.OperationID, key, false)
			if err != nil {
				return err
			}
			if role != "canonical_header" && role != "canonical_selected" {
				return errors.New("accepted artist lookup has no canonical role")
			}
		}
		expected := MatchingArtistResponse{Kind: row.Kind, CacheKey: key, Payload: payload, Revision: revision}
		if row.Existing.Valid {
			if err := validateCapturedMatchingArtistResponse(
				ctx, tx, row.RunID, fence.OperationID, source, row.Existing.String, expected,
			); err != nil {
				return err
			}
			continue
		}
		// Different runs can register the same operation for different roles.
		receipt := expected
		if receipt.Kind == "provider_artist_lookup" {
			id := strings.TrimPrefix(key, "artist-lookup:")
			parsed, err := uuid.Parse(id)
			if err != nil || parsed == uuid.Nil || key != "artist-lookup:"+parsed.String() ||
				musicbrainz.ValidateLookupPayload("artist", id, payload) != nil {
				return errors.New("accepted artist card has invalid identity")
			}
			revision, err := acceptedArtistCardRevision(ctx, tx, source.ID, source.ConfigurationIdentity, id, payload)
			if err != nil {
				return err
			}
			if revision == 0 {
				return errors.New("accepted artist card has no canonical version")
			}
			receipt.Canonical = &MatchingCanonicalDependencies{
				SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
				Scope:         MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity},
				Entities:      []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id, ContentRevision: revision}},
				Discographies: []MatchingCanonicalDiscographyRef{},
			}
		}
		if receipt.Kind == "provider_release_lookup" {
			releaseKey := strings.TrimPrefix(key, "release-lookup:")
			if !validCanonicalID(releaseKey) || key != "release-lookup:"+releaseKey {
				return errors.New("accepted artist lookup has an invalid release key")
			}
			if err := musicbrainz.ValidateLookupPayload("release", releaseKey, payload); err != nil {
				return fmt.Errorf("accepted artist lookup payload is invalid: %w", err)
			}
			if role == "canonical_header" {
				var contentRevision int64
				err := tx.NewRaw(`SELECT entity.content_revision FROM provider_source_entity entity
				JOIN provider_source source ON source.id=entity.provider_source_id
				JOIN provider_response_cache cache ON cache.provider_source_id=entity.provider_source_id
					AND cache.cache_key=('release-lookup:' || entity.provider_key)
				WHERE source.id=? AND source.configuration_identity=? AND entity.provider_id=source.provider_id
					AND entity.entity_kind='release' AND entity.provider_key=? AND entity.content_revision>0
					AND cache.accepted_generation IS NOT NULL AND cache.payload=?::jsonb`,
					source.ID, source.ConfigurationIdentity, releaseKey, string(payload)).Scan(ctx, &contentRevision)
				if err != nil {
					return fmt.Errorf("read accepted canonical header revision: %w", err)
				}
				receipt.Role, receipt.Payload, receipt.Revision = "canonical_header", nil, nil
				receipt.Canonical = &MatchingCanonicalDependencies{
					SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
					Scope:         MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity},
					Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: releaseKey, ContentRevision: contentRevision}},
					Discographies: []MatchingCanonicalDiscographyRef{},
				}
			} else {
				projection, err := readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity,
					[]string{releaseKey}, []string{key}, false, true)
				if err != nil {
					return err
				}
				accepted := projection.Responses[key]
				if len(projection.Releases) != 1 || projection.Releases[0].ProviderKey != releaseKey ||
					!projection.Releases[0].Complete || accepted == nil ||
					!matchingJSONEqual(accepted.Payload, payload) || !equalOptionalString(accepted.Revision, revision) {
					return errors.New("accepted artist lookup projection is incomplete or differs from its response")
				}
				receipt.Projection = &projection
			}
		}
		raw, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if batch.confirm != nil {
			if err := batch.confirm(); err != nil {
				return err
			}
			batch.confirm = nil
		}
		// This receipt belongs to a nonmandatory child and cannot change the
		// frozen initial search's authority. Compare-and-set only this edge.
		result, err := tx.NewRaw(`UPDATE matching_provider_dependency SET accepted_artist_response=?::jsonb
			WHERE parent_run_id=? AND request_id=? AND cache_key=?
				AND terminal_outcome IS NULL AND accepted_artist_response IS NULL`,
			string(raw), row.RunID, fence.OperationID, key).Exec(ctx)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count captured artist matching dependencies: %w", err)
		}
		if count == 1 {
			batch.wrote = true
			continue
		}
		if count != 0 {
			return fmt.Errorf("captured %d artist matching dependencies for one binding", count)
		}
		// The guarded write may have waited for a concurrent receipt. Check
		// the same live binding with a fresh read, without rewriting the winner.
		var winner dependency
		err = tx.NewRaw(readDependencies+` AND dependency.parent_run_id=?`,
			append(args, row.RunID)...).Scan(ctx, &winner)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("accepted artist matching response lost its dependency")
		}
		if err != nil {
			return fmt.Errorf("read winning artist matching dependency: %w", err)
		}
		if winner.Kind != row.Kind || !winner.Existing.Valid {
			return errors.New("accepted artist matching response conflicts with saved response")
		}
		// Compare against the delivered response, not the derived receipt:
		// header receipts omit payload and revision and retain their own version.
		if err := validateCapturedMatchingArtistResponse(
			ctx, tx, row.RunID, fence.OperationID, source, winner.Existing.String, expected,
		); err != nil {
			return err
		}
	}
	return nil
}

func validateCapturedMatchingArtistResponse(
	ctx context.Context, tx bun.Tx, runID, requestID uuid.UUID, source ProviderSource,
	encoded string, expected MatchingArtistResponse,
) error {
	var saved MatchingArtistResponse
	key := expected.CacheKey
	if json.Unmarshal([]byte(encoded), &saved) != nil || saved.Kind != expected.Kind || saved.CacheKey != key {
		return errors.New("accepted artist matching response conflicts with saved response")
	}
	if saved.Role == "canonical_header" {
		headerRole, err := canonicalArtistLookupRole(ctx, tx, runID, requestID, key, true)
		if err != nil {
			return err
		}
		if headerRole != saved.Role || !validCanonicalHeaderReceipt(saved, source.ID, source.ConfigurationIdentity) {
			return errors.New("accepted canonical header receipt is invalid")
		}
		return nil
	}
	if saved.Role != "" || !matchingJSONEqual(saved.Payload, expected.Payload) || !equalOptionalString(saved.Revision, expected.Revision) {
		return errors.New("accepted artist matching response conflicts with saved response")
	}
	if saved.Kind == "provider_release_lookup" {
		projection := saved.Projection
		releaseKey := strings.TrimPrefix(key, "release-lookup:")
		if !validReleaseLookupReuse(key, saved.Payload) || projection == nil ||
			projection.Source.ID != source.ID || projection.Source.ConfigurationIdentity != source.ConfigurationIdentity ||
			len(projection.Releases) != 1 || projection.Releases[0].ProviderKey != releaseKey || !projection.Releases[0].Complete ||
			projection.Responses[key] == nil || !matchingJSONEqual(projection.Responses[key].Payload, saved.Payload) ||
			!equalOptionalString(projection.Responses[key].Revision, saved.Revision) {
			return errors.New("accepted artist matching lookup receipt is invalid")
		}
	}
	if saved.Kind == "provider_artist_lookup" {
		id := strings.TrimPrefix(key, "artist-lookup:")
		if saved.Canonical == nil || saved.Canonical.SchemaVersion != MatchingCanonicalDependenciesSchemaVersion ||
			saved.Canonical.Scope.ProviderSourceID != source.ID ||
			saved.Canonical.Scope.ConfigurationIdentity != source.ConfigurationIdentity ||
			len(saved.Canonical.Entities) != 1 || saved.Canonical.Entities[0].Kind != "artist" ||
			saved.Canonical.Entities[0].MBID != id || saved.Canonical.Entities[0].ContentRevision <= 0 ||
			musicbrainz.ValidateLookupPayload("artist", id, saved.Payload) != nil {
			return errors.New("accepted artist card receipt is invalid")
		}
	}
	return nil
}

// CaptureMatchingArtistResponseReuse confirms delivery only when a dependency
// needs a new receipt. Source and cache authority remain separate from it.
func (repository *ProviderCacheRepository) CaptureMatchingArtistResponseReuse(ctx context.Context, fence ProviderDeliveryFence, expected *ProviderCachedResponse) (bool, error) {
	var captured, attempted bool
	err := retryProviderDBRollback(ctx, func() error {
		var err error
		captured, err = repository.captureMatchingArtistResponseReuseOnce(ctx, fence, expected)
		if attempted && err == nil && !captured {
			// A conflict in cache-only capture must not turn into a cache miss
			// when the next transaction finds different eligibility.
			return errors.New("artist matching response lost eligibility after a cache reuse conflict")
		}
		attempted = true
		return err
	})
	return captured && err == nil, err
}

func (repository *ProviderCacheRepository) captureMatchingArtistResponseReuseOnce(ctx context.Context, fence ProviderDeliveryFence, expected *ProviderCachedResponse) (bool, error) {
	var needed bool
	if err := repository.db.NewRaw(`SELECT EXISTS(SELECT 1 `+artistResponseScope+`
		AND dependency.request_id=? AND NOT child.mandatory_artist_search)`, fence.OperationID).Scan(ctx, &needed); err != nil || !needed {
		return false, err
	}
	var captured bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		if expected == nil {
			return errors.New("artist matching response is missing")
		}
		const owner = `id=? AND state='running' AND NOT mandatory_artist_search
			AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
			AND provider_source_id=? AND provider_cache_key=?`
		args := []any{fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch,
			expected.ProviderSourceID, expected.CacheKey}
		var kind, identity, input string
		if err := tx.NewRaw(`SELECT kind,provider_configuration_identity,input_snapshot::text FROM operation WHERE `+owner,
			args...).Scan(ctx, &kind, &identity, &input); err != nil {
			return fmt.Errorf("observe artist matching response delivery: %w", err)
		}
		var source ProviderSource
		if err := tx.NewRaw(`SELECT source.id,source.provider_id,source.endpoint,source.configuration_identity FROM provider_source source
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=source.configuration_identity
			WHERE source.id=? AND source.configuration_identity=? FOR SHARE OF source`, expected.ProviderSourceID, identity).Scan(ctx, &source); err != nil {
			return fmt.Errorf("lock artist matching response source: %w", err)
		}
		evidence := musicBrainzGraphCapture{sourceID: source.ID}
		if entity, key, ok := musicBrainzDirectLookupKey(expected.CacheKey); ok {
			if err := evidence.observe(ctx, tx, entity, key); err != nil {
				return err
			}
		}
		var cached ProviderCachedResponse
		if err := tx.NewRaw(`SELECT payload,revision FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? AND accepted_generation IS NOT NULL`,
			source.ID, expected.CacheKey).Scan(ctx, &cached); err != nil {
			return err
		}
		if !matchingJSONEqual(expected.Payload, cached.Payload) || !equalOptionalString(expected.Revision, cached.Revision) {
			return errors.New("artist matching response changed before cache reuse")
		}
		if strings.HasPrefix(expected.CacheKey, "release-lookup:") && !validReleaseLookupReuse(expected.CacheKey, cached.Payload) {
			return nil
		}
		if strings.HasPrefix(expected.CacheKey, "release-lookup:") {
			if err := validatePregapReuseProjection(ctx, tx, source, expected.CacheKey, cached.Payload); err != nil {
				return err
			}
		}
		if strings.HasPrefix(expected.CacheKey, "artist-lookup:") {
			id := strings.TrimPrefix(expected.CacheKey, "artist-lookup:")
			revision, err := acceptedArtistCardRevision(ctx, tx, source.ID, source.ConfigurationIdentity, id, cached.Payload)
			if err != nil {
				return err
			}
			if revision == 0 {
				return errors.New("artist matching response accepted projection is missing")
			}
		}
		batch := artistReceiptBatch{confirm: func() error {
			result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET updated_at=clock_timestamp() WHERE `+owner+`
				AND kind=? AND provider_configuration_identity=? AND input_snapshot=?::jsonb`),
				append(args, kind, identity, input)...).Exec(ctx)
			if err != nil {
				return fmt.Errorf("confirm artist matching response delivery: %w", err)
			}
			if err := requireRowsAffected(result, 1, "artist matching response lost its delivery"); err != nil {
				return err
			}
			return evidence.advance(ctx, tx)
		}}
		if err := batch.capture(ctx, tx, fence, source, expected.CacheKey, cached.Payload, cached.Revision); err != nil {
			return err
		}
		receipt, err := getMatchingArtistResponse(ctx, tx, uuid.Nil, fence.OperationID, expected.CacheKey, &fence)
		if err != nil {
			return err
		}
		if receipt == nil {
			return errors.New("artist matching response lost its delivery")
		}
		captured = true
		return batch.replayStatus()
	})
	if errors.Is(err, errArtistReceiptAlreadyCaptured) {
		return true, nil
	}
	return captured && err == nil, err
}

// acceptedArtistCardRevision requires both an accepted direct response and its
// versioned source entity; search results and legacy cache rows are not cards.
func acceptedArtistCardRevision(ctx context.Context, db bun.IDB, sourceID uuid.UUID, identity, id string, payload []byte) (int64, error) {
	var revision int64
	err := db.NewRaw(`SELECT entity.content_revision
		FROM provider_source_entity entity
		JOIN provider_source source ON source.id=entity.provider_source_id
		JOIN provider_response_cache cache ON cache.provider_source_id=entity.provider_source_id
			AND cache.cache_key=('artist-lookup:' || entity.provider_key)
		WHERE source.id=? AND source.configuration_identity=?
			AND entity.entity_kind='artist' AND entity.provider_key=? AND entity.content_revision>0
			AND cache.accepted_generation IS NOT NULL AND cache.payload=?::jsonb`,
		sourceID, identity, id, string(payload)).Scan(ctx, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return revision, err
}

func (repository *ProviderCacheRepository) HasAcceptedArtistCard(ctx context.Context, sourceID uuid.UUID, identity, id string, payload []byte) (bool, error) {
	revision, err := acceptedArtistCardRevision(ctx, repository.db, sourceID, identity, id, payload)
	return revision > 0, err
}
