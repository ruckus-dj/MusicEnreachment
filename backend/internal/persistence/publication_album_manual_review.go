package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// blocker under admission locks. A changed blocker gets a new dispatch, not a
// terminal outcome. A superseded or already dispatched grant is left alone.
func (repository *SetupManagerRepository) SettleAutomaticAlbumManualReview(ctx context.Context, expected PublicationAutoAlbumRequest, failure ScanPipelinePublicationManualFailure, classify AutomaticAlbumManualClassifier, client RiverInserter) (bool, error) {
	if !failure.valid() || failure.ReleaseID != expected.ReleaseID || len(expected.PositionWorkIDs(failure.PositionID)) == 0 ||
		expected.ApplyOperationID == uuid.Nil || expected.Delivery == uuid.Nil || classify == nil || client == nil {
		return false, ErrPublicationAdmissionConflict
	}
	settled := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		if err := lockFirstPublicationAdmissionReadGuards(ctx, tx, false, "settle automatic album manual review"); err != nil {
			return err
		}
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, expected.ApplyOperationID, expected.Delivery)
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
		wake := func() error {
			return enqueueAutomaticAlbumDispatcherWake(ctx, tx, PublicationAutoAlbumArgs{
				ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery,
			}, client)
		}
		live, err := readPublicationAutoAlbum(ctx, tx, row.ApplyOperationID, row.Delivery)
		if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
			return nil
		}
		if errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			return wake()
		}
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(live, &expected) {
			return wake()
		}
		var positionID uuid.UUID
		var current, active bool
		err = tx.NewRaw(`SELECT position.id,
			EXISTS (SELECT 1 FROM track_publication WHERE position_id=position.id AND epoch=?),
			EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=position.id AND epoch=?)
			FROM release_track position WHERE position.id=? AND position.release_id=? FOR UPDATE`,
			row.OutputEpoch, row.OutputEpoch, failure.PositionID, row.ReleaseID).Scan(ctx, &positionID, &current, &active)
		if errors.Is(err, sql.ErrNoRows) {
			return wake()
		}
		if err != nil {
			return err
		}
		if current || active {
			return wake()
		}
		var snapshot *LibraryFirstPublicationContext
		if err := readLibraryFirstPublicationContextTx(ctx, tx, row.ReleaseID, positionID, &snapshot); err != nil {
			return err
		}
		if snapshot.Library.Current != nil || snapshot.Library.ActiveAttempt != nil || snapshot.Library.ActiveEpoch != row.OutputEpoch {
			return wake()
		}
		var settings []AppSetting
		if err := tx.NewSelect().Model(&settings).Scan(ctx); err != nil {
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
			return wake()
		}
		if _, err := tx.NewRaw(`WITH demand AS (
			DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?
			RETURNING apply_operation_id,release_id
		), settled AS (
			UPDATE scan_pipeline_album album SET completed_at=clock_timestamp(),failed=false,
				manual_failure_reason=?,manual_failure_release_id=demand.release_id,manual_failure_position_id=?
			FROM demand WHERE album.apply_operation_id=demand.apply_operation_id AND album.completed_at IS NULL
			RETURNING 1
		)
		SELECT pg_notify(?, '') WHERE EXISTS (SELECT 1 FROM settled)`,
			row.ApplyOperationID, row.Delivery, reason, positionID, PipelineChangeChannel).Exec(ctx); err != nil {
			return fmt.Errorf("settle automatic album manual review: %w", err)
		}
		settled = true
		return nil
	})
	return settled, err
}
