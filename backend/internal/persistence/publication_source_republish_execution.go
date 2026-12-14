package persistence

import (
	"context"
	"database/sql"
	"errors"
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
	delivery, snapshot, err := repository.readCurrentSourceRepublishStart(ctx, guard, "start current source republish",
		func(s *publicationDeliverySnapshot) bool {
			attempt := &s.Attempt
			inspect := attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget
			return attempt.Phase == "preparing" && (s.Operation.Stage == "preparing" || inspect) && (!inspect || inspectedTarget)
		})
	if err != nil {
		return nil, err
	}
	if delivery == nil {
		return nil, ErrPublicationAdmissionConflict
	}
	start, err := planCurrentSourceRepublishSnapshot(ctx, snapshot, guard)
	if err != nil || start == nil {
		if err != nil {
			return nil, err
		}
		return nil, ErrPublicationAdmissionConflict
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := savePublicationStartReceipt(ctx, tx, delivery, "source_republish_start", start); err != nil {
			return err
		}
		if err := checkCurrentSourceRepublishStart(ctx, tx, delivery, snapshot, start); err != nil {
			return err
		}
		if err := pinPublicationStartTools(ctx, tx, guard.OperationID, snapshot.toolHold, start.Inputs.Tools); err != nil {
			return err
		}
		if err := checkPublicationStartTools(ctx, tx, start.Inputs.SourceRepublish.OutputRoot, start.ToolsRoot,
			start.Inputs.Tools, ""); err != nil {
			return err
		}
		return checkPublicationStartDelivery(ctx, tx, delivery)
	})
	if err != nil {
		return nil, err
	}
	return start, nil
}

func (repository *SetupManagerRepository) readCurrentSourceRepublishStart(ctx context.Context, guard PublicationDeliveryGuard,
	action string, eligible func(*publicationDeliverySnapshot) bool,
) (*publicationDeliverySnapshot, *currentSourceRepublishSnapshot, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, nil, err
	}
	var delivery *publicationDeliverySnapshot
	var snapshot *currentSourceRepublishSnapshot
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		var err error
		delivery, err = readPublicationStartDelivery(ctx, tx, guard, action)
		if err != nil || delivery == nil {
			return err
		}
		if !eligible(delivery) {
			delivery = nil
			return nil
		}
		snapshot, err = readCurrentSourceRepublishSnapshot(ctx, tx, &delivery.Attempt, guard)
		return err
	})
	return delivery, snapshot, err
}

func checkCurrentSourceRepublishStart(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot,
	snapshot *currentSourceRepublishSnapshot, start *CurrentSourceRepublishStart,
) error {
	current, err := readCurrentSourceRepublishSnapshot(ctx, tx, &delivery.Attempt, delivery.guard)
	if err != nil {
		return err
	}
	if !sameSourceRepublishSnapshot(snapshot, current) {
		return ErrPublicationAdmissionConflict
	}
	live, err := checkCurrentSourceRepublishAuthority(ctx, tx, &delivery.Attempt, delivery.guard, start, snapshot.hold, false)
	if err != nil || !live {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	return nil
}

// RecordCurrentSourceRepublishCandidate persists exact evidence before the
// native rename. Failures before this point grant no inspection authority.
func (repository *SetupManagerRepository) RecordCurrentSourceRepublishCandidate(ctx context.Context, guard PublicationDeliveryGuard, identity PublicationFileIdentity) error {
	if !validSourceRepublishCandidateEvidence(&identity) {
		return errors.New("source republish candidate identity is invalid")
	}
	delivery, snapshot, err := repository.readCurrentSourceRepublishStart(ctx, guard, "record source republish candidate",
		func(s *publicationDeliverySnapshot) bool {
			start := s.Attempt.SourceRepublishStart
			return s.Attempt.Phase == "preparing" && start != nil && start.Candidate == nil
		})
	if err != nil {
		return err
	}
	if delivery == nil {
		return ErrPublicationAdmissionConflict
	}
	current, err := planCurrentSourceRepublishSnapshot(ctx, snapshot, guard)
	if err != nil {
		return err
	}
	start := *delivery.Attempt.SourceRepublishStart
	if !sameCurrentSourceRepublishPlan(&start, current) {
		return ErrPublicationAdmissionConflict
	}
	start.Candidate = &identity
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := savePublicationStartReceipt(ctx, tx, delivery, "source_republish_start", &start); err != nil {
			return err
		}
		return checkCurrentSourceRepublishStart(ctx, tx, delivery, snapshot, &start)
	})
}

func loadCurrentSourceRepublishPlan(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard) (*CurrentSourceRepublishStart, error) {
	snapshot, err := readCurrentSourceRepublishSnapshot(ctx, tx, attempt, guard)
	if err != nil {
		return nil, err
	}
	plan, err := planCurrentSourceRepublishSnapshot(ctx, snapshot, guard)
	if err != nil || plan == nil {
		return nil, err
	}
	if live, err := checkCurrentSourceRepublishAuthority(ctx, tx, attempt, guard, plan, snapshot.hold, true); !live || err != nil {
		return nil, err
	}
	return plan, nil
}

type currentSourceRepublishSnapshot struct {
	library  FirstPublicationAdmissionSnapshot
	admitted PublicationInputs
	target   string
	lyrics   map[string]*PublicationLyricsLookup
	hold     *PublicationSourceHold
	toolHold uuid.UUID
}

func sameSourceRepublishSnapshot(left, right *currentSourceRepublishSnapshot) bool {
	if left == nil || right == nil {
		return left == right
	}
	l, r := *left, *right
	l.library, r.library = FirstPublicationAdmissionSnapshot{}, FirstPublicationAdmissionSnapshot{}
	return reflect.DeepEqual(l, r) && samePublicationStartPlanningLibrary(left.library, right.library)
}

func readCurrentSourceRepublishSnapshot(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard) (*currentSourceRepublishSnapshot, error) {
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
	snapshot := &currentSourceRepublishSnapshot{admitted: admitted}
	if err := readLibraryFirstPublicationContextTx(ctx, tx, authority.Cover.ReleaseID, attempt.PositionID, &snapshot.library.Context); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	library := snapshot.library.Context.Library
	if library.Current == nil || library.ActiveAttempt == nil || library.ActiveAttempt.ID != attempt.OperationID {
		return nil, nil
	}
	var liveAuthority PositionSourceAuthority
	if err := tx.NewSelect().Model(&liveAuthority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if !sourceRepublishCurrent(library.Current.Record, liveAuthority, admitted, attempt.Epoch) {
		return nil, nil
	}
	if err := readPublicationPlanningSettings(ctx, tx, &snapshot.library); err != nil {
		return nil, err
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err != nil {
		return nil, err
	}
	snapshot.target = target.RelativePath
	snapshot.hold, err = readPublicationHandoffHold(ctx, tx, guard)
	if err != nil {
		return nil, err
	}
	snapshot.toolHold, err = readPublicationStartToolHold(ctx, tx, guard.OperationID)
	if err != nil {
		return nil, err
	}
	var lookups []PublicationLyricsLookup
	if err := tx.NewSelect().Model(&lookups).
		Where("position_id=? AND current_generation=? AND source_authority_revision=? AND association_id=?",
			attempt.PositionID, authority.Current.Generation, authority.SourceAuthority.Revision, authority.Association.ID).
		Scan(ctx); err != nil {
		return nil, err
	}
	snapshot.lyrics = make(map[string]*PublicationLyricsLookup, len(lookups))
	for i := range lookups {
		lookup := &lookups[i]
		snapshot.lyrics[lookup.LookupKey] = lookup
	}
	return snapshot, nil
}

func planCurrentSourceRepublishSnapshot(ctx context.Context, snapshot *currentSourceRepublishSnapshot, guard PublicationDeliveryGuard) (*CurrentSourceRepublishStart, error) {
	if snapshot == nil {
		return nil, nil
	}
	admitted := snapshot.admitted
	authority := admitted.SourceRepublish
	plan, err := (*guard.PlanSourceRepublish)(ctx, snapshot.library, admitted, snapshot.target, func(key string) (*PublicationLyricsLookup, error) {
		if key == "" {
			return nil, errors.New("read publication lyrics lookup: key is required")
		}
		lookup := snapshot.lyrics[key]
		if lookup != nil {
			if err := validatePublicationLyricsLookupRow(lookup); err != nil {
				return nil, err
			}
		}
		return lookup, nil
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
	return plan, nil
}

func checkCurrentSourceRepublishAuthority(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt,
	guard PublicationDeliveryGuard, plan *CurrentSourceRepublishStart, hold *PublicationSourceHold, lock bool,
) (bool, error) {
	if lock {
		var current PublicationSourceHold
		err := tx.NewSelect().Model(&current).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		hold = &current
	}
	if !publicationHandoffHoldOwned(hold, guard) || !publicationSourceHoldMatchesFrozenAudio(*hold, *plan.Inputs.Audio) {
		return false, nil
	}
	live, err := checkPreparedPublicationSourceTx(ctx, tx, guard, plan.Inputs, *hold, false)
	if err != nil || !live {
		return false, err
	}
	if _, err := checkSourceRepublishAttemptNamespace(ctx, tx, attempt, plan.Inputs, lock); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// CompleteUnchangedCurrentSourceRepublish consumes only the exact command and
// unused reservations. The caller has verified the existing native file.
func (repository *SetupManagerRepository) CompleteUnchangedCurrentSourceRepublish(ctx context.Context, guard PublicationDeliveryGuard, observed PublicationFileIdentity) (bool, error) {
	delivery, snapshot, err := repository.readCurrentSourceRepublishStart(ctx, guard, "complete unchanged source republish",
		func(s *publicationDeliverySnapshot) bool {
			attempt := &s.Attempt
			start := attempt.SourceRepublishStart
			return start != nil && start.Unchanged && start.Candidate == nil && attempt.ResumeMode == PublicationResumeModePrepare &&
				start.Inputs.SourceRepublish != nil && start.Inputs.SourceRepublish.Mode == "ordinary" &&
				sameJSONValue(mustPublicationJSON(observed), mustPublicationJSON(start.Inputs.SourceRepublish.Current.Ownership))
		})
	if err != nil || delivery == nil {
		return false, err
	}
	attempt := &delivery.Attempt
	start := attempt.SourceRepublishStart
	plan, err := planCurrentSourceRepublishSnapshot(ctx, snapshot, guard)
	if err != nil || !sameCurrentSourceRepublishPlan(start, plan) {
		return false, err
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := checkCurrentSourceRepublishStart(ctx, tx, delivery, snapshot, start); err != nil {
			return err
		}
		if err := finishPublicationStart(ctx, tx, delivery, snapshot.hold, snapshot.toolHold, "succeeded", "succeeded", nil); err != nil {
			return err
		}
		// Unchanged is possible only for the existing CURRENT path. Its
		// reservation still owns all namespace claims after this deletion.
		result, err := tx.ExecContext(ctx, `DELETE FROM publication_namespace_reservation WHERE position_id=? AND generation=?`,
			attempt.PositionID, attempt.CandidateGeneration)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count == 0 {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
	})
	return err == nil, err
}

func sameCurrentSourceRepublishPlan(left, right *CurrentSourceRepublishStart) bool {
	if left == nil || right == nil {
		return false
	}
	l, r := *left, *right
	l.Candidate, r.Candidate = nil, nil
	return sameJSONValue(mustPublicationJSON(l), mustPublicationJSON(r))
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
