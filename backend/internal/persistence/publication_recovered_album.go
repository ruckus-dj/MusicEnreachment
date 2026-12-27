package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// Recovery keeps the original operation and scan lineage, but a fresh delivery
// owns only the accepted MusicBrainz sources. No manual receipt is created.
func requestRecoveredAlbum(ctx context.Context, tx bun.Tx, client RiverInserter, incumbent matchingLocalRecheckSnapshot,
	transfer MatchingLocalRecheckTransferResult, decision MatchingLayoutDecision, sourceID, epoch uuid.UUID, generation int64,
) error {
	var enabled bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM app_setting WHERE setting_name='publication_auto_complete_albums'
		AND setting_value='true' FOR SHARE)`).Scan(ctx, &enabled); err != nil || !enabled {
		return err
	}
	apply := incumbent.ApplyDecision
	operation := incumbent.LocalApplyOperationID
	bySource := make(map[uuid.UUID]MatchingLocalRecheckTransferAssociation)
	for _, link := range transfer.Associations {
		bySource[link.TrackSourceID] = link
	}
	var scope []PublicationAutoAlbumPosition
	byPosition := make(map[uuid.UUID]int)
	var release uuid.UUID
	for _, source := range incumbent.Sources {
		link, ok := bySource[source.TrackSourceID]
		if !ok {
			return ErrIncomingMatchConflict
		}
		binding := link.DestinationBinding
		if release != uuid.Nil && release != binding.LocalReleaseID {
			return ErrIncomingMatchConflict
		}
		release = binding.LocalReleaseID
		i, exists := byPosition[link.DestinationReleaseTrackID]
		if !exists {
			i = len(scope)
			byPosition[link.DestinationReleaseTrackID] = i
			scope = append(scope, PublicationAutoAlbumPosition{
				PositionID: link.DestinationReleaseTrackID, ProviderTrackID: binding.ProviderTrackID,
				ProviderEdition: &publicationAutoProviderEdition{
					ProviderID: binding.ProviderID, SourceID: sourceID, ReleaseID: binding.ProviderReleaseID,
					Threshold: decision.PairThreshold, Medium: binding.Medium, Position: binding.Position,
				},
			})
		}
		position := &scope[i]
		position.WorkIDs = append(position.WorkIDs, source.WorkID)
		position.Sources = append(position.Sources, PublicationAutoAlbumSource{
			WorkID: source.WorkID, LocationID: source.SourceLocationID, MediaVariantID: source.MediaVariantID,
			TrackSourceID: link.DestinationTrackSourceID,
		})
	}
	if client == nil || len(scope) == 0 {
		return ErrIncomingMatchConflict
	}
	for i := range scope {
		slices.SortFunc(scope[i].WorkIDs, compareMatchingUUIDs)
	}
	payload, err := json.Marshal(scope)
	if err != nil {
		return err
	}
	snapshot, err := json.Marshal(apply)
	if err != nil {
		return err
	}
	delivery := uuid.New()
	result, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
		SELECT op.id,?,namespace.output_epoch,?,?::jsonb,op.input_snapshot || jsonb_build_object(
			'recovered_musicbrainz',true,'group_revision',g.revision,'authority_revision',COALESCE(a.revision,0),
			'high_water',m.high_water,'generation',m.requested_generation,'receipt',m.catalog_apply_receipt)
		FROM publication_namespace_state namespace JOIN incoming_group g ON g.id=? AND NOT g.manual
		JOIN incoming_matching_generation m ON m.group_id=g.id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		JOIN operation op ON op.id=? AND op.kind='matching_evaluation_v1' AND op.state='succeeded' AND op.stage='local_fallback_applied'
		WHERE `+automaticAlbumRequestEpochSQL+` AND COALESCE(a.mode,'automatic')='automatic'
			AND op.input_snapshot=?::jsonb AND m.current_run_id=?
			AND m.catalog_apply_receipt->>'operation_id'=op.id::text
			AND m.catalog_apply_receipt->'generation'=op.input_snapshot->'observed_request_generation'
			AND m.requested_generation=? AND m.requested_generation=m.reconciled_generation FOR SHARE OF g,m,op`,
		delivery, release, string(payload), apply.GroupID, operation, epoch, string(snapshot), apply.OutageRunID, generation).Exec(ctx)
	if created, err := automaticAlbumRequestCreated(result, err); err != nil {
		return err
	} else if !created {
		return fmt.Errorf("recovered album lost its matching generation: %w", ErrIncomingMatchConflict)
	}
	job, err := client.InsertTx(ctx, tx.Tx, PublicationAutoAlbumArgs{ApplyOperationID: operation, Delivery: delivery}, &river.InsertOpts{Queue: PublicationAutoAlbumQueue})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO scan_pipeline_album(apply_operation_id,job_id)
		SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT (apply_operation_id) DO UPDATE SET job_id=excluded.job_id,completed_at=NULL,failed=false,
			artwork_failure_reason=NULL,artwork_failure_release_id=NULL,lyrics_failure_release_id=NULL,
			manual_failure_reason=NULL,manual_failure_release_id=NULL,manual_failure_position_id=NULL`, operation, job.Job.ID, operation)
	return err
}

const recoveredAlbumCurrentSQL = `EXISTS (
	SELECT FROM operation op JOIN incoming_group g ON g.id::text=op.input_snapshot->>'group_id'
	JOIN incoming_matching_generation m ON m.group_id=g.id
	LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
	WHERE op.id=album.apply_operation_id AND op.kind='matching_evaluation_v1' AND op.state='succeeded'
		AND op.stage='local_fallback_applied' AND album.local_layout @> op.input_snapshot
		AND NOT g.manual AND g.revision=album.local_layout->>'group_revision'
		AND COALESCE(a.mode,'automatic')='automatic' AND to_jsonb(COALESCE(a.revision,0))=album.local_layout->'authority_revision'
		AND m.current_run_id::text=album.local_layout->>'outage_run_id'
		AND m.catalog_apply_receipt=album.local_layout->'receipt'
		AND m.catalog_apply_receipt->>'operation_id'=op.id::text
		AND m.catalog_apply_receipt->'generation'=op.input_snapshot->'observed_request_generation'
		AND to_jsonb(m.requested_generation)=album.local_layout->'generation' AND m.requested_generation=m.reconciled_generation
		AND to_jsonb(m.high_water)=album.local_layout->'high_water'
)`
