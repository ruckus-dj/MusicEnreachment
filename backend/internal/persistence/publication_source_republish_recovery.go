package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/uptrace/bun"
)

type sourceRepublishTargetEvidenceKind uint8

const (
	sourceRepublishTargetObserved sourceRepublishTargetEvidenceKind = iota + 1
	sourceRepublishTargetMissing
	sourceRepublishTargetInstalledAfterReplacement
)

type sourceRepublishTargetEvidence struct {
	kind     sourceRepublishTargetEvidenceKind
	identity PublicationFileIdentity
}

// ResumeSourceRepublishPreparation consumes inspection mode only after the
// guarded delivery has validated that CURRENT and its frozen source, lyrics,
// and cover authorities are still current. observed is the service's typed
// filesystem observation of the restored old target.
func (repository *SetupManagerRepository) ResumeSourceRepublishPreparation(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	observed PublicationFileIdentity,
) (bool, error) {
	return repository.resumeSourceRepublishPreparation(ctx, guard, sourceRepublishTargetEvidence{
		kind: sourceRepublishTargetObserved, identity: observed,
	})
}

// ResumeObservedSourceRepublishPreparation consumes inspection mode after the
// caller has safely replaced the unsuitable target with a verified, source-backed
// candidate. observed is the installed candidate identity, not the old target's
// identity. All retained publication authorities are revalidated before mode clears.
func (repository *SetupManagerRepository) ResumeObservedSourceRepublishPreparation(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	observed PublicationFileIdentity,
) (bool, error) {
	return repository.resumeSourceRepublishPreparation(ctx, guard, sourceRepublishTargetEvidence{
		kind: sourceRepublishTargetInstalledAfterReplacement, identity: observed,
	})
}

// ResumeMissingSourceRepublishPreparation consumes inspection mode after the
// caller has established that the CURRENT target is genuinely absent using a
// no-follow filesystem lookup. The database validates all retained authority;
// it does not infer filesystem absence from an empty identity.
func (repository *SetupManagerRepository) ResumeMissingSourceRepublishPreparation(
	ctx context.Context,
	guard PublicationDeliveryGuard,
) (bool, error) {
	return repository.resumeSourceRepublishPreparation(ctx, guard, sourceRepublishTargetEvidence{
		kind: sourceRepublishTargetMissing,
	})
}

func (repository *SetupManagerRepository) resumeSourceRepublishPreparation(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	evidence sourceRepublishTargetEvidence,
) (bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	const action = "resume source-republish preparation"
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, action, true)
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.Attempt.ResumeMode != PublicationResumeModeInspectSourceRepublishTarget ||
			snapshot.ordinaryRow != nil || snapshot.preparedRow != nil {
			return errPublicationDeliveryChanged
		}
		attempt := &snapshot.Attempt

		input, err := publicationExecutionInputs(attempt)
		if err != nil {
			return fmt.Errorf("resume source-republish preparation: decode frozen inputs: %w", err)
		}
		if !validSourceRepublishPreparation(input) || input.SourceRepublish == nil ||
			attempt.IntentKind != input.IntentKind || attempt.ExpectedGeneration == nil ||
			*attempt.ExpectedGeneration != input.SourceRepublish.Current.Generation {
			return errPublicationDeliveryChanged
		}
		switch evidence.kind {
		case sourceRepublishTargetObserved:
			if !sameJSONValue(mustPublicationJSON(evidence.identity), mustPublicationJSON(input.SourceRepublish.Current.Ownership)) {
				return errPublicationDeliveryChanged
			}
		case sourceRepublishTargetInstalledAfterReplacement:
			if evidence.identity.SizeBytes == nil || evidence.identity.MTime == nil || evidence.identity.SHA256 == "" {
				return errors.New("resume source-republish preparation: replacement observation is incomplete")
			}
		case sourceRepublishTargetMissing:
		default:
			return errors.New("resume source-republish preparation: target evidence is invalid")
		}

		if attempt.SourceRepublishStart != nil && evidence.kind == sourceRepublishTargetInstalledAfterReplacement &&
			!sameJSONValue(mustPublicationJSON(evidence.identity), mustPublicationJSON(attempt.SourceRepublishStart.Candidate)) {
			return errPublicationDeliveryChanged
		}
		if err := checkSourceRepublishResumeAuthority(ctx, tx, attempt, input); err != nil {
			return err
		}

		args := append([]any{PublicationResumeModePrepare, guard.OperationID, snapshot.attemptRow}, snapshot.auxiliaryWriteScopeArgs()...)
		if err := snapshot.scanWrite(ctx, tx, "clear inspection mode",
			`UPDATE track_publication_attempt SET resume_mode=?,phase='preparing'
			WHERE operation_id=? AND to_jsonb(track_publication_attempt)=?::jsonb AND `+publicationAttemptWithoutInstall+
				` AND `+publicationDeliveryAuxiliaryWriteScope+` RETURNING to_jsonb(track_publication_attempt)::text`,
			&snapshot.attemptRow, args...); err != nil {
			return err
		}
		if err := snapshot.writeOperation(ctx, tx, `stage='preparing',updated_at=now()`); err != nil {
			return err
		}
		// If either write waited, the retained catalog or delivery authority
		// may have changed without touching the written row.
		if err := checkSourceRepublishResumeAuthority(ctx, tx, attempt, input); err != nil {
			return err
		}
		return snapshot.checkAuxiliaryWriteScope(ctx, tx, ` AND NOT EXISTS (
			SELECT 1 FROM output_reset_journal WHERE state<>'finished')`, nil)
	})
	if errors.Is(err, errPublicationDeliveryChanged) {
		return false, nil
	}
	return err == nil, err
}

func checkSourceRepublishResumeAuthority(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) error {
	var current TrackPublication
	if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errPublicationDeliveryChanged
		}
		return fmt.Errorf("resume source-republish preparation: read CURRENT: %w", err)
	}
	var authority PositionSourceAuthority
	if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errPublicationDeliveryChanged
		}
		return fmt.Errorf("resume source-republish preparation: read source authority: %w", err)
	}
	if !sourceRepublishCurrent(current, authority, input, attempt.Epoch) {
		return errPublicationDeliveryChanged
	}
	republish := input.SourceRepublish
	if attempt.SourceRepublishStart != nil {
		selected, err := readCurrentSourceRepublishAssociation(ctx, tx, attempt, input)
		if err != nil {
			return fmt.Errorf("resume source-republish preparation: read selected association: %w", err)
		}
		if !selected {
			return errPublicationDeliveryChanged
		}
	} else {
		lyricsCurrent, err := validatePublicationLyricsCurrentAuthority(ctx, tx, attempt.PositionID,
			republish.LyricsAuthority.ExpectedMetadataRevision, republish.LyricsAuthority.Desired)
		if err != nil {
			return err
		}
		if !lyricsCurrent {
			return errPublicationDeliveryChanged
		}
		coverCurrent, err := validateSourceRepublishCoverAuthorityTx(ctx, tx, attempt.PositionID, republish.Cover)
		if err != nil {
			return err
		}
		if !coverCurrent {
			return errPublicationDeliveryChanged
		}
	}
	if _, err := checkSourceRepublishAttemptNamespace(ctx, tx, attempt, input); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
			return errPublicationDeliveryChanged
		}
		return fmt.Errorf("resume source-republish preparation: validate CURRENT namespace: %w", err)
	}
	return nil
}
