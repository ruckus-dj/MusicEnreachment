package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type publicationManualConfirmation struct {
	Kind              string
	RequestID         uuid.UUID
	ReleaseID         uuid.UUID
	ProviderID        uuid.UUID
	ProviderReleaseID uuid.UUID
	Epoch             uuid.UUID
	Sources           []MatchingConfirmedSource
}

// requestManualAutoAlbumPublication is called only after persisting a fresh
// confirmation receipt. No evaluation or incoming group has to survive it.
func (repository *IncomingMatchCandidateRepository) requestManualAutoAlbumPublication(
	ctx context.Context, tx bun.Tx, confirmation publicationManualConfirmation,
) error {
	if repository.riverInserter == nil || len(confirmation.Sources) == 0 {
		return nil
	}
	var enabled bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM app_setting
		WHERE setting_name='publication_auto_complete_albums' AND setting_value='true')`).Scan(ctx, &enabled); err != nil || !enabled {
		return err
	}

	byPosition := make(map[uuid.UUID]*PublicationAutoAlbumPosition)
	for _, confirmed := range confirmation.Sources {
		if _, seen := byPosition[confirmed.PositionID]; !seen {
			byPosition[confirmed.PositionID] = nil
		}
		var sources []struct {
			PublicationAutoAlbumSource `bun:",extend"`
			ProviderTrackID            uuid.UUID `bun:"provider_track_id"`
		}
		if err := tx.NewRaw(`SELECT work.id AS work_id, work.current_location_id AS location_id,
				link.media_variant_id, link.id AS track_source_id, track_binding.provider_track_id
			FROM release_track position
			JOIN provider_local_track track_binding ON track_binding.local_track_id=position.track_id AND track_binding.provider_id=?
			JOIN provider_release_track provider_track ON provider_track.id=track_binding.provider_track_id
				AND provider_track.provider_id=track_binding.provider_id AND provider_track.release_id=?
			JOIN track_source link ON link.track_id=position.track_id
			JOIN source_work_variant_identity identity ON identity.media_variant_id=link.media_variant_id
			JOIN source_analysis_work work ON work.id=identity.work_id
			WHERE position.id=? AND position.release_id=? AND link.id=? AND link.media_variant_id=?
				AND link.decision_method='manual' AND work.current_location_id IS NOT NULL AND work.invalidated_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=position.id AND p.epoch=?)
			ORDER BY work.id`,
			confirmation.ProviderID, confirmation.ProviderReleaseID, confirmed.PositionID, confirmation.ReleaseID, confirmed.TrackSourceID,
			confirmed.MediaVariantID, confirmation.Epoch).Scan(ctx, &sources); err != nil {
			return fmt.Errorf("read confirmed sources for automatic first publication: %w", err)
		}
		if len(sources) == 0 {
			continue
		}
		position := byPosition[confirmed.PositionID]
		if position == nil {
			position = &PublicationAutoAlbumPosition{
				PositionID: confirmed.PositionID, ProviderTrackID: sources[0].ProviderTrackID,
				ProviderEdition: &publicationAutoProviderEdition{
					ProviderID: confirmation.ProviderID, ReleaseID: confirmation.ProviderReleaseID,
				},
			}
			byPosition[confirmed.PositionID] = position
		}
		for _, source := range sources {
			if slices.Contains(position.Sources, source.PublicationAutoAlbumSource) {
				continue
			}
			position.Sources = append(position.Sources, source.PublicationAutoAlbumSource)
			position.WorkIDs = append(position.WorkIDs, source.WorkID)
		}
	}
	id := uuid.New()
	outcome := &automaticAlbumPrerequisiteRow{ApplyOperationID: id, OutputEpoch: confirmation.Epoch, ReleaseID: confirmation.ReleaseID}
	scope := make([]PublicationAutoAlbumPosition, 0, len(byPosition))
	for positionID, position := range byPosition {
		if position != nil {
			scope = append(scope, *position)
			continue
		}
		var unpublished bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM release_track position WHERE position.id=? AND position.release_id=?
			AND NOT EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=position.id AND p.epoch=?)
		)`, positionID, confirmation.ReleaseID, confirmation.Epoch).Scan(ctx, &unpublished); err != nil {
			return fmt.Errorf("check confirmed position without a usable publication source: %w", err)
		}
		if unpublished {
			if err := recordAutomaticPositionOutcome(ctx, tx, outcome, positionID, automaticPositionBlocked,
				string(ScanPipelineAutomaticAlbumManualSourceRequired), nil); err != nil {
				return err
			}
		}
	}
	if len(scope) == 0 {
		return nil
	}
	slices.SortFunc(scope, func(a, b PublicationAutoAlbumPosition) int {
		return slices.Compare(a.PositionID[:], b.PositionID[:])
	})
	payload, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("encode automatic first publication scope: %w", err)
	}
	var manualReceipt, localReceipt *uuid.UUID
	switch confirmation.Kind {
	case MatchingReceiptKindManual:
		manualReceipt = &confirmation.RequestID
	case MatchingReceiptKindLocal:
		localReceipt = &confirmation.RequestID
	default:
		return errors.New("unknown matching confirmation kind")
	}
	delivery := uuid.New()
	insert, err := tx.NewRaw(`INSERT INTO publication_automatic_album
		(apply_operation_id,album_delivery,output_epoch,release_id,scope,manual_receipt_request_id,local_receipt_request_id)
		SELECT ?,?,namespace.output_epoch,?,?::jsonb,?,?
		FROM publication_namespace_state namespace WHERE `+automaticAlbumRequestEpochSQL+`
			AND (EXISTS (SELECT 1 FROM manual_matching_receipt
				WHERE request_id=? AND local_release_id=? AND retired_by_operation_id IS NULL)
			OR EXISTS (SELECT 1 FROM local_matching_receipt
				WHERE request_id=? AND response->>'local_release_id'=?))`,
		id, delivery, confirmation.ReleaseID, string(payload), manualReceipt, localReceipt, confirmation.Epoch,
		manualReceipt, confirmation.ReleaseID, localReceipt, confirmation.ReleaseID.String()).Exec(ctx)
	if created, err := automaticAlbumRequestCreated(insert, err); err != nil || !created {
		return err
	}
	job, err := repository.riverInserter.InsertTx(ctx, tx.Tx, PublicationAutoAlbumArgs{
		ApplyOperationID: id, Delivery: delivery,
	}, &river.InsertOpts{Queue: PublicationAutoAlbumQueue})
	if err != nil {
		return fmt.Errorf("enqueue confirmation's automatic first publication: %w", err)
	}
	return recordScanPipelineAlbum(ctx, tx, id, job.Job.ID)
}

func validatePublicationManualEdition(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, position PublicationAutoAlbumPosition) error {
	edition := position.ProviderEdition
	if edition == nil {
		return ErrPublicationAdmissionConflict
	}
	var bound bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider_local_release binding
		JOIN release_track position ON position.release_id=binding.local_release_id AND position.id=?
		JOIN provider_local_track track_binding ON track_binding.provider_id=binding.provider_id
			AND track_binding.local_track_id=position.track_id AND track_binding.provider_track_id=?
		JOIN provider_release_track provider_track ON provider_track.id=track_binding.provider_track_id
			AND provider_track.provider_id=binding.provider_id AND provider_track.release_id=binding.provider_release_id
		WHERE binding.local_release_id=? AND binding.provider_id=? AND binding.provider_release_id=?
	)`, position.PositionID, position.ProviderTrackID, releaseID, edition.ProviderID, edition.ReleaseID).Scan(ctx, &bound); err != nil {
		return fmt.Errorf("revalidate confirmed publication edition: %w", err)
	}
	if !bound {
		return ErrAutomaticAlbumPositionSuperseded
	}
	return nil
}

func readPublicationManualAutoAlbum(ctx context.Context, db bun.IDB, id, delivery uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	var row struct {
		PublicationAutoAlbumRequest `bun:",extend"`
		NeedsRefresh                bool `bun:"needs_refresh"`
	}
	query := `SELECT album.apply_operation_id,album.album_delivery,album.output_epoch,album.release_id,album.scope,
			COALESCE(album.manual_receipt_request_id,album.local_receipt_request_id) AS confirmation_id,
			CASE WHEN album.manual_receipt_request_id IS NOT NULL THEN 'manual' ELSE 'local' END AS confirmation_kind,
			grouping.needs_refresh
		FROM publication_automatic_album album
		JOIN publication_namespace_state namespace ON namespace.singleton AND namespace.output_epoch=album.output_epoch
		JOIN incoming_grouping_state grouping ON grouping.singleton
		LEFT JOIN manual_matching_receipt manual ON manual.request_id=album.manual_receipt_request_id
			AND manual.local_release_id=album.release_id AND manual.retired_by_operation_id IS NULL
		LEFT JOIN local_matching_receipt local ON local.request_id=album.local_receipt_request_id
			AND local.response->>'local_release_id'=album.release_id::text
		WHERE album.apply_operation_id=? AND album.album_delivery=?
			AND (manual.request_id IS NOT NULL OR local.request_id IS NOT NULL)
			AND EXISTS (SELECT 1 FROM app_setting WHERE setting_name='publication_auto_complete_albums' AND setting_value='true')`
	if err := db.NewRaw(query, id, delivery).Scan(ctx, &row); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read confirmation's automatic first publication request: %w", err)
	}
	if row.NeedsRefresh {
		return nil, ErrMatchingTargetNeedsRefresh
	}
	return &row.PublicationAutoAlbumRequest, nil
}
