package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

func equalSortedStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	l := append([]string(nil), left...)
	r := append([]string(nil), right...)
	sort.Strings(l)
	sort.Strings(r)
	for index := range l {
		if l[index] != r[index] {
			return false
		}
	}
	return true
}

func hasAcceptedArtistResponses(ctx context.Context, tx bun.Tx, runID uuid.UUID) (bool, error) {
	var frozen bool
	err := tx.NewRaw(`SELECT EXISTS(
		SELECT 1 FROM matching_acquisition acquisition JOIN matching_run run ON run.id=acquisition.run_id
		WHERE run.id=? AND acquisition.intent_version=2
			AND jsonb_typeof(acquisition.intent->'layout_target')='object'
			AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
	)`, runID).Scan(ctx, &frozen)
	return frozen, err
}

func validMatchingDiscographySnapshot(snapshot ArtistDiscographySnapshot) bool {
	if validateDiscographyKey(snapshot.Key) != nil || snapshot.LastVerifiedAt.IsZero() ||
		snapshot.ReleaseKeys == nil || snapshot.ReleaseHints == nil || len(snapshot.ReleaseKeys) != len(snapshot.ReleaseHints) {
		return false
	}
	seen := make(map[string]bool, len(snapshot.ReleaseKeys))
	for i, key := range snapshot.ReleaseKeys {
		id, err := uuid.Parse(key)
		if err != nil || id.String() != key || seen[key] || snapshot.ReleaseHints[i].ReleaseID != key {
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
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		var operationID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM operation WHERE id=? AND kind='provider_artist_release_browse'
			AND provider_cache_key=? AND provider_source_id=? AND provider_configuration_identity=?
			AND state='running' AND attempt=? AND river_job_id=? AND provider_execution_epoch=? FOR UPDATE`,
			fence.OperationID, key, snapshot.Key.ProviderSourceID, snapshot.Key.ConfigurationIdentity,
			fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch).Scan(ctx, &operationID); err != nil {
			return fmt.Errorf("lock matching discography delivery: %w", err)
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
		if receipt != nil {
			var saved ArtistDiscographySnapshot
			if receipt.Kind != "provider_artist_release_browse" || json.Unmarshal(receipt.Payload, &saved) != nil ||
				saved.Key != snapshot.Key || !validMatchingDiscographySnapshot(saved) {
				return errors.New("saved matching discography receipt is invalid")
			}
			return captureMatchingArtistResponse(ctx, tx, fence, source, key, receipt.Payload, receipt.Revision)
		}
		if !validMatchingDiscographySnapshot(snapshot) {
			return errors.New("matching discography snapshot is invalid")
		}
		var locked uuid.UUID
		if err := tx.NewRaw(`SELECT provider_source_id FROM provider_artist_discography
			WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? FOR SHARE`,
			snapshot.Key.ProviderSourceID, snapshot.Key.ConfigurationIdentity, snapshot.Key.ArtistMBID).Scan(ctx, &locked); err != nil {
			return fmt.Errorf("lock matching discography snapshot: %w", err)
		}
		current, err := readDiscographySnapshot(ctx, tx, snapshot.Key)
		if err != nil {
			return err
		}
		if current == nil || !reflect.DeepEqual(*current, snapshot) {
			return errors.New("matching discography snapshot changed before capture")
		}
		payload, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if err := captureMatchingArtistResponse(ctx, tx, fence, source, key, payload, nil); err != nil {
			return err
		}
		receipt, err = getMatchingArtistResponse(ctx, tx, uuid.Nil, fence.OperationID, key, &fence)
		if err != nil {
			return err
		}
		if receipt == nil {
			return errors.New("matching discography lost its delivery")
		}
		return nil
	})
}

// GetAcceptedArtistMatchingSnapshot uses the exact release lookups accepted by
// the run. Only after proving their current semantic equivalence does it issue
// the live provider fence used by review and materialization.
func (repository *SetupManagerRepository) GetAcceptedArtistMatchingSnapshot(
	ctx context.Context, runID uuid.UUID, releaseKeys, responseKeys []string,
) (ProviderMatchingSnapshot, error) {
	var result ProviderMatchingSnapshot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var source ProviderSource
		if err := tx.NewRaw(`SELECT source.id,source.provider_id,source.namespace,source.endpoint,source.configuration_identity
			FROM matching_run run JOIN provider_source source ON source.id=run.provider_source_id
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
				AND config.setting_value=run.provider_configuration_identity
			WHERE run.id=? AND source.configuration_identity=run.provider_configuration_identity`, runID).Scan(ctx, &source); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			return fmt.Errorf("read accepted artist matching source: %w", err)
		}
		lookupKeys := make([]string, 0, len(responseKeys))
		for _, key := range responseKeys {
			if strings.HasPrefix(key, "release-lookup:") {
				lookupKeys = append(lookupKeys, key)
			}
		}
		current, err := readMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, source.ConfigurationIdentity, releaseKeys, lookupKeys, false)
		if err != nil {
			return err
		}
		frozenReleases, err := validateAcceptedMatchingArtistResponsesTx(ctx, tx, runID, source, current, responseKeys)
		if err != nil {
			return err
		}
		result = current
		result.ObservedProjection = &current
		result.Releases = make([]MatchingRelease, 0, len(releaseKeys))
		for _, key := range releaseKeys {
			release := frozenReleases[key]
			if release.ID == uuid.Nil {
				return fmt.Errorf("accepted artist matching release %q is missing", key)
			}
			result.Releases = append(result.Releases, release)
		}
		return nil
	})
	return result, err
}

// GetCanonicalAcceptedArtistMatchingSnapshot reconstructs the sealed shortlist
// from run-owned receipts, without consulting the mutable provider cache.
func (repository *SetupManagerRepository) GetCanonicalAcceptedArtistMatchingSnapshot(
	ctx context.Context, runID uuid.UUID, releaseKeys, responseKeys []string,
) (ProviderMatchingSnapshot, error) {
	var result ProviderMatchingSnapshot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		result, err = readCanonicalAcceptedArtistMatchingSnapshot(ctx, tx, runID, releaseKeys, responseKeys)
		return err
	})
	return result, err
}

func readCanonicalAcceptedArtistMatchingSnapshot(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, releaseKeys, responseKeys []string,
) (ProviderMatchingSnapshot, error) {
	var result ProviderMatchingSnapshot
	err := func() error {
		var row struct {
			Input         []byte    `bun:"input"`
			InputDigest   []byte    `bun:"input_digest"`
			CatalogDigest []byte    `bun:"catalog_digest"`
			Revision      int64     `bun:"acquisition_revision"`
			SourceID      uuid.UUID `bun:"provider_source_id"`
			ProviderID    uuid.UUID `bun:"provider_id"`
			Identity      string    `bun:"provider_configuration_identity"`
			Phase         string    `bun:"phase"`
		}
		if err := tx.NewRaw(`SELECT seal.input,seal.input_digest,seal.catalog_digest,seal.acquisition_revision,
			run.provider_source_id,source.provider_id,run.provider_configuration_identity,phase.phase
			FROM matching_acquisition_seal seal
			JOIN matching_run run ON run.id=seal.run_id
			JOIN provider_source source ON source.id=run.provider_source_id
			JOIN matching_acquisition_phase phase ON phase.run_id=seal.run_id AND phase.revision=seal.acquisition_revision
			WHERE seal.run_id=?`, runID).Scan(ctx, &row); err != nil {
			return fmt.Errorf("read canonical artist seal: %w", err)
		}
		var input MatchingAcquisitionEvaluationInput
		if json.Unmarshal(row.Input, &input) != nil || row.Phase != "evaluation_sealed" || row.Revision < 2 {
			return errors.New("canonical artist seal is invalid")
		}
		input, _, digest, err := canonicalMatchingAcquisitionInput(input)
		if err != nil || !equalDigest(row.InputDigest, digest[:]) || input.CanonicalDependencies == nil ||
			input.CanonicalDependencies.Scope != (MatchingCanonicalScope{ProviderSourceID: row.SourceID, ConfigurationIdentity: row.Identity}) {
			return errors.New("canonical artist seal identity is invalid")
		}
		expectedKeys := append(append([]string(nil), input.CatalogCacheKeys...), input.ReleaseLookupCacheKeys...)
		if !equalSortedStrings(releaseKeys, input.ReleaseIDs) || !equalSortedStrings(responseKeys, expectedKeys) {
			return errors.New("canonical artist requested scope differs from seal")
		}
		catalogDigest, catalogIDs, err := matchingCanonicalArtistCatalogManifest(ctx, tx, runID)
		if err != nil || !equalDigest(row.CatalogDigest, catalogDigest[:]) {
			return errors.New("canonical artist catalog manifest differs from seal")
		}
		var phase struct {
			Input  []byte `bun:"input"`
			Output []byte `bun:"output"`
		}
		if err := tx.NewRaw(`SELECT input,output FROM matching_acquisition_phase WHERE run_id=? AND revision=? AND phase=?`,
			runID, row.Revision-1, MatchingAcquisitionReleaseHydration).Scan(ctx, &phase); err != nil {
			return fmt.Errorf("read canonical artist hydration manifest: %w", err)
		}
		var proof struct {
			Mode   string                         `json:"canonical_mode"`
			Ranked []string                       `json:"ranked_release_ids"`
			Deps   *MatchingCanonicalDependencies `json:"canonical_dependencies"`
		}
		var manifest struct {
			Lookups []struct {
				ReleaseID string    `json:"release_id"`
				RequestID uuid.UUID `json:"request_id"`
				CacheKey  string    `json:"cache_key"`
			} `json:"lookups"`
		}
		if json.Unmarshal(phase.Input, &proof) != nil || json.Unmarshal(phase.Output, &manifest) != nil ||
			proof.Mode != "canonical_artist_v1" || proof.Deps == nil || !canonicalDependenciesValid(*proof.Deps) ||
			!equalSortedStrings(proof.Ranked, input.ReleaseIDs) || len(manifest.Lookups) != len(input.ReleaseIDs) {
			return errors.New("canonical artist hydration manifest is invalid")
		}
		result.Responses = make(map[string]*ProviderCachedResponse, len(expectedKeys))
		entities := make(map[MatchingCanonicalKey]MatchingProjectionEntity)
		sets := make([]MatchingCanonicalDependencies, 0, len(manifest.Lookups))
		for i, lookup := range manifest.Lookups {
			if lookup.ReleaseID != input.ReleaseIDs[i] || lookup.RequestID == uuid.Nil ||
				lookup.CacheKey != "release-lookup:"+lookup.ReleaseID || !containsString(input.ReleaseLookupCacheKeys, lookup.CacheKey) {
				return errors.New("canonical artist lookup manifest differs from seal")
			}
			if _, ok := catalogIDs[lookup.ReleaseID]; !ok {
				return errors.New("canonical artist selected release is outside catalog")
			}
			receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, matchingAcquisitionResponseProvenance{
				RequestID: lookup.RequestID, CacheKey: lookup.CacheKey, PayloadSHA: input.ReleaseLookupPayloadSHA256[lookup.CacheKey],
			})
			if err != nil {
				return fmt.Errorf("read canonical artist selected receipt: %w", err)
			}
			if err := appendCanonicalArtistProjection(&result, entities, &sets, receipt, row.SourceID, row.ProviderID, row.Identity, lookup.ReleaseID); err != nil {
				return err
			}
		}
		merged, err := MergeMatchingCanonicalDependencies(sets...)
		if err != nil {
			return fmt.Errorf("merge canonical artist selected observations: %w", err)
		}
		combined, err := MergeMatchingCanonicalDependencies(*proof.Deps, merged)
		if err != nil || !reflect.DeepEqual(combined, *input.CanonicalDependencies) {
			return errors.New("canonical artist seal differs from owned observations")
		}
		result.CanonicalDependencies = &merged
		for _, entity := range entities {
			result.ProjectionEntities = append(result.ProjectionEntities, entity)
		}
		sort.Slice(result.ProjectionEntities, func(i, j int) bool {
			a, b := result.ProjectionEntities[i], result.ProjectionEntities[j]
			return canonicalKeyLess(MatchingCanonicalKey{Kind: a.Kind, MBID: a.ProviderKey}, MatchingCanonicalKey{Kind: b.Kind, MBID: b.ProviderKey})
		})
		// Discovery responses are owned by the first three historical phases.
		var phases []struct {
			Provenance []byte `bun:"response_provenance"`
		}
		if err := tx.NewRaw(`SELECT response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision BETWEEN 1 AND 3 ORDER BY revision`, runID).Scan(ctx, &phases); err != nil {
			return err
		}
		for _, phase := range phases {
			var provenance []matchingAcquisitionResponseProvenance
			if json.Unmarshal(phase.Provenance, &provenance) != nil || len(provenance) != 1 || !containsString(input.CatalogCacheKeys, provenance[0].CacheKey) {
				return errors.New("canonical artist catalog response scope differs from seal")
			}
			receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance[0])
			if err != nil || result.Responses[provenance[0].CacheKey] != nil {
				return errors.New("canonical artist catalog receipt is invalid")
			}
			result.Responses[receipt.CacheKey] = &ProviderCachedResponse{ProviderSourceID: row.SourceID, ProviderID: row.ProviderID,
				CacheKey: receipt.CacheKey, Payload: receipt.Payload, Revision: receipt.Revision}
		}
		if len(result.Responses) != len(expectedKeys) {
			return errors.New("canonical artist owned response scope is incomplete")
		}
		result.AcceptedProjectionRevision = acceptedProjectionRevision(result.Releases, result.ProjectionEntities, result.Responses)
		return nil
	}()
	if err != nil {
		return ProviderMatchingSnapshot{}, err
	}
	return result, nil
}

func appendCanonicalArtistProjection(result *ProviderMatchingSnapshot, entities map[MatchingCanonicalKey]MatchingProjectionEntity,
	sets *[]MatchingCanonicalDependencies, receipt *MatchingArtistResponse, sourceID, providerID uuid.UUID, identity, releaseID string,
) error {
	if receipt == nil || receipt.Kind != "provider_release_lookup" || receipt.Role != "" || receipt.Projection == nil {
		return errors.New("canonical artist selected receipt is not a full release lookup")
	}
	projection := receipt.Projection
	key := "release-lookup:" + releaseID
	response := projection.Responses[key]
	if receipt.CacheKey != key || projection.Source.ID != sourceID || projection.Source.ProviderID != providerID ||
		projection.Source.ConfigurationIdentity != identity || projection.CanonicalDependencies == nil ||
		projection.CanonicalDependencies.Scope != (MatchingCanonicalScope{ProviderSourceID: sourceID, ConfigurationIdentity: identity}) ||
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
	refs := make(map[MatchingCanonicalKey]MatchingCanonicalEntityRef, len(projection.CanonicalDependencies.Entities))
	for _, ref := range projection.CanonicalDependencies.Entities {
		refs[MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}] = ref
	}
	releaseRef, hasRelease := refs[MatchingCanonicalKey{Kind: "release", MBID: releaseID}]
	if !hasRelease || releaseRef.Absent || releaseRef.ContentRevision <= 0 {
		return errors.New("canonical artist selected receipt lacks its release reference")
	}
	for _, track := range projection.Releases[0].Tracks {
		if _, ok := refs[MatchingCanonicalKey{Kind: "recording", MBID: track.RecordingProviderKey}]; !ok {
			return errors.New("canonical artist selected receipt lacks a recording reference")
		}
	}
	for _, entity := range projection.ProjectionEntities {
		entityKey := MatchingCanonicalKey{Kind: entity.Kind, MBID: entity.ProviderKey}
		ref, ok := refs[entityKey]
		if !validCanonicalKey(entityKey) || !ok || ref.Absent {
			return errors.New("canonical artist selected projection has invalid entity identity")
		}
		if _, ok := entities[entityKey]; !ok {
			entities[entityKey] = entity
		}
	}
	result.Releases = append(result.Releases, projection.Releases[0])
	result.Responses[key] = response
	*sets = append(*sets, *projection.CanonicalDependencies)
	return nil
}

// validateAcceptedMatchingArtistResponsesTx proves that every accepted artist
// response bound to the run still describes the same current provider data.
// Accepted payloads, revisions and lookup identities stay exact; release
// projections compare normalized values instead of the aggregate projection
// digest, because a sibling request can re-accept a shared release, recording or
// artist and advance only its observation order.
func validateAcceptedMatchingArtistResponsesTx(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, source ProviderSource,
	current ProviderMatchingSnapshot, responseKeys []string,
) (map[string]MatchingRelease, error) {
	var dependencies []struct {
		RequestID uuid.UUID `bun:"request_id"`
		CacheKey  string    `bun:"cache_key"`
	}
	if err := tx.NewRaw(`SELECT dependency.request_id, dependency.cache_key `+artistResponseScope+`
		AND dependency.parent_run_id=? AND dependency.terminal_outcome='succeeded'
		AND child.state='succeeded' AND dependency.cache_key IN (?)`,
		runID, bun.List(responseKeys)).Scan(ctx, &dependencies); err != nil {
		return nil, fmt.Errorf("read accepted artist matching dependencies: %w", err)
	}
	requests := make(map[string]uuid.UUID, len(dependencies))
	for _, dependency := range dependencies {
		if requests[dependency.CacheKey] != uuid.Nil {
			return nil, errors.New("accepted artist matching response key is ambiguous")
		}
		requests[dependency.CacheKey] = dependency.RequestID
	}
	frozenReleases := make(map[string]MatchingRelease, len(responseKeys))
	for _, key := range responseKeys {
		receipt, err := getMatchingArtistResponse(ctx, tx, runID, requests[key], key, nil)
		if err != nil {
			return nil, err
		}
		if receipt == nil {
			return nil, fmt.Errorf("accepted artist matching response %q is missing", key)
		}
		if receipt.Kind != "provider_release_lookup" {
			var phases []struct {
				Provenance []byte `bun:"response_provenance"`
			}
			if err := tx.NewRaw(`SELECT response_provenance FROM matching_acquisition_phase
				WHERE run_id=? AND phase IN ('artist_catalog_page','catalog_ready')`, runID).Scan(ctx, &phases); err != nil {
				return nil, fmt.Errorf("read accepted artist discovery provenance: %w", err)
			}
			found := false
			for _, phase := range phases {
				var provenance []matchingAcquisitionResponseProvenance
				if json.Unmarshal(phase.Provenance, &provenance) != nil || len(provenance) != 1 {
					return nil, errors.New("accepted artist discovery provenance is invalid")
				}
				if provenance[0].RequestID == requests[key] && provenance[0].CacheKey == key {
					if found || fmt.Sprintf("%x", sha256.Sum256(receipt.Payload)) != provenance[0].PayloadSHA {
						return nil, errors.New("accepted artist discovery receipt differs from provenance")
					}
					found = true
				}
			}
			if !found {
				return nil, errors.New("accepted artist discovery provenance is missing")
			}
			continue
		}
		accepted := current.Responses[key]
		if accepted == nil || !matchingJSONEqual(accepted.Payload, receipt.Payload) ||
			!equalOptionalString(accepted.Revision, receipt.Revision) {
			attrs := []slog.Attr{slog.String("cache_key_sha256", matchingDiagnosticHash(key)),
				slog.String("request_id", requests[key].String()), slog.Any("expected_revision", receipt.Revision)}
			if accepted != nil {
				attrs = append(attrs, slog.Any("observed_revision", accepted.Revision), matchingJSONDiff(receipt.Payload, accepted.Payload))
			} else {
				attrs = append(attrs, slog.Bool("response_missing", true))
			}
			return nil, matchConflict("accepted_artist_response", attrs...)
		}
		frozen := receipt.Projection
		releaseKey := strings.TrimPrefix(key, "release-lookup:")
		if frozen == nil || frozen.Source.ID != source.ID || len(frozen.Releases) != 1 ||
			frozen.Releases[0].ProviderKey != releaseKey || !frozen.Releases[0].Complete {
			return nil, errors.New("accepted artist matching release projection is invalid")
		}
		lookup, err := readMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{releaseKey}, []string{key}, false)
		if err != nil {
			return nil, err
		}
		release := frozen.Releases[0]
		if err := compareFallbackLayoutProjections(*frozen, lookup); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) {
				attrs := []slog.Attr{slog.String("release_id", releaseKey), slog.String("request_id", requests[key].String())}
				return nil, matchConflict("accepted_artist_release_projection", append(attrs, matchingProjectionDiagnostics(frozen, lookup)...)...)
			}
			return nil, fmt.Errorf("check accepted artist matching release: %w", err)
		}
		frozenReleases[releaseKey] = release
	}
	return frozenReleases, nil
}

func validateAcceptedMatchingArtistResponse(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, response matchingAcquisitionResponseProvenance,
) (*MatchingArtistResponse, error) {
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
	Kind       string                         `json:"kind"`
	CacheKey   string                         `json:"cache_key"`
	Role       string                         `json:"role,omitempty"`
	Payload    json.RawMessage                `json:"payload,omitempty"`
	Revision   *string                        `json:"revision,omitempty"`
	Projection *ProviderMatchingSnapshot      `json:"projection,omitempty"`
	Canonical  *MatchingCanonicalDependencies `json:"canonical,omitempty"`
}

const artistResponseScope = `
	FROM matching_provider_dependency dependency
	JOIN matching_run run ON run.id=dependency.parent_run_id
	JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
	JOIN operation child ON child.id=dependency.request_id
	WHERE child.kind IN ('provider_artist_search','provider_artist_lookup','provider_artist_release_browse','provider_release_lookup')
		AND acquisition.intent_version=2 AND jsonb_typeof(acquisition.intent->'layout_target')='object'
		AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
		AND run.immutable_plan->>'mode'='automatic'
		AND EXISTS (SELECT 1 FROM matching_acquisition_phase admitted
			WHERE admitted.run_id=run.id AND admitted.revision=0 AND admitted.phase='admitted'
				AND admitted.output->>'canonical_mode'='canonical_artist_v1')
		AND child.provider_source_id=run.provider_source_id
		AND child.provider_configuration_identity=run.provider_configuration_identity
		AND child.provider_cache_key=dependency.cache_key`

func (repository *SetupManagerRepository) GetMatchingArtistResponse(ctx context.Context, runID, requestID uuid.UUID) (*MatchingArtistResponse, error) {
	return getMatchingArtistResponse(ctx, repository.db, runID, requestID, "", nil)
}

func getMatchingArtistResponse(ctx context.Context, db bun.IDB, runID, requestID uuid.UUID, cacheKey string, fence *ProviderDeliveryFence) (*MatchingArtistResponse, error) {
	query := `SELECT dependency.accepted_artist_response::text, child.kind, dependency.cache_key,
		child.provider_source_id, child.provider_configuration_identity, dependency.parent_run_id ` + artistResponseScope + `
		AND dependency.request_id=? AND dependency.accepted_artist_response IS NOT NULL`
	args := []any{requestID}
	if runID != uuid.Nil {
		query += ` AND dependency.parent_run_id=? AND dependency.terminal_outcome='succeeded' AND child.state='succeeded'`
		args = append(args, runID)
	}
	if fence != nil {
		query += ` AND child.state='running' AND child.attempt=? AND child.river_job_id=? AND child.provider_execution_epoch=?`
		args = append(args, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch)
	}
	if cacheKey != "" {
		query += ` AND dependency.cache_key=?`
		args = append(args, cacheKey)
	}
	var encoded, kind, savedKey string
	var sourceID uuid.UUID
	var savedRunID uuid.UUID
	var identity string
	if err := db.NewRaw(query, args...).Scan(ctx, &encoded, &kind, &savedKey, &sourceID, &identity, &savedRunID); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read accepted artist matching response: %w", err)
	}
	var receipt MatchingArtistResponse
	if err := json.Unmarshal([]byte(encoded), &receipt); err != nil {
		return nil, fmt.Errorf("decode accepted artist matching response: %w", err)
	}
	if receipt.Kind != kind || receipt.CacheKey != savedKey {
		return nil, errors.New("accepted artist matching response identity differs from dependency")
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
	var rows []struct {
		RunID    uuid.UUID      `bun:"parent_run_id"`
		Kind     string         `bun:"kind"`
		Existing sql.NullString `bun:"accepted_artist_response"`
	}
	if err := tx.NewRaw(`SELECT dependency.parent_run_id,child.kind,dependency.accepted_artist_response::text AS accepted_artist_response `+artistResponseScope+`
		AND dependency.request_id=? AND dependency.cache_key=? AND dependency.terminal_outcome IS NULL
		AND child.state='running' AND child.attempt=? AND child.river_job_id=? AND child.provider_execution_epoch=?
		AND run.provider_source_id=? AND run.provider_configuration_identity=?
		FOR UPDATE OF dependency`, fence.OperationID, key, fence.Attempt, fence.RiverJobID,
		fence.ExecutionEpoch, source.ID, source.ConfigurationIdentity).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("lock accepted artist matching dependency: %w", err)
	}
	if len(rows) == 0 {
		return nil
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
		if row.Existing.Valid {
			var saved MatchingArtistResponse
			if json.Unmarshal([]byte(row.Existing.String), &saved) != nil || saved.Kind != row.Kind || saved.CacheKey != key {
				return errors.New("accepted artist matching response conflicts with saved response")
			}
			if saved.Role == "canonical_header" {
				headerRole, err := canonicalArtistLookupRole(ctx, tx, row.RunID, fence.OperationID, key, true)
				if err != nil {
					return err
				}
				if headerRole != saved.Role || !validCanonicalHeaderReceipt(saved, source.ID, source.ConfigurationIdentity) {
					return errors.New("accepted canonical header receipt is invalid")
				}
				continue
			}
			if saved.Role != "" || !matchingJSONEqual(saved.Payload, payload) || !equalOptionalString(saved.Revision, revision) {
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
			continue
		}
		// Different runs can register the same operation for different roles.
		receipt := MatchingArtistResponse{Kind: row.Kind, CacheKey: key, Payload: payload, Revision: revision}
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
			if id, err := uuid.Parse(releaseKey); err != nil || key != "release-lookup:"+id.String() {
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
				projection, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, source.ConfigurationIdentity,
					[]string{releaseKey}, []string{key}, false)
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
		result, err := tx.NewRaw(`UPDATE matching_provider_dependency SET accepted_artist_response=?::jsonb
			WHERE parent_run_id=? AND request_id=?
				AND (accepted_artist_response IS NULL OR accepted_artist_response=?::jsonb)`,
			string(raw), row.RunID, fence.OperationID, string(raw)).Exec(ctx)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.New("accepted artist matching response conflicts with saved response")
		}
	}
	return nil
}

// CaptureMatchingArtistResponseReuse freezes cache reuse under the same source
// lock order as accepting a new response.
func (repository *ProviderCacheRepository) CaptureMatchingArtistResponseReuse(ctx context.Context, fence ProviderDeliveryFence, expected *ProviderCachedResponse) (bool, error) {
	var needed bool
	if err := repository.db.NewRaw(`SELECT EXISTS(SELECT 1 `+artistResponseScope+`
		AND dependency.request_id=?)`, fence.OperationID).Scan(ctx, &needed); err != nil || !needed {
		return false, err
	}
	var captured bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		var operationID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM operation WHERE id=? AND state='running' AND attempt=? AND river_job_id=?
			AND provider_execution_epoch=? FOR UPDATE`, fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch).
			Scan(ctx, &operationID); err != nil {
			return fmt.Errorf("lock artist matching response delivery: %w", err)
		}
		var source ProviderSource
		if err := tx.NewRaw(`SELECT source.id,source.provider_id,source.endpoint,source.configuration_identity FROM provider_source source
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=source.configuration_identity
			WHERE source.id=? FOR SHARE OF source`, expected.ProviderSourceID).Scan(ctx, &source); err != nil {
			return fmt.Errorf("lock artist matching response source: %w", err)
		}
		var cached ProviderCachedResponse
		if err := tx.NewRaw(`SELECT payload,revision FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? AND accepted_generation IS NOT NULL FOR SHARE`,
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
		if err := captureMatchingArtistResponse(ctx, tx, fence, source, expected.CacheKey, cached.Payload, cached.Revision); err != nil {
			return err
		}
		receipt, err := getMatchingArtistResponse(ctx, tx, uuid.Nil, fence.OperationID, expected.CacheKey, &fence)
		if err == nil && receipt == nil {
			return errors.New("artist matching response lost its delivery")
		}
		captured = receipt != nil
		return err
	})
	return captured, err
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
