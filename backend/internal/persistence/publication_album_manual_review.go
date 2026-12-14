package persistence

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type ScanPipelinePublicationManualReason string

const (
	ScanPipelineAutomaticAlbumManualSourceRequired ScanPipelinePublicationManualReason = "automatic_album_manual_source_required"
	ScanPipelineAutomaticAlbumManualLyricsRequired ScanPipelinePublicationManualReason = "automatic_album_manual_lyrics_required"
)

type ScanPipelinePublicationManualFailure struct {
	Reason     ScanPipelinePublicationManualReason `json:"reason"`
	ReleaseID  uuid.UUID                           `json:"release_id"`
	PositionID uuid.UUID                           `json:"position_id"`
}

func (failure ScanPipelinePublicationManualFailure) valid() bool {
	return failure.ReleaseID != uuid.Nil && failure.PositionID != uuid.Nil && failure.Reason.valid()
}

func (reason ScanPipelinePublicationManualReason) valid() bool {
	return reason == ScanPipelineAutomaticAlbumManualSourceRequired || reason == ScanPipelineAutomaticAlbumManualLyricsRequired
}

// AutomaticAlbumManualClassifier reads no provider data and makes no writes.
type AutomaticAlbumManualClassifier func(*LibraryFirstPublicationContext, map[string]string) (ScanPipelinePublicationManualReason, error)

// SettleAutomaticAlbumManualReview verifies the exact live grant and manual
// blocker from a consistent snapshot. A changed blocker gets a new dispatch, not a
// terminal outcome. A superseded or already dispatched grant is left alone.
func (repository *SetupManagerRepository) SettleAutomaticAlbumManualReview(ctx context.Context, expected PublicationAutoAlbumRequest, failure ScanPipelinePublicationManualFailure, classify AutomaticAlbumManualClassifier, client RiverInserter) (bool, error) {
	if !failure.valid() || failure.ReleaseID != expected.ReleaseID || len(expected.PositionWorkIDs(failure.PositionID)) == 0 ||
		expected.ApplyOperationID == uuid.Nil || expected.Delivery == uuid.Nil || classify == nil || client == nil {
		return false, ErrPublicationAdmissionConflict
	}
	settled := false
	var dispatch func(context.Context, bun.Tx) error
	err := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, expected.ApplyOperationID, expected.Delivery)
		if err != nil || row == nil {
			return err
		}
		for _, position := range scope {
			if position.Prerequisites != nil && !position.consumedCurrent() {
				return nil
			}
		}
		target := automaticAlbumLyricsDemandAt(scope, failure.PositionID)
		if target == nil || target.consumedCurrent() {
			return nil
		}
		wake := func(ctx context.Context, tx bun.Tx) error {
			return enqueueAutomaticAlbumDispatcherWake(ctx, tx, PublicationAutoAlbumArgs{
				ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery,
			}, client)
		}
		live, err := readPublicationAutoAlbum(ctx, automaticAlbumReadSnapshot{tx}, row.ApplyOperationID, row.Delivery)
		if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
			return nil
		}
		if errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			dispatch = wake
			return nil
		}
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(live, &expected) {
			dispatch = wake
			return nil
		}
		positionID := failure.PositionID
		var snapshot *LibraryFirstPublicationContext
		err = readAutomaticAlbumManualPosition(ctx, tx, row, positionID, &snapshot)
		if errors.Is(err, ErrPublicationPositionNotFound) {
			dispatch = wake
			return nil
		}
		if err != nil {
			return err
		}
		if snapshot == nil {
			dispatch = wake
			return nil
		}
		var settings []AppSetting
		if err := tx.NewSelect().Model(&settings).Order("setting_name").Scan(ctx); err != nil {
			return err
		}
		values := make(map[string]string, len(settings))
		for _, setting := range settings {
			values[setting.Name] = setting.Value
		}
		reason, err := classify(snapshot, values)
		if err != nil {
			return err
		}
		if reason != "" && !reason.valid() {
			return ErrPublicationAdmissionConflict
		}
		if reason != failure.Reason {
			dispatch = wake
			return nil
		}
		dispatch = func(ctx context.Context, tx bun.Tx) error {
			latestGrant, err := readPublicationAutoAlbum(ctx, automaticAlbumReadSnapshot{tx}, row.ApplyOperationID, row.Delivery)
			if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
				return nil
			}
			if errors.Is(err, ErrMatchingTargetNeedsRefresh) {
				return wake(ctx, tx)
			}
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(latestGrant, &expected) {
				return wake(ctx, tx)
			}
			_, liveScope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, row.ApplyOperationID, row.Delivery)
			if err != nil {
				return err
			}
			liveTarget := automaticAlbumLyricsDemandAt(liveScope, positionID)
			if liveTarget == nil || liveTarget.consumedCurrent() {
				return nil
			}
			for _, position := range liveScope {
				if position.Prerequisites != nil && !position.consumedCurrent() {
					return nil
				}
			}
			var latest *LibraryFirstPublicationContext
			err = readAutomaticAlbumManualPosition(ctx, tx, row, positionID, &latest)
			if errors.Is(err, ErrPublicationPositionNotFound) {
				return wake(ctx, tx)
			}
			if err != nil {
				return err
			}
			var latestSettings []AppSetting
			if err := tx.NewSelect().Model(&latestSettings).Order("setting_name").Scan(ctx); err != nil {
				return err
			}
			if !reflect.DeepEqual(latest, snapshot) || !reflect.DeepEqual(latestSettings, settings) {
				return wake(ctx, tx)
			}
			if err := insertBlockedAutomaticAlbumDispatchPosition(ctx, tx, row, positionID, nil); err != nil {
				return err
			}
			if err := recordAutomaticPositionOutcome(ctx, tx, row, positionID, automaticPositionBlocked, string(reason), nil); err != nil {
				return err
			}
			liveTarget.Prerequisites = &automaticAlbumPrerequisites{CurrentData: true, Done: true}
			for _, position := range liveScope {
				if !position.consumedCurrent() {
					settled = true
					return wake(ctx, tx)
				}
			}
			if err := finishAutomaticAlbumDispatchPositions(ctx, tx, row, liveScope); err != nil {
				return err
			}
			settled = true
			return nil
		}
		return nil
	})
	if err == nil && dispatch != nil {
		err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, dispatch)
	}
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return false, nil
	}
	return settled, err
}

func readAutomaticAlbumManualPosition(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, snapshot **LibraryFirstPublicationContext) error {
	var busy bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_publication WHERE position_id=? AND epoch=?)
		OR EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=? AND epoch=?)`,
		positionID, row.OutputEpoch, positionID, row.OutputEpoch).Scan(ctx, &busy); err != nil {
		return err
	}
	if busy {
		return nil
	}
	if err := readLibraryFirstPublicationContextTx(ctx, tx, row.ReleaseID, positionID, snapshot); err != nil {
		return err
	}
	if (*snapshot).Library.Current != nil || (*snapshot).Library.ActiveAttempt != nil || (*snapshot).Library.ActiveEpoch != row.OutputEpoch {
		*snapshot = nil
	}
	return nil
}

func insertBlockedAutomaticAlbumDispatchPosition(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, lyrics *automaticFirstLyricsLookup) error {
	var lookup automaticFirstLyricsLookup
	if lyrics != nil {
		lookup = *lyrics
	}
	failed := lyrics != nil
	result, err := tx.NewRaw(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,position_id,album_delivery,done,failed)
		SELECT d.apply_operation_id,d.position_id,d.album_delivery,true,?
		FROM (VALUES (?::uuid,?::uuid,?::uuid)) d(apply_operation_id,album_delivery,position_id)
		JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
		WHERE album.release_id=? AND album.output_epoch=? AND `+automaticAlbumDispatchPositionAvailableSQL+`
			AND NOT EXISTS (SELECT 1 FROM track_publication WHERE position_id=d.position_id AND epoch=album.output_epoch)
			AND NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=d.position_id AND epoch=album.output_epoch)
			AND (NOT ? OR (
				NOT EXISTS (SELECT 1 FROM publication_first_lyrics_result WHERE position_id=d.position_id)
				AND EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand lookup
					WHERE lookup.apply_operation_id=d.apply_operation_id AND lookup.album_delivery=d.album_delivery
					AND lookup.position_id=d.position_id AND lookup.lookup_key=? AND lookup.exhausted
					AND COALESCE(lookup.job_id,0)=? AND COALESCE(lookup.job_delivery,?::uuid)=?::uuid)
			))
		ON CONFLICT (apply_operation_id,position_id) DO NOTHING`,
		failed, row.ApplyOperationID, row.Delivery, positionID, row.ReleaseID, row.OutputEpoch, failed,
		lookup.Key, lookup.JobID, uuid.Nil, lookup.JobDelivery).Exec(ctx)
	return checkAutomaticAlbumDispatchWrite(result, err, "record blocked automatic album position")
}

func finishAutomaticAlbumDispatchPositions(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	_, allDone, failed := classifyCurrentAutomaticAlbumPositions(scope)
	if !allDone {
		return nil
	}
	// No scan attribution row is required (for example, on a manual grant).
	// Check deletion of the exact parent independently from that optional update.
	result, err := tx.NewRaw(`DELETE FROM publication_automatic_album album
		WHERE apply_operation_id=? AND album_delivery=? AND output_epoch=? AND release_id=?
		AND NOT EXISTS (
			SELECT 1 FROM jsonb_array_elements(album.scope) slot
			WHERE NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id=(slot->>'position_id')::uuid AND p.done)
		)`, row.ApplyOperationID, row.Delivery, row.OutputEpoch, row.ReleaseID).Exec(ctx)
	if err := checkAutomaticAlbumDispatchWrite(result, err, "close automatic album dispatch grant"); err != nil {
		return err
	}
	_, err = tx.NewRaw(`WITH outcomes AS (
		SELECT reason,release_id,position_id FROM automatic_publication_outcome
		WHERE apply_operation_id=? AND output_epoch=? AND release_id=? AND state='blocked'
	), manual AS (
		SELECT * FROM outcomes WHERE NOT ? AND reason IN (?,?) ORDER BY position_id LIMIT 1
	), lyrics AS (
		SELECT release_id FROM outcomes WHERE ? AND reason=? LIMIT 1
	) UPDATE scan_pipeline_album SET completed_at=clock_timestamp(),failed=?,
		manual_failure_reason=(SELECT reason FROM manual),
		manual_failure_release_id=(SELECT release_id FROM manual),
		manual_failure_position_id=(SELECT position_id FROM manual),
		lyrics_failure_release_id=(SELECT release_id FROM lyrics)
	WHERE apply_operation_id=? AND completed_at IS NULL`, row.ApplyOperationID, row.OutputEpoch, row.ReleaseID,
		failed, ScanPipelineAutomaticAlbumManualSourceRequired, ScanPipelineAutomaticAlbumManualLyricsRequired,
		failed, ScanPipelineAutomaticAlbumLyricsUnavailable, failed, row.ApplyOperationID).Exec(ctx)
	return err
}
