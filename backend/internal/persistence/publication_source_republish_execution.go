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

// CurrentSourceRepublishStart is evidence for one execution, not the command
// for a retry. Interruption recovery must inspect it before refreshing it.
type CurrentSourceRepublishStart struct {
	Version   int                      `json:"version"`
	Inputs    PublicationInputs        `json:"inputs"`
	ToolsRoot string                   `json:"tools_root"`
	Candidate *PublicationFileIdentity `json:"candidate,omitempty"`
	Unchanged bool                     `json:"unchanged,omitempty"`
}

type CurrentSourceRepublishPlanner func(context.Context, FirstPublicationAdmissionSnapshot, PublicationInputs, string, func(string) (*PublicationLyricsLookup, error)) (*CurrentSourceRepublishStart, error)

func (repository *SetupManagerRepository) StartCurrentSourceRepublish(ctx context.Context, guard PublicationDeliveryGuard, inspectedTarget bool) (*CurrentSourceRepublishStart, error) {
	var result *CurrentSourceRepublishStart
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		if err := lockToolsMoveReaders(ctx, tx); err != nil {
			return err
		}
		if err := lockPackageSelections(ctx, tx, []string{"ffmpeg"}); err != nil {
			return err
		}
		attempt, op, claim, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "start current source republish")
		if err != nil {
			return err
		}
		if !live || claim.State != "executing" || attempt.Phase != "preparing" ||
			(op.Stage != "preparing" && attempt.ResumeMode != PublicationResumeModeInspectSourceRepublishTarget) ||
			attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget && !inspectedTarget {
			return ErrPublicationAdmissionConflict
		}
		start, err := loadCurrentSourceRepublishPlan(ctx, tx, attempt, guard)
		if err != nil {
			return err
		}
		if start == nil {
			return ErrPublicationAdmissionConflict
		}
		if err := pinCurrentPublicationTools(ctx, tx, attempt.OperationID, start.Inputs.Tools); err != nil {
			return err
		}
		attempt.SourceRepublishStart = start
		if err := updatePublicationAttemptWithoutInstall(ctx, tx, attempt, "source_republish_start"); err != nil {
			return err
		}
		result = start
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("start current source republish: %w", err)
	}
	return result, nil
}

// RecordCurrentSourceRepublishCandidate persists exact evidence before the
// native rename. Failures before this point grant no inspection authority.
func (repository *SetupManagerRepository) RecordCurrentSourceRepublishCandidate(ctx context.Context, guard PublicationDeliveryGuard, identity PublicationFileIdentity) error {
	if !validSourceRepublishCandidateEvidence(&identity) {
		return errors.New("source republish candidate identity is invalid")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "record source republish candidate")
		if err != nil {
			return err
		}
		if !live || attempt.Phase != "preparing" || attempt.SourceRepublishStart == nil {
			return ErrPublicationAdmissionConflict
		}
		if attempt.SourceRepublishStart.Candidate != nil {
			return ErrPublicationAdmissionConflict
		}
		current, err := loadCurrentSourceRepublishPlan(ctx, tx, attempt, guard)
		if err != nil {
			return err
		}
		if !sameCurrentSourceRepublishPlan(attempt.SourceRepublishStart, current) {
			return ErrPublicationAdmissionConflict
		}
		attempt.SourceRepublishStart.Candidate = &identity
		if err := updatePublicationAttemptWithoutInstall(ctx, tx, attempt, "source_republish_start"); err != nil {
			return fmt.Errorf("record source republish candidate: %w", err)
		}
		return nil
	})
}

func loadCurrentSourceRepublishPlan(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard) (*CurrentSourceRepublishStart, error) {
	admitted, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return nil, err
	}
	if !validSourceRepublishPreparation(admitted) || admitted.SourceRepublish.OutputRoot == "" ||
		guard.PlanSourceRepublish == nil || attempt.ExpectedGeneration == nil || attempt.PreparedCandidate != nil {
		return nil, ErrPublicationAdmissionConflict
	}
	authority := admitted.SourceRepublish
	if *attempt.ExpectedGeneration != authority.Current.Generation || authority.SourceAuthority.PositionID != attempt.PositionID {
		return nil, nil
	}
	var snapshot FirstPublicationAdmissionSnapshot
	if err := readLibraryFirstPublicationContextTx(ctx, tx, authority.Cover.ReleaseID, attempt.PositionID, &snapshot.Context); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	library := snapshot.Context.Library
	if library.Current == nil || library.ActiveAttempt == nil || library.ActiveAttempt.ID != attempt.OperationID {
		return nil, nil
	}
	var liveAuthority PositionSourceAuthority
	if err := tx.NewSelect().Model(&liveAuthority).Where("position_id=?", attempt.PositionID).For("SHARE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if !sourceRepublishCurrent(library.Current.Record, liveAuthority, admitted, attempt.Epoch) {
		return nil, nil
	}
	var values []AppSetting
	if err := tx.NewSelect().Model(&values).Scan(ctx); err != nil {
		return nil, err
	}
	snapshot.Settings = make(map[string]string, len(values))
	for _, setting := range values {
		snapshot.Settings[setting.Name] = setting.Value
	}
	if err := tx.NewSelect().Model(&snapshot.Installations).Where("package_kind='ffmpeg' AND state='ready'").Scan(ctx); err != nil {
		return nil, err
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err != nil {
		return nil, err
	}
	plan, err := (*guard.PlanSourceRepublish)(ctx, snapshot, admitted, target.RelativePath, func(key string) (*PublicationLyricsLookup, error) {
		return readPublicationLyricsLookup(ctx, tx, key)
	})
	if err != nil || plan == nil {
		return nil, err
	}
	if !validSourceRepublishPreparation(plan.Inputs) ||
		!reflect.DeepEqual(plan.Inputs.SourceRepublish.Current, authority.Current) ||
		plan.Inputs.SourceRepublish.Mode != authority.Mode || plan.Inputs.SourceRepublish.Association != authority.Association ||
		plan.Inputs.SourceRepublish.SourceAuthority != authority.SourceAuthority ||
		plan.Inputs.SourceRepublish.OutputRoot != authority.OutputRoot ||
		plan.Inputs.Audio.AudioFacts.StreamIndex != admitted.Audio.AudioFacts.StreamIndex {
		return nil, nil
	}
	var hold PublicationSourceHold
	if err := tx.NewSelect().Model(&hold).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
		hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(hold, *plan.Inputs.Audio) {
		return nil, nil
	}
	if live, err := checkPreparedPublicationSourceTx(ctx, tx, guard, plan.Inputs, hold, false); err != nil || !live {
		return nil, err
	}
	if _, err := validateSourceRepublishAttemptNamespace(ctx, tx, attempt, plan.Inputs); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return plan, nil
}

func sameCurrentSourceRepublishPlan(left, right *CurrentSourceRepublishStart) bool {
	if left == nil || right == nil {
		return false
	}
	l, r := *left, *right
	l.Candidate, r.Candidate = nil, nil
	return sameJSONValue(mustPublicationJSON(l), mustPublicationJSON(r))
}

// CompleteUnchangedCurrentSourceRepublish consumes only the exact command and
// unused reservations. The caller has verified the existing native file.
func (repository *SetupManagerRepository) CompleteUnchangedCurrentSourceRepublish(ctx context.Context, guard PublicationDeliveryGuard, observed PublicationFileIdentity) (bool, error) {
	completed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "complete unchanged source republish")
		if err != nil || !live {
			return err
		}
		start := attempt.SourceRepublishStart
		if start == nil || !start.Unchanged || start.Candidate != nil || attempt.ResumeMode != PublicationResumeModePrepare ||
			start.Inputs.SourceRepublish == nil || start.Inputs.SourceRepublish.Mode != "ordinary" ||
			!sameJSONValue(mustPublicationJSON(observed), mustPublicationJSON(start.Inputs.SourceRepublish.Current.Ownership)) {
			return nil
		}
		current, err := loadCurrentSourceRepublishPlan(ctx, tx, attempt, guard)
		if err != nil || !sameCurrentSourceRepublishPlan(start, current) {
			return err
		}
		for _, query := range []string{
			`DELETE FROM publication_execution_claim WHERE operation_id=?`,
			releasePublicationHoldSQL,
			`DELETE FROM operation_tool_read_hold WHERE operation_id=?`,
			releasePublicationAttemptSQL,
			operationWriteSQL(`UPDATE operation SET state='succeeded', stage='succeeded', finished_at=now(),
				updated_at=now(), tools_read_required=false WHERE id=?`),
		} {
			if _, err := tx.ExecContext(ctx, query, attempt.OperationID); err != nil {
				return err
			}
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, attempt.OperationID); err != nil {
			return err
		}
		if err := validatePublicationOperationOwnership(ctx, tx, attempt.OperationID); err != nil {
			return err
		}
		// Unchanged is possible only for the existing CURRENT path. Its
		// reservation still owns all namespace claims after this deletion.
		if _, err := tx.ExecContext(ctx, `DELETE FROM publication_namespace_reservation WHERE position_id=? AND generation=?`,
			attempt.PositionID, attempt.CandidateGeneration); err != nil {
			return err
		}
		completed = true
		return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
	})
	return completed, err
}

func isCurrentSourceRepublishRecovery(attempt *TrackPublicationAttempt) bool {
	return attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget && sourceRepublishCandidateNeedsInspection(attempt)
}

func sourceRepublishCandidateNeedsInspection(attempt *TrackPublicationAttempt) bool {
	return attempt.SourceRepublishStart != nil && validSourceRepublishCandidateEvidence(attempt.SourceRepublishStart.Candidate)
}

func validSourceRepublishCandidateEvidence(identity *PublicationFileIdentity) bool {
	return identity != nil && identity.SizeBytes != nil && *identity.SizeBytes > 0 && identity.MTime != nil && validSHA256(identity.SHA256)
}

func markSourceRepublishInspectionMode(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt) error {
	if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget {
		return nil
	}
	attempt.ResumeMode = PublicationResumeModeInspectSourceRepublishTarget
	if err := updatePublicationAttemptWithoutInstall(ctx, tx, attempt, "resume_mode"); err != nil {
		return fmt.Errorf("claim publication delivery: preserve source republish recovery evidence: %w", err)
	}
	return nil
}

func lockCurrentSourceRepublishAssociation(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (bool, error) {
	var associationID uuid.UUID
	err := tx.NewRaw(`SELECT a.id FROM release_track p JOIN track_source a ON a.track_id=p.track_id
		WHERE p.id=? AND p.release_id=? AND a.id=? AND a.media_variant_id=? AND a.selected AND a.compatible
		FOR SHARE OF a`, attempt.PositionID, input.SourceRepublish.Cover.ReleaseID,
		input.SourceRepublish.Association.ID, input.Audio.MediaVariantID).Scan(ctx, &associationID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
