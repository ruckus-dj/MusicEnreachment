package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func requeueCurrentFirstLyrics(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, client RiverInserter) error {
	return requeueCurrentFirstDelivery(ctx, tx, delivery, client,
		publication.AssetsArgs{OperationID: delivery.guard.OperationID}, nil, true)
}

// RestartProjectedPublicationCandidate returns a verified private candidate
// to preparation without changing its admitted destination or source.
func (repository *SetupManagerRepository) RestartProjectedPublicationCandidate(ctx context.Context, guard PublicationDeliveryGuard, digest string, client RiverInserter) (bool, error) {
	restarted := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "restart projected publication", true)
		if err != nil || delivery == nil {
			return err
		}
		attempt := &delivery.Attempt
		if attempt.Phase != "preparing" || attempt.ExecutionStart == nil || attempt.ExecutionStart.NativeResult != nil ||
			attempt.PreparedCandidate == nil || attempt.PreparedCandidate.InputsDigest != digest ||
			attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory ||
			!publicationPreparedCandidateInput(attempt, attempt.ExecutionStart.Inputs) {
			return nil
		}
		err = requeueCurrentFirstDelivery(ctx, tx, delivery, client,
			publication.TrackArgs{OperationID: attempt.OperationID}, publication.TrackInsertOpts(publication.PreparationQueue), false)
		restarted = err == nil
		return err
	})
	if errors.Is(err, errPublicationHandoffSuperseded) || errors.Is(err, errPublicationDeliveryChanged) {
		return false, nil
	}
	return restarted && err == nil, err
}

// RestartCurrentFirstCandidate is called only after the installer proves that
// the exact stale candidate is still private. An already installed file must
// instead retain its receipt and use interruption recovery.
func (repository *SetupManagerRepository) RestartCurrentFirstCandidate(ctx context.Context, guard PublicationDeliveryGuard, digest string, client RiverInserter) (bool, error) {
	var delivery *publicationDeliverySnapshot
	var clearLyrics bool
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		observed, err := readLivePublicationDelivery(ctx, tx, guard, "restart current first publication", true)
		if err != nil || observed == nil {
			return err
		}
		attempt := &observed.Attempt
		if attempt.Phase != "preparing" || attempt.ExpectedGeneration != nil || attempt.CurrentFirstScope == nil ||
			attempt.PreparedCandidate == nil || attempt.PreparedCandidate.InputsDigest != digest ||
			attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory {
			return nil
		}
		current, err := checkCurrentFirstPlan(ctx, tx, attempt, guard, false)
		automatic := attempt.CurrentFirstScope.ExplicitReleaseID == ([16]byte{})
		switch {
		case errors.Is(err, ErrCurrentFirstPublicationLyricsNeedPreparation):
			clearLyrics = true
		case automatic && (errors.Is(err, ErrCurrentFirstPublicationManualTakeover) || err == nil && current == nil):
			// Preparation checks authority again and can return the grant
			// to the dispatcher without installing this stale file.
		case err != nil:
			return err
		case current == nil || sameCurrentFirstPlan(attempt.CurrentFirstStart, current):
			return nil
		}
		delivery = observed
		return nil
	})
	if err != nil || delivery == nil {
		return false, err
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if clearLyrics {
			return requeueCurrentFirstLyrics(ctx, tx, delivery, client)
		}
		return requeueCurrentFirstDelivery(ctx, tx, delivery, client,
			publication.TrackArgs{OperationID: guard.OperationID}, publication.TrackInsertOpts(publication.PreparationQueue), false)
	})
	if errors.Is(err, errPublicationHandoffSuperseded) || errors.Is(err, errPublicationDeliveryChanged) {
		return false, nil
	}
	return err == nil, err
}

func requeueCurrentFirstDelivery(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, client RiverInserter, args river.JobArgs, opts *river.InsertOpts, clearLyrics bool) error {
	attempt, guard := &delivery.Attempt, delivery.guard
	if client == nil || delivery.Operation.State != "running" || delivery.Operation.Stage != "preparing" {
		return ErrPublicationAdmissionConflict
	}
	hold, err := readPublicationHandoffHold(ctx, tx, guard)
	if err != nil {
		return err
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return err
	}
	if input.Audio != nil && (!publicationHandoffHoldOwned(hold, guard) || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio)) ||
		input.Audio == nil && (hold != nil || attempt.IntentKind != "rewrite") {
		return fmt.Errorf("restart publication preparation: source hold changed: %w", ErrPublicationAdmissionConflict)
	}
	snapshot := publicationHandoffAttempt{TrackPublicationAttempt: *attempt, Receipt: delivery.attemptRow}
	if err := updatePublicationHandoffAttempt(ctx, tx, guard, &snapshot, `phase='queued',current_first_start=NULL,execution_start=NULL,
		prepared_candidate=NULL,prepared_lyrics=CASE WHEN ? THEN NULL ELSE prepared_lyrics END`, clearLyrics); err != nil {
		return err
	}
	delivery.attemptRow = snapshot.Receipt
	inserted, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return fmt.Errorf("restart current first publication: insert successor: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
		return errors.New("restart current first publication: successor is unavailable")
	}
	return finishPublicationPreparationHandoff(ctx, tx, delivery, inserted.Job.ID, hold, "preparation_requeued")
}
