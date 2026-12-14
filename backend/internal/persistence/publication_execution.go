package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationDeliveryGuard identifies one publication delivery and the exact
// frozen attempt it is permitted to execute. It is a database claim only; a
// caller must also coordinate local mutators and prove filesystem ownership.
type PublicationDeliveryGuard struct {
	OperationID        uuid.UUID
	ApplicationAttempt int
	RiverJobID         int64
	RiverAttempt       int
	// River workers provide the actual execution timestamp and dispatch route.
	// A nil timestamp matches only an unstamped River row and claim.
	RiverAttemptedAt    *time.Time
	RiverQueue          string
	ClaimUUID           uuid.UUID
	BootUUID            uuid.UUID
	DeliveryToken       string
	Epoch               uuid.UUID
	CandidateGeneration uuid.UUID
	ExpectedPositionID  uuid.UUID
	// These fields are process-local and not part of durable claim identity.
	PlanCurrentFirst    *CurrentFirstPublicationPlanner
	PlanSourceRepublish *CurrentSourceRepublishPlanner
	// Set only while holding this prepared candidate's native staging lease.
	PreparedCandidateLeaseDirectory string
	// Set only while holding the exact ordinary installation staging lease.
	OrdinaryInstallLeaseToken uuid.UUID
}

type PublicationDeliveryClaimOutcome string

const (
	PublicationDeliveryAcquired                PublicationDeliveryClaimOutcome = "acquired"
	PublicationDeliveryInterrupted             PublicationDeliveryClaimOutcome = "interrupted"
	PublicationDeliveryReprepare               PublicationDeliveryClaimOutcome = "reprepare"
	PublicationDeliverySourceRepublishRecovery PublicationDeliveryClaimOutcome = "source_republish_recovery"
	PublicationDeliveryAlreadyOwned            PublicationDeliveryClaimOutcome = "already_owned"
	PublicationDeliveryBlocked                 PublicationDeliveryClaimOutcome = "blocked"
)

var errInvalidPublicationDeliveryGuard = errors.New("invalid publication delivery guard")

// ClaimPublicationDelivery durably claims a queued delivery or redelivery of
// the same application attempt while retaining its frozen inputs.
func (repository *SetupManagerRepository) ClaimPublicationDelivery(ctx context.Context, guard PublicationDeliveryGuard) (PublicationDeliveryClaimOutcome, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return PublicationDeliveryBlocked, err
	}
	outcome := PublicationDeliveryBlocked
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		s, err := observePublicationDelivery(ctx, tx, guard, "claim publication delivery")
		if err != nil || s == nil {
			return err
		}
		if err := validatePublicationOperationOwnership(ctx, tx, guard.OperationID); err != nil {
			return err
		}
		outcome, err = s.claimDelivery(ctx, tx)
		return err
	})
	if errors.Is(err, errPublicationDeliveryChanged) {
		return PublicationDeliveryBlocked, nil
	}
	if err != nil {
		return PublicationDeliveryBlocked, err
	}
	return outcome, nil
}

func (s *publicationDeliverySnapshot) claimDelivery(ctx context.Context, tx bun.Tx) (PublicationDeliveryClaimOutcome, error) {
	guard, attempt, op, claim := s.guard, &s.Attempt, &s.Operation, s.Claim
	ordinary, err := readOrdinaryPublicationInstall(ctx, tx, guard)
	if err != nil {
		return PublicationDeliveryBlocked, err
	}
	if ordinary != nil && ordinary.Receipt.Token != guard.OrdinaryInstallLeaseToken ||
		ordinary == nil && guard.OrdinaryInstallLeaseToken != uuid.Nil {
		return PublicationDeliveryBlocked, ErrOrdinaryPublicationInstallPending
	}
	nativePending := s.preparedRow != nil && attempt.PreparedCandidate != nil
	if (nativePending || guard.PreparedCandidateLeaseDirectory != "") &&
		(attempt.PreparedCandidate == nil || attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory) {
		return PublicationDeliveryBlocked, nil
	}
	if !sameOptionalUUID(s.generation, attempt.ExpectedGeneration) {
		if ordinary != nil {
			return PublicationDeliveryBlocked, ErrOrdinaryPublicationInstallPending
		}
		return PublicationDeliveryBlocked, nil
	}

	sameClaim := op.State == "running" && claim != nil && publicationClaimMatches(*claim, guard)
	sameRoute := claim != nil && op.State == "running" && claim.ApplicationAttempt == guard.ApplicationAttempt &&
		claim.RiverJobID == guard.RiverJobID && claim.Epoch == guard.Epoch
	successor := sameRoute && s.isSuccessorExecution(*claim)
	if ordinary != nil {
		// Missing-delivery recovery transfers a quiescent claim to the
		// permit's exact new River route before that job has ever run.
		// Its first stamped pickup may consume that unstarted claim.
		if !successor && sameRoute && s.recoveryJob != nil && *s.recoveryJob == guard.RiverJobID &&
			claim.State == "quiescent" && claim.RiverAttempt == 1 && claim.RiverAttemptedAt == nil &&
			claim.ClaimUUID != guard.ClaimUUID && guard.RiverAttemptedAt != nil {
			successor = true
		}
		if !sameRoute || (!sameClaim && !successor) || (claim.State != "executing" && claim.State != "quiescent") {
			return PublicationDeliveryBlocked, ErrOrdinaryPublicationInstallPending
		}
		if sameClaim && claim.State == "executing" {
			return PublicationDeliveryInterrupted, nil
		}
		if !successor {
			return PublicationDeliveryBlocked, ErrOrdinaryPublicationInstallPending
		}
		return PublicationDeliveryInterrupted, s.persistClaim(ctx, tx, attempt.Phase, attempt.ResumeMode, op.Stage)
	}
	inspect := attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget
	if sameClaim && claim.State == "executing" {
		if !inspect {
			return PublicationDeliveryAlreadyOwned, nil
		}
		version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
		if err != nil {
			return PublicationDeliveryBlocked, fmt.Errorf("%s: read recovery input version: %w", s.action, err)
		}
		if version != PublicationSourceRepublishInputsVersion {
			return PublicationDeliveryBlocked, errors.New("claim publication delivery: recovery mode requires v4 frozen inputs")
		}
		return PublicationDeliverySourceRepublishRecovery, nil
	}

	inspect = inspect || sourceRepublishCandidateNeedsInspection(attempt)
	if claim == nil {
		// A running operation without its durable claim cannot safely be borrowed.
		if op.State != "queued" || attempt.Phase != "queued" {
			return PublicationDeliveryBlocked, nil
		}
		if inspect {
			version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
			if err != nil {
				return PublicationDeliveryBlocked, fmt.Errorf("%s: read recovery input version: %w", s.action, err)
			}
			if version != PublicationSourceRepublishInputsVersion {
				return PublicationDeliveryBlocked, nil
			}
			return PublicationDeliverySourceRepublishRecovery, s.persistClaim(ctx, tx, "preparing", PublicationResumeModeInspectSourceRepublishTarget, op.Stage)
		}
		return PublicationDeliveryAcquired, s.persistClaim(ctx, tx, "preparing", attempt.ResumeMode, "preparing")
	}
	if !successor || len(attempt.FrozenInputs) == 0 {
		return PublicationDeliveryBlocked, nil
	}
	version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
	if err != nil {
		return PublicationDeliveryBlocked, fmt.Errorf("%s: read frozen input version: %w", s.action, err)
	}
	if inspect && (version != PublicationSourceRepublishInputsVersion || (claim.State != "executing" && claim.State != "quiescent")) {
		return PublicationDeliveryBlocked, nil
	}
	interrupted := claim.State == "executing" && claim.BootUUID != guard.BootUUID
	if inspect || interrupted && version == PublicationSourceRepublishInputsVersion && attempt.SourceRepublishStart == nil {
		return PublicationDeliverySourceRepublishRecovery, s.persistClaim(ctx, tx, attempt.Phase, PublicationResumeModeInspectSourceRepublishTarget, op.Stage)
	}
	outcome := PublicationDeliveryAcquired
	if claim.State == "quiescent" && version == PublicationSourceRepublishInputsVersion && attempt.ResumeMode == PublicationResumeModePrepare {
		outcome = PublicationDeliveryReprepare
	} else if interrupted {
		outcome = PublicationDeliveryInterrupted
	}
	return outcome, s.persistClaim(ctx, tx, "preparing", attempt.ResumeMode, "preparing")
}

func (s *publicationDeliverySnapshot) isSuccessorExecution(old PublicationExecutionClaim) bool {
	if old.ClaimUUID == s.guard.ClaimUUID {
		return false
	}
	if old.RiverAttempt != s.guard.RiverAttempt {
		return old.RiverAttempt < s.guard.RiverAttempt
	}
	// River can reuse the integer attempt after a snooze. The persisted
	// execution time, not merely a different boot or token, proves redelivery.
	return s.guard.RiverAttemptedAt != nil && old.RiverAttemptedAt != nil &&
		s.attemptedAt != nil && s.attemptedAt.After(*old.RiverAttemptedAt)
}

func (s *publicationDeliverySnapshot) persistClaim(ctx context.Context, tx bun.Tx, phase, resumeMode, stage string) error {
	if phase != s.Attempt.Phase || resumeMode != s.Attempt.ResumeMode {
		if resumeMode != s.Attempt.ResumeMode && (s.ordinaryRow != nil || s.preparedRow != nil) {
			return errPublicationDeliveryChanged
		}
		if err := s.writeAttempt(ctx, tx, "phase=?,resume_mode=?", phase, resumeMode); err != nil {
			return err
		}
	}
	operationChanged := s.Operation.State == "queued" || s.Operation.Stage != stage
	if operationChanged {
		if err := s.writeOperation(ctx, tx, "state='running',stage=?,started_at=COALESCE(started_at,now()),updated_at=now()", stage); err != nil {
			return err
		}
	}
	if err := s.writeRiver(ctx, tx, "claimed"); err != nil {
		return err
	}
	guard := s.guard
	var written uuid.UUID
	if s.Claim == nil {
		if err := s.scanWrite(ctx, tx, "insert claim", `INSERT INTO publication_execution_claim
			(operation_id,application_attempt,river_job_id,river_attempt,river_attempted_at,claim_uuid,boot_uuid,delivery_token,epoch,state)
			VALUES (?,?,?,?,?,?,?,?,?,'executing') ON CONFLICT (operation_id,application_attempt) DO NOTHING RETURNING claim_uuid`,
			&written, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.RiverAttemptedAt,
			guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch); err != nil {
			return err
		}
	} else {
		if err := s.scanWrite(ctx, tx, "replace claim", `UPDATE publication_execution_claim
			SET river_attempt=?,river_attempted_at=?,claim_uuid=?,boot_uuid=?,delivery_token=?,state='executing'
			WHERE operation_id=? AND application_attempt=? AND to_jsonb(publication_execution_claim)=?::jsonb RETURNING claim_uuid`,
			&written, guard.RiverAttempt, guard.RiverAttemptedAt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken,
			guard.OperationID, guard.ApplicationAttempt, s.claimRow); err != nil {
			return err
		}
	}
	if err := s.checkScope(ctx, tx); err != nil {
		return err
	}
	if !operationChanged {
		// A successor can change delivery authority without changing the
		// operation stage. Wake its readers without rewriting the operation.
		return notifyOperationChange(ctx, tx, guard.OperationID)
	}
	return nil
}

func frozenPublicationInputVersion(raw json.RawMessage) (int, error) {
	var envelope struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return 0, err
	}
	return envelope.Version, nil
}

// ReadPublicationAttempt returns the persisted attempt as-is. It does not
// synthesize settled attempts or reconstruct frozen inputs.
func (repository *SetupManagerRepository) ReadPublicationAttempt(ctx context.Context, operationID uuid.UUID) (*TrackPublicationAttempt, error) {
	attempt := new(TrackPublicationAttempt)
	if err := repository.db.NewSelect().Model(attempt).Where("operation_id = ?", operationID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read publication attempt: %w", err)
	}
	return attempt, nil
}

func validatePublicationDeliveryGuard(guard PublicationDeliveryGuard) error {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 ||
		guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil ||
		guard.CandidateGeneration == uuid.Nil || guard.ExpectedPositionID == uuid.Nil ||
		guard.RiverAttemptedAt != nil && guard.RiverAttemptedAt.IsZero() {
		return errInvalidPublicationDeliveryGuard
	}
	return nil
}

func publicationClaimMatches(claim PublicationExecutionClaim, guard PublicationDeliveryGuard) bool {
	return claim.OperationID == guard.OperationID && claim.ApplicationAttempt == guard.ApplicationAttempt &&
		claim.RiverJobID == guard.RiverJobID && claim.RiverAttempt == guard.RiverAttempt &&
		samePublicationExecutionTime(claim.RiverAttemptedAt, guard.RiverAttemptedAt) &&
		claim.ClaimUUID == guard.ClaimUUID && claim.BootUUID == guard.BootUUID &&
		claim.DeliveryToken == guard.DeliveryToken && claim.Epoch == guard.Epoch
}

func samePublicationExecutionTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}
