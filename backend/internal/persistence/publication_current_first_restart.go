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

// RestartProjectedPublicationCandidate returns a verified private candidate
// to preparation without changing its admitted destination or source.
func (repository *SetupManagerRepository) RestartProjectedPublicationCandidate(ctx context.Context, guard PublicationDeliveryGuard, digest string, client RiverInserter) (bool, error) {
	restarted := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, op, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "restart projected publication")
		if err != nil || !live {
			return err
		}
		if attempt.Phase != "preparing" || attempt.ExecutionStart == nil || attempt.ExecutionStart.NativeResult != nil ||
			attempt.PreparedCandidate == nil || attempt.PreparedCandidate.InputsDigest != digest ||
			!publicationPreparedCandidateInput(attempt, attempt.ExecutionStart.Inputs) {
			return nil
		}
		err = requeueCurrentFirstDelivery(ctx, tx, attempt, op, guard, client,
			publication.TrackArgs{OperationID: attempt.OperationID}, publication.TrackInsertOpts(publication.PreparationQueue), false)
		restarted = err == nil
		return err
	})
	return restarted && err == nil, err
}

// RestartCurrentFirstCandidate is called only after the installer proves that
// the exact stale candidate is still private. An already installed file must
// instead retain its receipt and use interruption recovery.
func (repository *SetupManagerRepository) RestartCurrentFirstCandidate(ctx context.Context, guard PublicationDeliveryGuard, digest string, client RiverInserter) (bool, error) {
	restarted := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		attempt, op, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "restart current first publication")
		if err != nil || !live {
			return err
		}
		if attempt.Phase != "preparing" || attempt.ExpectedGeneration != nil || attempt.CurrentFirstScope == nil ||
			attempt.PreparedCandidate == nil || attempt.PreparedCandidate.InputsDigest != digest {
			return nil
		}
		current, err := loadCurrentFirstPlan(ctx, tx, attempt, guard)
		automatic := attempt.CurrentFirstScope.ExplicitReleaseID == ([16]byte{})
		switch {
		case errors.Is(err, ErrCurrentFirstPublicationLyricsNeedPreparation):
			err = requeueCurrentFirstLyrics(ctx, tx, attempt, op, guard, client)
		case automatic && (errors.Is(err, ErrCurrentFirstPublicationManualTakeover) || err == nil && current == nil):
			// Preparation checks authority again and can return the grant
			// to the dispatcher without installing this stale file.
			err = requeueCurrentFirstDelivery(ctx, tx, attempt, op, guard, client,
				publication.TrackArgs{OperationID: attempt.OperationID}, publication.TrackInsertOpts(publication.PreparationQueue), false)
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
	holdErr := tx.NewSelect().Model(&hold).Where("operation_id=? AND application_attempt=? AND river_job_id=?",
		attempt.OperationID, guard.ApplicationAttempt, guard.RiverJobID).For("UPDATE").Scan(ctx)
	if holdErr != nil && (!errors.Is(holdErr, sql.ErrNoRows) || attempt.IntentKind != "rewrite") {
		return fmt.Errorf("restart publication preparation: read source hold: %w", holdErr)
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return fmt.Errorf("restart current first publication: insert successor: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
		return errors.New("restart current first publication: successor is unavailable")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_execution_claim WHERE operation_id=?`, attempt.OperationID); err != nil {
		return err
	}
	if holdErr == nil {
		if _, err := tx.ExecContext(ctx, releasePublicationHoldSQL, attempt.OperationID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET river_job_id=?,state='queued',stage='queued',updated_at=now() WHERE id=?`),
		inserted.Job.ID, attempt.OperationID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE track_publication_attempt SET phase='queued',current_first_start=NULL,execution_start=NULL,prepared_candidate=NULL,
		prepared_lyrics=CASE WHEN ? THEN NULL ELSE prepared_lyrics END WHERE operation_id=? AND `+publicationAttemptWithoutInstall,
		clearLyrics, attempt.OperationID)
	if err != nil {
		return err
	}
	if err := requireRowsAffected(result, 1, "restart publication preparation"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	if holdErr == nil {
		hold.RiverJobID = inserted.Job.ID
		if _, err := tx.NewInsert().Model(&hold).Exec(ctx); err != nil {
			return fmt.Errorf("restart publication preparation: transfer source hold: %w", err)
		}
	}
	return validatePublicationOperationOwnership(ctx, tx, attempt.OperationID)
}
