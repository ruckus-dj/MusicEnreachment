package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

const MatchingAcquisitionArtistRecordingHydration = "artist_recording_hydration"

var ErrMatchingRecordingCardsUnavailable = errors.New("required MusicBrainz recording cards are unavailable")

type MatchingArtistReleaseLookup struct {
	ReleaseID string    `json:"release_id"`
	RequestID uuid.UUID `json:"request_id"`
	CacheKey  string    `json:"cache_key"`
}

type MatchingArtistHydrationOutput struct {
	CanonicalMode string                        `json:"canonical_mode"`
	Lookups       []MatchingArtistReleaseLookup `json:"lookups"`
	MatchingRecordingHydrationWaitManifest
	HandoffRecheckDeadline *time.Time `json:"handoff_recheck_deadline,omitempty"`
	HandoffRecordingIDs    []string   `json:"handoff_recording_ids,omitempty"`
}

// MatchingRequiredRecordingIDs derives the exact required set from selected
// immutable release layouts, not from search, headers, or the whole catalog.
func MatchingRequiredRecordingIDs(releases []catalogdb.MatchingRelease) ([]string, error) {
	set := make(map[string]bool)
	for _, release := range releases {
		for _, track := range release.Tracks {
			if !validCanonicalID(track.RecordingProviderKey) {
				return nil, errors.New("selected release has an invalid recording identity")
			}
			set[track.RecordingProviderKey] = true
		}
	}
	return mapKeys(set), nil
}

func (repository *SetupManagerRepository) ReadMatchingRequiredRecordingCards(ctx context.Context, scope MatchingCanonicalScope, ids []string) (MatchingCanonicalDependencies, []string, error) {
	var cards matchingArtistRecordingCards
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var providerID uuid.UUID
		err := tx.NewRaw(`SELECT source.provider_id FROM provider_source source
			JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=source.configuration_identity
			WHERE source.id=? AND source.configuration_identity=?`, scope.ProviderSourceID, scope.ConfigurationIdentity).Scan(ctx, &providerID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMatchingCanonicalDependenciesStale
		}
		if err != nil {
			return err
		}
		cards, err = readMatchingArtistRecordingCards(ctx, tx, scope, providerID, ids, true)
		return err
	})
	return cards.deps, cards.missing, err
}

type matchingArtistRecordingCards struct {
	deps     MatchingCanonicalDependencies
	entities []MatchingProjectionEntity
	missing  []string
	fetched  map[string]time.Time
}

func readMatchingArtistRecordingCards(ctx context.Context, tx bun.IDB, scope MatchingCanonicalScope, providerID uuid.UUID, ids []string, includeArtists bool) (matchingArtistRecordingCards, error) {
	cards := matchingArtistRecordingCards{deps: MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{},
	}}
	if len(ids) == 0 {
		return cards, nil
	}
	type entityRow struct {
		MatchingProjectionEntity
		Revision  int64        `bun:"content_revision"`
		Payload   []byte       `bun:"payload"`
		FetchedAt sql.NullTime `bun:"fetched_at"`
		CheckedAt sql.NullTime `bun:"last_successful_check_at"`
	}
	var rows []entityRow
	if err := tx.NewRaw(`SELECT entity.entity_kind AS kind,entity.provider_key,entity.name,entity.fields,entity.field_evidence,
			entity.raw_source,entity.authority,entity.fetch_order,entity.complete,entity.content_revision,
			entity.last_successful_check_at,cache.payload,cache.fetched_at
		FROM provider_source_entity entity
		JOIN provider_source source ON source.id=entity.provider_source_id AND source.provider_id=entity.provider_id
		JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
		JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=source.configuration_identity
		LEFT JOIN provider_response_cache cache ON cache.provider_source_id=entity.provider_source_id AND cache.provider_id=entity.provider_id
			AND cache.cache_key=('recording-lookup:' || entity.provider_key) AND cache.accepted_generation IS NOT NULL
			AND cache.accepted_configuration_identity=source.configuration_identity AND cache.payload=entity.raw_source
		WHERE entity.provider_source_id=? AND entity.provider_id=? AND entity.entity_kind='recording'
			AND source.configuration_identity=?
			AND entity.content_revision>0 AND entity.provider_key IN (?) ORDER BY entity.provider_key`,
		scope.ProviderSourceID, providerID, scope.ConfigurationIdentity, bun.List(ids)).Scan(ctx, &rows); err != nil {
		return cards, fmt.Errorf("read selected recording cards: %w", err)
	}
	present, artists := make(map[string]bool), make(map[string]bool)
	cards.fetched = make(map[string]time.Time, len(rows))
	for _, row := range rows {
		var fetched time.Time
		switch storedRecordingSource(row.FieldEvidence) {
		case DirectRecordingLookupEvidence:
			if !row.FetchedAt.Valid || musicbrainz.ValidateLookupPayload("recording", row.ProviderKey, row.Payload) != nil {
				continue
			}
			fetched = row.FetchedAt.Time
		case RecordingBrowseEvidence:
			if !row.CheckedAt.Valid || !musicbrainz.ValidateBrowsedRecording(row.ProviderKey, row.RawSource) {
				continue
			}
			fetched = row.CheckedAt.Time
		default:
			continue
		}
		fields, usable, err := canonicalMatchingDirectFields("recording", row.Name, row.Fields, row.FieldEvidence, row.Complete)
		if err != nil {
			return cards, err
		}
		if !usable {
			continue
		}
		present[row.ProviderKey] = true
		cards.fetched[row.ProviderKey] = fetched
		cards.deps.Entities = append(cards.deps.Entities, MatchingCanonicalEntityRef{Kind: "recording", MBID: row.ProviderKey, ContentRevision: row.Revision})
		cards.entities = append(cards.entities, row.MatchingProjectionEntity)
		for _, key := range canonicalMatchingRecordingArtistKeys(fields) {
			if !validCanonicalID(key) {
				return cards, ErrMatchingRecordingCardsUnavailable
			}
			artists[key] = true
		}
	}
	for _, id := range ids {
		if !present[id] {
			cards.missing = append(cards.missing, id)
		}
	}
	if !includeArtists || len(cards.missing) != 0 || len(artists) == 0 {
		return cards, nil
	}
	rows = nil
	if err := tx.NewRaw(`SELECT entity_kind AS kind,provider_key,name,fields,field_evidence,raw_source,authority,
			fetch_order,complete,content_revision FROM provider_source_entity
		WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist' AND content_revision>0 AND provider_key IN (?)
		ORDER BY provider_key`, scope.ProviderSourceID, providerID, bun.List(mapKeys(artists))).Scan(ctx, &rows); err != nil {
		return cards, fmt.Errorf("read selected recording artist credits: %w", err)
	}
	for _, row := range rows {
		delete(artists, row.ProviderKey)
		cards.deps.Entities = append(cards.deps.Entities, MatchingCanonicalEntityRef{Kind: "artist", MBID: row.ProviderKey, ContentRevision: row.Revision})
		cards.entities = append(cards.entities, row.MatchingProjectionEntity)
	}
	for id := range artists {
		cards.deps.Entities = append(cards.deps.Entities, MatchingCanonicalEntityRef{Kind: "artist", MBID: id, Absent: true})
	}
	sort.Slice(cards.deps.Entities, func(i, j int) bool {
		a, b := cards.deps.Entities[i], cards.deps.Entities[j]
		return canonicalKeyLess(MatchingCanonicalKey{Kind: a.Kind, MBID: a.MBID}, MatchingCanonicalKey{Kind: b.Kind, MBID: b.MBID})
	})
	return cards, nil
}

// CanReuseRecordingLookupForMatching requires a direct canonical card only for
// recording deliveries owned by a required matching wave. Existing non-matching
// recording cache reuse keeps its previous rules.
func (repository *ProviderCacheRepository) CanReuseRecordingLookupForMatching(ctx context.Context, requestID uuid.UUID, response *ProviderCachedResponse, id string, identity string) (bool, error) {
	var required bool
	if err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_provider_dependency dependency
		JOIN matching_acquisition acquisition ON acquisition.run_id=dependency.parent_run_id
		JOIN matching_acquisition_phase phase ON phase.run_id=acquisition.run_id AND phase.revision=acquisition.revision
		WHERE dependency.request_id=? AND dependency.terminal_outcome IS NULL
			AND phase.output->>'recording_hydration_deadline' IS NOT NULL
			AND EXISTS (SELECT 1 FROM jsonb_array_elements(phase.output->'recording_lookups') lookup
				WHERE lookup->>'request_id'=dependency.request_id::text))`, requestID).Scan(ctx, &required); err != nil {
		return false, err
	}
	if !required {
		return true, nil
	}
	if response == nil || !validCanonicalID(id) || response.CacheKey != "recording-lookup:"+id || identity == "" {
		return false, nil
	}
	scope := MatchingCanonicalScope{ProviderSourceID: response.ProviderSourceID, ConfigurationIdentity: identity}
	cards, err := readMatchingArtistRecordingCards(ctx, repository.db, scope, response.ProviderID, []string{id}, false)
	return len(cards.entities) == 1 && cards.entities[0].IsDirectRecording(), err
}

func validateArtistRecordingHydrationAdmission(ctx context.Context, tx bun.Tx, runID uuid.UUID, previous, phase MatchingAcquisitionPhase, provenance []matchingAcquisitionResponseProvenance, source matchingAcquisitionSourceFence, children []MatchingProviderRequest) error {
	var prior, output MatchingArtistHydrationOutput
	var proof struct {
		Mode string                        `json:"canonical_mode"`
		Deps MatchingCanonicalDependencies `json:"canonical_dependencies"`
	}
	if !matchingJSONEqual(previous.Input, phase.Input) || json.Unmarshal(previous.Input, &proof) != nil ||
		proof.Mode != "canonical_artist_v1" || !canonicalDependenciesValid(proof.Deps) ||
		proof.Deps.Scope != (MatchingCanonicalScope{ProviderSourceID: source.SourceID, ConfigurationIdentity: source.Identity}) ||
		json.Unmarshal(previous.Output, &prior) != nil || json.Unmarshal(phase.Output, &output) != nil ||
		prior.CanonicalMode != proof.Mode || output.CanonicalMode != proof.Mode || prior.RecordingLookups != nil ||
		!slices.Equal(prior.Lookups, output.Lookups) || len(output.Lookups) == 0 || len(output.Lookups) > 10 ||
		prior.RecordingHydrationDeadline != nil || output.RecordingHydrationDeadline != nil ||
		len(provenance) != len(output.Lookups) || output.RecordingLookups == nil || len(*output.RecordingLookups) != len(children) {
		return errors.New("invalid selected recording hydration manifest")
	}
	result := ProviderMatchingSnapshot{Responses: make(map[string]*ProviderCachedResponse)}
	entities := make(map[MatchingCanonicalKey]MatchingProjectionEntity)
	sets := []MatchingCanonicalDependencies{proof.Deps}
	for i, lookup := range output.Lookups {
		response := provenance[i]
		if lookup.RequestID != response.RequestID || lookup.CacheKey != response.CacheKey {
			return errors.New("recording hydration does not use the selected release receipts")
		}
		receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, response)
		if err != nil {
			return err
		}
		if err := appendCanonicalArtistProjection(&result, entities, &sets, receipt, source.SourceID, source.ProviderID, source.Identity, lookup.ReleaseID); err != nil {
			return err
		}
	}
	deps, err := MergeMatchingCanonicalDependencies(sets...)
	if err != nil {
		return err
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, deps); err != nil {
		return err
	}
	required, err := MatchingRequiredRecordingIDs(result.Releases)
	if err != nil {
		return err
	}
	cards, err := readMatchingArtistRecordingCards(ctx, tx, deps.Scope, source.ProviderID, required, false)
	if err != nil {
		return err
	}
	requested := make(map[string]bool, len(children))
	for i, lookup := range *output.RecordingLookups {
		child := children[i]
		op := child.Operation
		var intent struct {
			MBID string `json:"mbid"`
		}
		if _, selected := slices.BinarySearch(required, lookup.RecordingID); !selected || requested[lookup.RecordingID] ||
			lookup.RequestID == uuid.Nil || child.Args == nil || op == nil || op.ID != lookup.RequestID ||
			op.Kind != "provider_recording_lookup" || op.ProviderCacheKey == nil || *op.ProviderCacheKey != "recording-lookup:"+lookup.RecordingID ||
			op.ProviderSourceID == nil || *op.ProviderSourceID != source.SourceID || op.ProviderConfigurationIdentity == nil ||
			*op.ProviderConfigurationIdentity != source.Identity || json.Unmarshal(op.InputSnapshot, &intent) != nil || intent.MBID != lookup.RecordingID {
			return errors.New("invalid selected recording lookup")
		}
		requested[lookup.RecordingID] = true
	}
	for _, id := range cards.missing {
		if !requested[id] {
			// A card which was valid in the planning view changed before this
			// transition. This is a true revision/configuration race.
			return ErrMatchingCanonicalDependenciesStale
		}
	}
	return nil
}
