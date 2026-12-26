package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

type RecoveryDiagnosticInput struct {
	ConfigurationIdentity string
	Group                 IncomingGroupingGroup
	Intent                MatchingAcquisitionIntent
	Tags                  []map[string][]string
	Positions             []policy.ISRCPosition
	ReleaseFields         map[string]json.RawMessage
}

// RecoveryISRCData contains the local ranking evidence, not hydrated cards.
type RecoveryISRCData struct {
	Positions     []policy.ISRCPosition
	ReleaseFields map[string]json.RawMessage
	// Dependencies fence observed rows, not new matches to the same codes.
	Dependencies MatchingCanonicalDependencies
}

// ReadRecoveryISRC observes matching positions, release headers and their
// revisions under the same exact MusicBrainz configuration.
func (repository *ProviderCacheRepository) ReadRecoveryISRC(ctx context.Context, scope MatchingCanonicalScope, tags []map[string][]string) (RecoveryISRCData, error) {
	if !validCanonicalScope(scope) {
		return RecoveryISRCData{}, ErrMatchingCanonicalDependenciesStale
	}
	codes := make(map[string]bool)
	addRecoveryISRCCodes(codes, tags)
	var result RecoveryISRCData
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var valid bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM provider_source s JOIN provider p ON p.id=s.provider_id
			JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
			WHERE s.id=? AND s.configuration_identity=? AND p.code='musicbrainz'
		)`, scope.ProviderSourceID, scope.ConfigurationIdentity).Scan(ctx, &valid); err != nil {
			return fmt.Errorf("read recovery ISRC scope: %w", err)
		}
		if !valid {
			return ErrMatchingCanonicalDependenciesStale
		}

		positions, refs, err := recoveryISRCPositions(ctx, tx, scope.ProviderSourceID, codes)
		if err != nil {
			return err
		}
		fields, err := recoveryReleaseFields(ctx, tx, scope.ProviderSourceID, positions)
		if err != nil {
			return err
		}
		deps, err := MergeMatchingCanonicalDependencies(MatchingCanonicalDependencies{
			SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
			Scope:         scope,
			Entities:      refs,
			Discographies: []MatchingCanonicalDiscographyRef{},
		})
		if err != nil {
			return err
		}
		result = RecoveryISRCData{Positions: positions, ReleaseFields: fields, Dependencies: deps}
		return nil
	})
	if err != nil {
		return RecoveryISRCData{}, err
	}
	return result, nil
}

// ProjectRecoveryTracks applies the production track projection to detached
// observations. A release-embedded recording alone cannot qualify a layout.
func ProjectRecoveryTracks(snapshot *ProviderMatchingSnapshot) error {
	for i := range snapshot.Releases {
		release := &snapshot.Releases[i]
		if !release.Complete || !canonicalMatchingReleaseComplete(*release) {
			return ErrMatchingCanonicalGraphUnavailable
		}
		canonicalMatchingReleaseCredits(release)
	}
	required, err := MatchingRequiredRecordingIDs(snapshot.Releases)
	if err != nil {
		return err
	}
	recordings := make(map[string]MatchingProjectionEntity)
	artists := make(map[string]bool)
	for i := range snapshot.ProjectionEntities {
		entity := &snapshot.ProjectionEntities[i]
		if entity.Kind == "artist" && entity.Name != "" {
			artists[entity.ProviderKey] = true
		}
		if entity.Kind != "recording" {
			continue
		}
		// Fresh normalized lookups are not merged database rows. There is no
		// persisted fetch order to validate, and we must not invent one.
		if snapshot.CanonicalDependencies == nil {
			if entity.Authority == 3 && entity.Name != "" && directRecordingMarker(entity.FieldEvidence) != nil {
				recordings[entity.ProviderKey] = *entity
			}
			continue
		}
		fields, usable, err := canonicalMatchingDirectFields(
			"recording", entity.Name, entity.Fields, entity.FieldEvidence, entity.Complete,
		)
		if err != nil {
			return err
		}
		if usable {
			entity.Fields = fields
			recordings[entity.ProviderKey] = *entity
		}
	}
	for _, id := range required {
		if _, ok := recordings[id]; !ok {
			return ErrMatchingRecordingCardsUnavailable
		}
	}
	for _, entity := range snapshot.ProjectionEntities {
		if entity.Kind == "recording" {
			for _, id := range canonicalMatchingRecordingArtistKeys(entity.Fields) {
				if !artists[id] {
					return ErrMatchingRecordingCardsUnavailable
				}
			}
		}
	}
	applyCanonicalTracks(snapshot.Releases, snapshot.ProjectionEntities, recordings)
	return nil
}

// ReadEmptyArtistSearches visits only current automatic targets parked on an
// empty initial search. Neither an absent receipt nor an empty catalogue is
// evidence of a successful empty search.
func ReadEmptyArtistSearches(
	ctx context.Context,
	db *bun.DB,
	visit func(RecoveryDiagnosticInput),
) (rejected int, err error) {
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	err = db.RunInTx(ctx, options, func(ctx context.Context, tx bun.Tx) error {
		var rows []struct {
			RunID      uuid.UUID
			GroupID    uuid.UUID
			SourceID   uuid.UUID
			Identity   string
			Intent     json.RawMessage
			Provenance json.RawMessage
		}
		err := tx.NewRaw(`SELECT run.id AS run_id, target.group_id, run.provider_source_id AS source_id, acquisition.intent,
				phase.response_provenance AS provenance, source.configuration_identity AS identity
			FROM matching_run run
			JOIN matching_run_target target ON target.run_id=run.id
			JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
				AND generation.current_run_id=run.id AND generation.high_water=target.target_generation
			JOIN incoming_group g ON g.id=target.group_id AND g.revision=target.captured_group_revision
			JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
			JOIN matching_acquisition_phase phase ON phase.run_id=run.id AND phase.revision=acquisition.revision
			JOIN provider_source source ON source.id=run.provider_source_id
				AND source.configuration_identity=run.provider_configuration_identity
			JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
				AND config.setting_value=run.provider_configuration_identity
			WHERE run.immutable_plan->>'mode'='automatic'
				AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
				AND run.state='waiting_policy' AND phase.phase='waiting_policy'
				AND phase.output->>'reason'='artist_search_no_results'`).Scan(ctx, &rows)
		if err != nil || len(rows) == 0 {
			return err
		}
		groups, err := loadIncomingGroupingGroups(ctx, tx)
		if err != nil {
			return err
		}
		byID := make(map[uuid.UUID]IncomingGroupingGroup, len(groups))
		for _, group := range groups {
			byID[group.ID] = group
		}
		inputs := make(map[uuid.UUID][]RecoveryDiagnosticInput)
		for _, row := range rows {
			group := byID[row.GroupID]
			var intent MatchingAcquisitionIntent
			var proof []matchingAcquisitionResponseProvenance
			if json.Unmarshal(row.Intent, &intent) != nil || len(intent.InitialProviderInputs) != 1 ||
				len(intent.Targets) != 1 || intent.Targets[0].GroupID != group.ID || intent.Targets[0].Revision != group.Revision ||
				json.Unmarshal(row.Provenance, &proof) != nil || len(proof) != 1 {
				rejected++
				continue
			}
			initial := intent.InitialProviderInputs[0]
			if initial.Kind != "provider_artist_search" || initial.OperationID != proof[0].RequestID ||
				initial.CacheKey != proof[0].CacheKey {
				rejected++
				continue
			}
			receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, row.RunID, proof[0])
			if err != nil || receipt.Kind != initial.Kind || !policy.EmptyInitialArtistPage(receipt.Payload) {
				rejected++
				continue
			}
			tags, err := MatchingCapturedTagSets(intent.CapturedMembers)
			if err != nil || len(tags) == 0 {
				rejected++
				continue
			}
			inputs[row.SourceID] = append(inputs[row.SourceID], RecoveryDiagnosticInput{
				Group: group, Intent: intent, Tags: tags, ConfigurationIdentity: row.Identity,
			})
		}
		// Read one catalogue slice per source, under the same snapshot as the
		// original searches. Never combine observations from different mirrors.
		for source, batch := range inputs {
			codes := make(map[string]bool)
			for _, input := range batch {
				addRecoveryISRCCodes(codes, input.Tags)
			}
			positions, _, err := recoveryISRCPositions(ctx, tx, source, codes)
			if err != nil {
				return err
			}
			fields, err := recoveryReleaseFields(ctx, tx, source, positions)
			if err != nil {
				return err
			}
			for _, input := range batch {
				input.Positions = positions
				input.ReleaseFields = fields
				visit(input)
			}
		}
		// Surface an aborted transaction even if its last receipt was rejected.
		var open bool
		return tx.NewRaw(`SELECT true`).Scan(ctx, &open)
	})
	return rejected, err
}

// Load each header once even when many album tracks share ISRC evidence.
func recoveryReleaseFields(
	ctx context.Context,
	tx bun.Tx,
	source uuid.UUID,
	positions []policy.ISRCPosition,
) (map[string]json.RawMessage, error) {
	if len(positions) == 0 {
		return nil, nil
	}
	ids := make(map[string]bool)
	for _, position := range positions {
		ids[position.ReleaseID] = true
	}
	var rows []struct {
		ProviderKey string
		Fields      json.RawMessage
	}
	if err := tx.NewRaw(`SELECT provider_key, fields FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key IN (?)`,
		source, bun.List(mapKeys(ids))).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read recovery ISRC release fields: %w", err)
	}
	fields := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		fields[row.ProviderKey] = row.Fields
	}
	return fields, nil
}

func addRecoveryISRCCodes(codes map[string]bool, tags []map[string][]string) {
	for _, fileTags := range tags {
		for _, code := range policy.RecoveryISRCCodes(fileTags) {
			codes[code] = true
		}
	}
}

func recoveryISRCPositions(
	ctx context.Context,
	tx bun.Tx,
	source uuid.UUID,
	codes map[string]bool,
) ([]policy.ISRCPosition, []MatchingCanonicalEntityRef, error) {
	refs := []MatchingCanonicalEntityRef{}
	if len(codes) == 0 {
		return nil, refs, nil
	}
	// Use the source's recording binding and winning track list, not the
	// global registry's original binding or tracks superseded by a refresh.
	var rows []struct {
		ReleaseID, RecordingID             string
		Medium, Position                   int
		Codes                              json.RawMessage
		RecordingRevision, ReleaseRevision int64
	}
	// Match the whitespace accepted by the policy's strings.TrimSpace.
	const codeWhitespace = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
	err := tx.NewRaw(`SELECT rel.provider_key AS release_id, rec.provider_key AS recording_id,
			t.medium, t.position, recording.fields->'isrcs' AS codes,
			recording.content_revision AS recording_revision, edition.content_revision AS release_revision
		FROM provider_source_entity recording
		JOIN provider_recording rec ON rec.provider_id=recording.provider_id AND rec.provider_key=recording.provider_key
		JOIN provider_source_release_track t ON t.recording_id=rec.id AND t.provider_id=rec.provider_id
			AND t.provider_source_id=recording.provider_source_id AND t.present
		JOIN provider_release rel ON rel.id=t.release_id AND rel.provider_id=t.provider_id
		JOIN provider_source_entity edition ON edition.provider_source_id=t.provider_source_id
			AND edition.provider_id=t.provider_id AND edition.entity_kind='release' AND edition.provider_key=rel.provider_key
			AND (edition.field_evidence->'__tracks'->>'authority')::integer=t.authority
			AND (edition.field_evidence->'__tracks'->>'fetch_order')::bigint=t.fetch_order
		WHERE recording.provider_source_id=? AND recording.entity_kind='recording'
			AND t.medium>=0 AND t.position>=0
			AND recording.content_revision>0 AND edition.content_revision>0
			AND recording.field_evidence->'isrcs' IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=rec.provider_id
				AND ((a.entity_kind='recording' AND a.old_mbid::text=rec.provider_key)
				  OR (a.entity_kind='release' AND a.old_mbid::text=rel.provider_key)))
			AND NOT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
				AND previous.provider_id=rel.provider_id AND previous.provider_key=rel.provider_key)
			AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(
				CASE WHEN jsonb_typeof(recording.fields->'isrcs')='array' THEN recording.fields->'isrcs' END
			) AS raw(code) WHERE upper(replace(btrim(raw.code, ?), '-', '')) IN (?))
		ORDER BY rel.provider_key,t.medium,t.position,rec.provider_key`,
		source, codeWhitespace, bun.List(mapKeys(codes))).Scan(ctx, &rows)
	if err != nil {
		return nil, nil, fmt.Errorf("read recovery ISRC positions: %w", err)
	}
	var positions []policy.ISRCPosition
	for _, row := range rows {
		if !validCanonicalID(row.ReleaseID) || !validCanonicalID(row.RecordingID) {
			continue
		}
		var rawCodes []json.RawMessage
		if err := json.Unmarshal(row.Codes, &rawCodes); err != nil {
			return nil, nil, fmt.Errorf("decode recovery ISRC positions: %w", err)
		}
		// SQL prefilters candidates; the policy still decides which codes are
		// valid (e.g. misplaced hyphens do not count as evidence).
		values := make([]string, 0, len(rawCodes))
		for _, raw := range rawCodes {
			var value string
			if json.Unmarshal(raw, &value) == nil {
				values = append(values, value)
			}
		}
		matchingCodes := policy.RecoveryISRCCodes(map[string][]string{"ISRC": values})
		matchingCodes = slices.DeleteFunc(matchingCodes, func(code string) bool { return !codes[code] })
		if len(matchingCodes) == 0 {
			continue
		}
		positions = append(positions, policy.ISRCPosition{
			ReleaseID: row.ReleaseID, RecordingID: row.RecordingID,
			Medium: row.Medium, Position: row.Position, Codes: matchingCodes,
		})
		refs = append(refs,
			MatchingCanonicalEntityRef{Kind: "recording", MBID: row.RecordingID, ContentRevision: row.RecordingRevision},
			MatchingCanonicalEntityRef{Kind: "release", MBID: row.ReleaseID, ContentRevision: row.ReleaseRevision},
		)
	}
	return positions, refs, nil
}
