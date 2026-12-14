package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationDeliveryGuard identifies one publication delivery and the exact
// frozen attempt it is permitted to execute. It is a database claim only; a
// caller must also coordinate local mutators and prove filesystem ownership.
type PublicationDeliveryGuard struct {
	OperationID         uuid.UUID
	ApplicationAttempt  int
	RiverJobID          int64
	RiverAttempt        int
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

// ClaimPublicationDelivery durably claims a queued delivery or a River retry
// of the same still-live operation. A retry or redelivery gets a new delivery
// identity while retaining the attempt's frozen inputs and other admission
// state. A fresh identity replaces a claim from the same or an older River
// attempt, but never a newer one.
func (repository *SetupManagerRepository) ClaimPublicationDelivery(ctx context.Context, guard PublicationDeliveryGuard) (PublicationDeliveryClaimOutcome, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return PublicationDeliveryBlocked, err
	}
	outcome := PublicationDeliveryBlocked
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Lock order: output gate, epoch, position, attempt, operation, River job, claim.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("claim publication delivery: acquire output admission: %w", err)
		}
		var epoch uuid.UUID
		// Claiming changes only this position's delivery state, not the namespace.
		// Keep the fence against namespace writers without serializing other claims.
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &epoch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication delivery: read namespace epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}

		var lockedPosition uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE`, guard.ExpectedPositionID).Scan(ctx, &lockedPosition); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication delivery: lock position: %w", err)
		}

		attempt := new(TrackPublicationAttempt)
		if err := tx.NewSelect().Model(attempt).Where("operation_id = ?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication delivery: lock publication attempt: %w", err)
		}
		op := new(Operation)
		if err := tx.NewSelect().Model(op).Where("id = ?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication delivery: lock operation: %w", err)
		}
		var riverKind, riverState string
		var riverAttempt int
		if err := tx.NewRaw(`SELECT kind, state, attempt FROM river_job WHERE id=? FOR UPDATE`, guard.RiverJobID).Scan(ctx, &riverKind, &riverState, &riverAttempt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication delivery: lock River job: %w", err)
		}
		if op.Kind != "publish_track_v1" || (op.State != "queued" && op.State != "running") ||
			op.Attempt != guard.ApplicationAttempt || op.RiverJobID == nil || *op.RiverJobID != guard.RiverJobID ||
			riverKind != (publication.TrackArgs{}).Kind() || riverState != "running" || riverAttempt != guard.RiverAttempt ||
			attempt.PositionID != guard.ExpectedPositionID || attempt.Epoch != guard.Epoch ||
			attempt.CandidateGeneration != guard.CandidateGeneration {
			return nil
		}
		if err := validatePublicationOperationOwnership(ctx, tx, guard.OperationID); err != nil {
			return err
		}
		if !publicationAttemptReadyForTrackDelivery(attempt) {
			return nil
		}
		ordinary, err := readOrdinaryPublicationInstall(ctx, tx, guard)
		if err != nil {
			return err
		}
		if ordinary != nil && ordinary.Receipt.Token != guard.OrdinaryInstallLeaseToken ||
			ordinary == nil && guard.OrdinaryInstallLeaseToken != uuid.Nil {
			return ErrOrdinaryPublicationInstallPending
		}
		var nativePending bool
		if attempt.PreparedCandidate != nil {
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_prepared_install_permit WHERE position_id=?)`, attempt.PositionID).Scan(ctx, &nativePending); err != nil {
				return err
			}
		}
		if (nativePending || guard.PreparedCandidateLeaseDirectory != "") &&
			(attempt.PreparedCandidate == nil || attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory) {
			return nil
		}

		var currentGeneration *uuid.UUID
		err = tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, guard.ExpectedPositionID).Scan(ctx, &currentGeneration)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim publication delivery: read current publication: %w", err)
		}
		if !sameOptionalUUID(currentGeneration, attempt.ExpectedGeneration) {
			if ordinary != nil {
				return ErrOrdinaryPublicationInstallPending
			}
			return nil
		}

		var existing []PublicationExecutionClaim
		err = tx.NewSelect().Model(&existing).Where("operation_id = ?", guard.OperationID).For("UPDATE").Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim publication delivery: read existing claim: %w", err)
		}
		if len(existing) > 0 {
			claim := existing[0]
			if ordinary != nil {
				if op.State != "running" || claim.ApplicationAttempt != guard.ApplicationAttempt ||
					claim.RiverJobID != guard.RiverJobID || claim.RiverAttempt > guard.RiverAttempt || claim.Epoch != guard.Epoch ||
					(claim.State != "executing" && claim.State != "quiescent") {
					return ErrOrdinaryPublicationInstallPending
				}
				if !publicationClaimMatches(claim, guard) || claim.State != "executing" {
					if err := replacePublicationExecutionClaim(ctx, tx, claim, guard); err != nil {
						return err
					}
				}
				outcome = PublicationDeliveryInterrupted
				return nil
			}
			if publicationClaimMatches(claim, guard) && claim.State == "executing" {
				outcome = PublicationDeliveryAlreadyOwned
				if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget {
					if version, err := frozenPublicationInputVersion(attempt.FrozenInputs); err != nil {
						return fmt.Errorf("claim publication delivery: read recovery input version: %w", err)
					} else if version != PublicationSourceRepublishInputsVersion {
						return errors.New("claim publication delivery: recovery mode requires v4 frozen inputs")
					}
					outcome = PublicationDeliverySourceRepublishRecovery
				}
				return nil
			}
			// A running delivery of this exact operation and application attempt may
			// replace its prior delivery identity regardless of that claim's state.
			// River returns interrupted jobs at the same attempt after shutdown, so
			// an equal attempt is a legitimate redelivery; only an older attempt is
			// stale. The River row was locked and matched to guard above.
			if op.State != "running" ||
				claim.ApplicationAttempt != guard.ApplicationAttempt ||
				claim.RiverJobID != guard.RiverJobID || claim.RiverAttempt > guard.RiverAttempt || claim.Epoch != guard.Epoch ||
				len(attempt.FrozenInputs) == 0 {
				return nil
			}
			version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
			if err != nil {
				return fmt.Errorf("claim publication delivery: read frozen input version: %w", err)
			}
			if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget || sourceRepublishCandidateNeedsInspection(attempt) {
				if version != PublicationSourceRepublishInputsVersion || (claim.State != "executing" && claim.State != "quiescent") {
					return nil
				}
				if err := markSourceRepublishInspectionMode(ctx, tx, attempt); err != nil {
					return err
				}
				if err := replacePublicationExecutionClaim(ctx, tx, claim, guard); err != nil {
					return err
				}
				outcome = PublicationDeliverySourceRepublishRecovery
				return nil
			}
			if claim.State == "executing" && claim.BootUUID != guard.BootUUID {
				if version == PublicationSourceRepublishInputsVersion && attempt.SourceRepublishStart == nil {
					result, err := tx.NewRaw(`UPDATE track_publication_attempt SET resume_mode=?
						WHERE operation_id=? AND resume_mode=? AND `+publicationAttemptWithoutInstall, PublicationResumeModeInspectSourceRepublishTarget,
						guard.OperationID, PublicationResumeModePrepare).Exec(ctx)
					if err != nil {
						return fmt.Errorf("claim publication delivery: persist source-republish recovery mode: %w", err)
					}
					if affected, err := result.RowsAffected(); err != nil || affected != 1 {
						return fmt.Errorf("claim publication delivery: persist source-republish recovery mode: rows=%d err=%v", affected, err)
					}
					if err := replacePublicationExecutionClaim(ctx, tx, claim, guard); err != nil {
						return err
					}
					outcome = PublicationDeliverySourceRepublishRecovery
					return nil
				}
			}
			if _, err := tx.NewRaw(`UPDATE publication_execution_claim
					SET river_attempt=?, claim_uuid=?, boot_uuid=?, delivery_token=?, state='executing'
					WHERE operation_id=? AND application_attempt=?`, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID,
				guard.DeliveryToken, guard.OperationID, guard.ApplicationAttempt).Exec(ctx); err != nil {
				return fmt.Errorf("claim publication delivery: replace prior delivery: %w", err)
			}
			if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET stage='preparing', updated_at=now() WHERE id=? AND state='running'`), guard.OperationID).Exec(ctx); err != nil {
				return fmt.Errorf("claim publication delivery: restart operation preparation: %w", err)
			}
			if _, err := tx.NewRaw(`UPDATE track_publication_attempt SET phase='preparing' WHERE operation_id=?`, guard.OperationID).Exec(ctx); err != nil {
				return fmt.Errorf("claim publication delivery: restart attempt preparation: %w", err)
			}
			outcome = PublicationDeliveryAcquired
			if claim.State == "quiescent" && version == PublicationSourceRepublishInputsVersion &&
				attempt.ResumeMode == PublicationResumeModePrepare {
				outcome = PublicationDeliveryReprepare
			} else if claim.State == "executing" && claim.BootUUID != guard.BootUUID {
				outcome = PublicationDeliveryInterrupted
			}
			return nil
		}
		if ordinary != nil {
			return ErrOrdinaryPublicationInstallPending
		}
		// A running operation without its durable claim cannot safely be borrowed.
		if op.State != "queued" || attempt.Phase != "queued" {
			return nil
		}
		if sourceRepublishCandidateNeedsInspection(attempt) {
			if err := markSourceRepublishInspectionMode(ctx, tx, attempt); err != nil {
				return err
			}
		}
		if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget {
			version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
			if err != nil {
				return fmt.Errorf("claim publication delivery: read recovery input version: %w", err)
			}
			if version != PublicationSourceRepublishInputsVersion {
				return nil
			}
		}
		claim := PublicationExecutionClaim{
			OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt,
			RiverJobID: guard.RiverJobID, RiverAttempt: guard.RiverAttempt,
			ClaimUUID: guard.ClaimUUID, BootUUID: guard.BootUUID,
			DeliveryToken: guard.DeliveryToken, Epoch: guard.Epoch, State: "executing",
		}
		if _, err := tx.NewInsert().Model(&claim).Exec(ctx); err != nil {
			return fmt.Errorf("claim publication delivery: insert claim: %w", err)
		}
		if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget {
			if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='running', started_at=COALESCE(started_at, now()), updated_at=now() WHERE id=? AND state='queued'`), guard.OperationID).Exec(ctx); err != nil {
				return fmt.Errorf("claim publication delivery: start recovery operation: %w", err)
			}
			if _, err := tx.NewRaw(`UPDATE track_publication_attempt SET phase='preparing' WHERE operation_id=? AND phase='queued'`, guard.OperationID).Exec(ctx); err != nil {
				return fmt.Errorf("claim publication delivery: prepare recovery attempt: %w", err)
			}
			outcome = PublicationDeliverySourceRepublishRecovery
			return nil
		}
		if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='running', stage='preparing', started_at=COALESCE(started_at, now()), updated_at=now() WHERE id=? AND state='queued'`), guard.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("claim publication delivery: start operation: %w", err)
		}
		if _, err := tx.NewRaw(`UPDATE track_publication_attempt SET phase='preparing' WHERE operation_id=? AND phase='queued'`, guard.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("claim publication delivery: prepare publication attempt: %w", err)
		}
		outcome = PublicationDeliveryAcquired
		return nil
	})
	if err != nil {
		return PublicationDeliveryBlocked, err
	}
	return outcome, nil
}

func replacePublicationExecutionClaim(ctx context.Context, tx bun.Tx, old PublicationExecutionClaim, guard PublicationDeliveryGuard) error {
	result, err := tx.NewRaw(`UPDATE publication_execution_claim
		SET river_job_id=?, river_attempt=?, claim_uuid=?, boot_uuid=?, delivery_token=?, epoch=?, state='executing'
		WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=?
		AND boot_uuid=? AND delivery_token=? AND epoch=? AND state IN ('executing','quiescent')`,
		guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch,
		old.OperationID, old.ApplicationAttempt, old.RiverJobID, old.RiverAttempt, old.ClaimUUID,
		old.BootUUID, old.DeliveryToken, old.Epoch).Exec(ctx)
	if err != nil {
		return fmt.Errorf("claim publication delivery: acquire successor claim: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		return fmt.Errorf("claim publication delivery: acquire successor claim: rows=%d err=%v", affected, err)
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
		guard.CandidateGeneration == uuid.Nil || guard.ExpectedPositionID == uuid.Nil {
		return errInvalidPublicationDeliveryGuard
	}
	return nil
}

func publicationClaimMatches(claim PublicationExecutionClaim, guard PublicationDeliveryGuard) bool {
	return claim.OperationID == guard.OperationID && claim.ApplicationAttempt == guard.ApplicationAttempt &&
		claim.RiverJobID == guard.RiverJobID && claim.RiverAttempt == guard.RiverAttempt &&
		claim.ClaimUUID == guard.ClaimUUID && claim.BootUUID == guard.BootUUID &&
		claim.DeliveryToken == guard.DeliveryToken && claim.Epoch == guard.Epoch
}
