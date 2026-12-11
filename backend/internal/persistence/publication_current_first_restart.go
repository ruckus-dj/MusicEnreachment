package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func requeueCurrentFirstLyrics(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, op *Operation, guard PublicationDeliveryGuard, client RiverInserter) error {
	return requeueCurrentFirstDelivery(ctx, tx, attempt, op, guard, client,
		publication.AssetsArgs{OperationID: attempt.OperationID}, nil, true)
}

// RestartExplicitFirstCandidate is called only after the installer proves that
// the exact stale candidate is still private. An already installed file must
// instead retain its receipt and use interruption recovery.
func (repository *SetupManagerRepository) RestartExplicitFirstCandidate(ctx context.Context, guard PublicationDeliveryGuard, digest string, client RiverInserter) (bool, error) {
	restarted := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		attempt, op, _, live, err := lockAndValidatePublicationDeliveryWithEpoch(ctx, tx, guard, "restart explicit first publication", true)
		if err != nil || !live {
			return err
		}
		if attempt.Phase != "preparing" || attempt.CurrentFirstScope == nil || attempt.CurrentFirstScope.ExplicitReleaseID == ([16]byte{}) ||
			attempt.PreparedCandidate == nil || attempt.PreparedCandidate.InputsDigest != digest {
			return nil
		}
		current, err := loadCurrentFirstPlan(ctx, tx, attempt, guard)
		switch {
		case errors.Is(err, ErrCurrentFirstPublicationLyricsNeedPreparation):
			err = requeueCurrentFirstLyrics(ctx, tx, attempt, op, guard, client)
		case err != nil:
			return err
		case current == nil || sameCurrentFirstPlan(attempt.CurrentFirstStart, current):
			return nil
		default:
			err = requeueCurrentFirstDelivery(ctx, tx, attempt, op, guard, client,
				publication.TrackArgs{OperationID: attempt.OperationID}, publication.TrackInsertOpts(publication.PreparationQueue), false)
		}
		restarted = err == nil
		return err
	})
	return restarted, err
}

func requeueCurrentFirstDelivery(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, op *Operation, guard PublicationDeliveryGuard, client RiverInserter, args river.JobArgs, opts *river.InsertOpts, clearLyrics bool) error {
	if client == nil || op.State != "running" || op.Stage != "preparing" {
		return ErrPublicationAdmissionConflict
	}
	var hold PublicationSourceHold
	if err := tx.NewSelect().Model(&hold).Where("operation_id=? AND application_attempt=? AND river_job_id=?",
		attempt.OperationID, guard.ApplicationAttempt, guard.RiverJobID).For("UPDATE").Scan(ctx); err != nil {
		return fmt.Errorf("restart explicit first publication: read source hold: %w", err)
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return fmt.Errorf("restart explicit first publication: insert successor: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
		return errors.New("restart explicit first publication: successor is unavailable")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_execution_claim WHERE operation_id=?`, attempt.OperationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold WHERE operation_id=?`, attempt.OperationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE operation SET river_job_id=?,state='queued',stage='queued',updated_at=now() WHERE id=?`,
		inserted.Job.ID, attempt.OperationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE track_publication_attempt SET phase='queued',current_first_start=NULL,prepared_candidate=NULL,
		prepared_lyrics=CASE WHEN ? THEN NULL ELSE prepared_lyrics END WHERE operation_id=?`, clearLyrics, attempt.OperationID); err != nil {
		return err
	}
	hold.RiverJobID = inserted.Job.ID
	if _, err := tx.NewInsert().Model(&hold).Exec(ctx); err != nil {
		return fmt.Errorf("restart explicit first publication: transfer source hold: %w", err)
	}
	return nil
}
