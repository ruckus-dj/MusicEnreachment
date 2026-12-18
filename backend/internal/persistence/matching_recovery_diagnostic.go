package persistence

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ReadEmptyArtistSearches visits only current automatic targets parked on an
// empty initial search. Neither an absent receipt nor an empty catalogue is
// evidence of a successful empty search.
func ReadEmptyArtistSearches(
	ctx context.Context,
	db *bun.DB,
	visit func(IncomingGroupingGroup, MatchingAcquisitionIntent),
) (rejected int, err error) {
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	err = db.RunInTx(ctx, options, func(ctx context.Context, tx bun.Tx) error {
		var rows []struct {
			RunID      uuid.UUID
			GroupID    uuid.UUID
			Intent     json.RawMessage
			Provenance json.RawMessage
		}
		err := tx.NewRaw(`SELECT run.id AS run_id, target.group_id, acquisition.intent,
				phase.response_provenance AS provenance
			FROM matching_run run
			JOIN matching_run_target target ON target.run_id=run.id
			JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
				AND generation.current_run_id=run.id AND generation.high_water=target.target_generation
			JOIN incoming_group g ON g.id=target.group_id AND g.revision=target.captured_group_revision
			JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
			JOIN matching_acquisition_phase phase ON phase.run_id=run.id AND phase.revision=acquisition.revision
			JOIN provider_source source ON source.id=run.provider_source_id
				AND source.configuration_identity=run.provider_configuration_identity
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
			visit(group, intent)
		}
		// Surface an aborted transaction even if its last receipt was rejected.
		var open bool
		return tx.NewRaw(`SELECT true`).Scan(ctx, &open)
	})
	return rejected, err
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
