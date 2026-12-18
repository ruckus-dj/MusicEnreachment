package persistence

import (
	"context"
	"database/sql"
	"encoding/json"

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
	present := make(map[string]bool)
	artists := make(map[string]bool)
	for i := range snapshot.ProjectionEntities {
		entity := &snapshot.ProjectionEntities[i]
		if entity.Kind == "artist" && entity.Name != "" {
			artists[entity.ProviderKey] = true
		}
		if entity.Kind != "recording" || !matchingDirectRecordingMarker(entity.FieldEvidence) {
			continue
		}
		// Fresh normalized lookups are not merged database rows. There is no
		// persisted fetch order to validate, and we must not invent one.
		if snapshot.CanonicalDependencies == nil {
			present[entity.ProviderKey] = entity.Authority == 3 && entity.Name != ""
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
			present[entity.ProviderKey] = true
		}
	}
	for _, id := range required {
		if !present[id] {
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
	applyCanonicalMatchingTrackProjections(snapshot.Releases, snapshot.ProjectionEntities)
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
			if err != nil || receipt.Kind != initial.Kind || !emptyInitialArtistPage(receipt.Payload) {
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
			positions, err := recoveryISRCPositions(ctx, tx, source, batch)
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
		return nil, err
	}
	fields := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		fields[row.ProviderKey] = row.Fields
	}
	return fields, nil
}

func recoveryISRCPositions(
	ctx context.Context,
	tx bun.Tx,
	source uuid.UUID,
	batch []RecoveryDiagnosticInput,
) ([]policy.ISRCPosition, error) {
	codes := make(map[string]bool)
	for _, input := range batch {
		for _, tags := range input.Tags {
			for _, code := range policy.RecoveryISRCCodes(tags) {
				codes[code] = true
			}
		}
	}
	if len(codes) == 0 {
		return nil, nil
	}
	// Use the source's recording binding and winning track list, not the
	// global registry's original binding or tracks superseded by a refresh.
	var positions []policy.ISRCPosition
	err := tx.NewRaw(`SELECT rel.provider_key AS release_id, rec.provider_key AS recording_id,
			t.medium, t.position, recording.fields->'isrcs' AS codes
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
			AND recording.content_revision IS NOT NULL AND edition.content_revision IS NOT NULL
			AND recording.field_evidence->'isrcs' IS NOT NULL
			AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(
				CASE WHEN jsonb_typeof(recording.fields->'isrcs')='array' THEN recording.fields->'isrcs' END
			) AS raw(code) WHERE upper(replace(trim(raw.code), '-', '')) IN (?))`,
		source, bun.List(mapKeys(codes))).Scan(ctx, &positions)
	return positions, err
}

func emptyInitialArtistPage(payload json.RawMessage) bool {
	var page struct {
		Artists []json.RawMessage `json:"artists"`
		Count   *int              `json:"count"`
		Offset  *int              `json:"offset"`
	}
	return json.Unmarshal(payload, &page) == nil && page.Artists != nil && len(page.Artists) == 0 &&
		page.Count != nil && *page.Count == 0 && page.Offset != nil && *page.Offset == 0
}
