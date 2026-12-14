package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// abandonFailedPublicationsForRoot retires only failed publication attempts
// whose retained source holds pin this root. The caller holds the output and
// source-root gates; all evidence and authority changes remain in that tx.
func abandonFailedPublicationsForRoot(ctx context.Context, tx bun.Tx, rootID uuid.UUID) error {
	// The caller holds the exclusive output gate. A source-free rewrite can
	// still depend on the root through its batch. Do not dismantle that batch
	// while another member can execute.
	var recheckRows []struct {
		ID      uuid.UUID
		Witness string
		Members string
	}
	if err := tx.NewRaw(`SELECT r.id,to_jsonb(r)::text AS witness,
		COALESCE((SELECT jsonb_agg(to_jsonb(m) ORDER BY m.operation_id)
			FROM matching_local_recheck_publication m WHERE m.recheck_id=r.id),'[]'::jsonb)::text AS members
		FROM matching_local_recheck r
		WHERE r.state='publishing' AND EXISTS (
			SELECT 1 FROM matching_local_recheck_source s WHERE s.recheck_id=r.id AND s.source_root_id=?
		) ORDER BY r.id`, rootID).Scan(ctx, &recheckRows); err != nil {
		return err
	}
	rechecks := make([]uuid.UUID, 0, len(recheckRows))
	for _, recheck := range recheckRows {
		rechecks = append(rechecks, recheck.ID)
	}
	var members []publicationMatchingRecheckMember
	if len(rechecks) != 0 {
		if err := tx.NewRaw(`SELECT * FROM matching_local_recheck_publication
			WHERE recheck_id IN (?) ORDER BY operation_id`, bun.List(rechecks)).Scan(ctx, &members); err != nil {
			return err
		}
		for _, member := range members {
			if member.CommittedAt != nil {
				continue
			}
			if _, err := readMatchingRecheckAbandonmentDelivery(ctx, tx, member, false); err != nil {
				if errors.Is(err, ErrPublicationAdmissionConflict) {
					return ErrSourceRootActiveScan
				}
				return err
			}
		}
	}
	byOperation := make(map[uuid.UUID]publicationMatchingRecheckMember, len(members))
	for _, member := range members {
		if member.CommittedAt == nil {
			byOperation[member.OperationID] = member
		}
	}
	var operations []uuid.UUID
	if err := tx.NewRaw(`SELECT op.id FROM operation op
		WHERE op.kind='publish_track_v1' AND op.state='failed' AND (
			EXISTS (SELECT 1 FROM publication_source_hold h WHERE h.operation_id=op.id AND h.source_root_id=?)
			OR EXISTS (SELECT 1 FROM matching_local_recheck_publication m WHERE m.operation_id=op.id
				AND m.recheck_id IN (?) AND m.committed_at IS NULL)
		)
		ORDER BY op.id`, rootID, bun.List(rechecks)).Scan(ctx, &operations); err != nil {
		return err
	}
	for _, recheck := range recheckRows {
		// Keep all CURRENT rows (including committed different-path members and
		// their predecessors); the confirmed removal must not schedule cleanup.
		removed, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck
			WHERE id=? AND to_jsonb(matching_local_recheck)=?::jsonb AND `+publicationRecheckWithoutInstall+`
			AND COALESCE((SELECT jsonb_agg(to_jsonb(m) ORDER BY m.operation_id)
				FROM matching_local_recheck_publication m WHERE m.recheck_id=matching_local_recheck.id),'[]'::jsonb)=?::jsonb`,
			recheck.ID, recheck.Witness, recheck.Members)
		if err != nil {
			return err
		}
		if removed != 1 {
			return ErrSourceRootActiveScan
		}
	}
	if len(operations) == 0 {
		return nil
	}
	var cleanupOwner bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_cleanup_owner WHERE source_root_id=?)`, rootID).Scan(ctx, &cleanupOwner); err != nil {
		return err
	}
	if cleanupOwner {
		return fmt.Errorf("source cleanup ownership blocks publication abandonment")
	}
	// Confirmed root-wide removal retains the caller's exclusive reset boundary.
	// Its evidence is observed without locking unrelated publication inputs.
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return err
	}
	var attempts []struct {
		TrackPublicationAttempt
		Witness string
	}
	if err := tx.NewRaw(`SELECT a.*,to_jsonb(a)::text AS witness FROM track_publication_attempt a
		WHERE a.operation_id IN (?) ORDER BY a.position_id,a.operation_id`, bun.List(operations)).Scan(ctx, &attempts); err != nil {
		return err
	}
	if len(attempts) != len(operations) {
		return fmt.Errorf("failed publication source hold has no matching attempt")
	}
	var opRows []struct {
		Operation
		Witness string
	}
	if err := tx.NewRaw(`SELECT o.*,to_jsonb(o)::text AS witness FROM operation o
		WHERE o.id IN (?) ORDER BY o.id`, bun.List(operations)).Scan(ctx, &opRows); err != nil {
		return err
	}
	jobs, err := readRootAbandonmentJobs(ctx, tx, operations)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.State == "running" {
			return fmt.Errorf("publication delivery is still running")
		}
	}
	var claims []struct {
		PublicationExecutionClaim
		Witness string
	}
	if err := tx.NewRaw(`SELECT c.*,to_jsonb(c)::text AS witness FROM publication_execution_claim c
		WHERE c.operation_id IN (?) ORDER BY c.operation_id,c.application_attempt`, bun.List(operations)).Scan(ctx, &claims); err != nil {
		return err
	}
	holdWitnesses := make(map[uuid.UUID]string, len(attempts))
	coverWitnesses := make(map[uuid.UUID]string, len(attempts))
	for _, attempt := range attempts {
		if attempt.Epoch != epoch {
			return fmt.Errorf("publication attempt epoch is not current")
		}
		var nativeInstallPending bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM publication_ordinary_install_permit WHERE epoch=? AND (position_id=? OR predecessor_position_id=?)
		)`, epoch, attempt.PositionID, attempt.PositionID).Scan(ctx, &nativeInstallPending); err != nil {
			return fmt.Errorf("check abandoned ordinary publication installation: %w", err)
		}
		if nativeInstallPending {
			return ErrOrdinaryPublicationInstallPending
		}
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=?
		)`, attempt.OperationID).Scan(ctx, &nativeInstallPending); err != nil {
			return fmt.Errorf("check abandoned publication install authority: %w", err)
		}
		if nativeInstallPending {
			return ErrPreparedPublicationInstallPending
		}
		var operation *Operation
		for i := range opRows {
			if opRows[i].ID == attempt.OperationID {
				operation = &opRows[i].Operation
				break
			}
		}
		if operation == nil || operation.Kind != "publish_track_v1" || operation.State != "failed" || operation.RiverJobID == nil {
			return fmt.Errorf("publication operation is not failed")
		}
		var currentJob rootAbandonmentJob
		var exactJobs []rootAbandonmentJob
		member, isRecheck := byOperation[attempt.OperationID]
		for _, job := range jobs {
			if job.ID == *operation.RiverJobID {
				currentJob = job
			}
			if job.ID == *operation.RiverJobID || job.OperationID == attempt.OperationID.String() {
				exactJobs = append(exactJobs, job)
			}
		}
		if currentJob.ID == 0 && !isRecheck {
			return sql.ErrNoRows
		}
		if isRecheck {
			// A batch member was inspected before the batch receipt was
			// removed. Never cancel a newly active member as standalone work.
			for _, job := range exactJobs {
				if job.OperationID != attempt.OperationID.String() || job.FinalizedAt == nil || !job.terminal() {
					return ErrSourceRootActiveScan
				}
			}
		}
		version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
		if err != nil {
			return fmt.Errorf("read failed publication frozen input version: %w", err)
		}
		var republishReturnEvidence json.RawMessage
		if version == PublicationSourceRepublishInputsVersion && operation.Stage == "source_republish_recovery_required" {
			input, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil || input.SourceRepublish == nil || attempt.IntentKind != "audio" ||
				attempt.ExpectedGeneration == nil || input.SourceRepublish.Current.Generation != *attempt.ExpectedGeneration ||
				input.SourceRepublish.SourceAuthority.PositionID != attempt.PositionID ||
				input.SourceRepublish.SourceAuthority.PublicationEpoch != attempt.Epoch ||
				input.SourceRepublish.SourceAuthority.PublicationGeneration != *attempt.ExpectedGeneration {
				return fmt.Errorf("interrupted source-republish frozen identity is invalid")
			}
			if operation.SafeError == nil || *operation.SafeError == "" || operation.FinishedAt == nil || operation.FinishedAt.IsZero() ||
				operation.Attempt <= 0 || currentJob.ID != *operation.RiverJobID || currentJob.Kind != "publish_track_v1" {
				return fmt.Errorf("interrupted source-republish operation is not durably failed")
			}
			var operationClaims []int
			for i := range claims {
				if claims[i].OperationID == attempt.OperationID {
					operationClaims = append(operationClaims, i)
				}
			}
			if len(operationClaims) != 1 {
				return fmt.Errorf("interrupted source republish does not have one retained execution claim")
			}
			claim := &claims[operationClaims[0]]
			if (claim.State != "recovery_required" && claim.State != "quiescent") || claim.ApplicationAttempt != operation.Attempt || claim.RiverJobID != *operation.RiverJobID ||
				claim.Epoch != attempt.Epoch || claim.RiverAttempt <= 0 || claim.ClaimUUID == uuid.Nil || claim.BootUUID == uuid.Nil || claim.DeliveryToken == "" {
				return fmt.Errorf("interrupted source-republish claim does not match retained authority")
			}
			originalClaim, err := json.Marshal(struct {
				OperationID        uuid.UUID `json:"operation_id"`
				ApplicationAttempt int       `json:"application_attempt"`
				RiverJobID         int64     `json:"river_job_id"`
				RiverAttempt       int       `json:"river_attempt"`
				ClaimUUID          uuid.UUID `json:"claim_uuid"`
				BootUUID           uuid.UUID `json:"boot_uuid"`
				DeliveryToken      string    `json:"delivery_token"`
				Epoch              uuid.UUID `json:"epoch"`
				State              string    `json:"state"`
			}{claim.OperationID, claim.ApplicationAttempt, claim.RiverJobID, claim.RiverAttempt, claim.ClaimUUID,
				claim.BootUUID, claim.DeliveryToken, claim.Epoch, claim.State})
			if err != nil {
				return fmt.Errorf("encode interrupted source-republish claim evidence: %w", err)
			}
			if len(exactJobs) != 1 || exactJobs[0].ID != claim.RiverJobID || exactJobs[0].Kind != (publication.TrackArgs{}).Kind() ||
				exactJobs[0].Attempt < claim.RiverAttempt || exactJobs[0].ID != *operation.RiverJobID ||
				!exactJobs[0].terminal() {
				return fmt.Errorf("interrupted source-republish River delivery is not exactly finalized")
			}
			type terminalRiverDelivery struct {
				ID      int64  `json:"id"`
				Kind    string `json:"kind"`
				Attempt int    `json:"attempt"`
				State   string `json:"state"`
			}
			republishReturnEvidence, err = json.Marshal(struct {
				OriginalClaim json.RawMessage       `json:"original_claim"`
				TerminalJob   terminalRiverDelivery `json:"terminal_job"`
			}{
				OriginalClaim: originalClaim,
				TerminalJob:   terminalRiverDelivery{ID: exactJobs[0].ID, Kind: exactJobs[0].Kind, Attempt: exactJobs[0].Attempt, State: exactJobs[0].State},
			})
			if err != nil {
				return fmt.Errorf("encode interrupted source-republish return evidence: %w", err)
			}
			if claim.State == "recovery_required" {
				err := tx.NewRaw(`UPDATE publication_execution_claim c SET state='quiescent'
					WHERE c.operation_id=? AND c.application_attempt=? AND to_jsonb(c)=?::jsonb
					AND EXISTS (SELECT 1 FROM river_job j WHERE j.id=? AND to_jsonb(j)=?::jsonb)
					RETURNING to_jsonb(c)::text`,
					claim.OperationID, claim.ApplicationAttempt, claim.Witness, currentJob.ID, currentJob.Witness).Scan(ctx, &claim.Witness)
				if errors.Is(err, sql.ErrNoRows) {
					return errPublicationDeliveryChanged
				}
				if err != nil {
					return fmt.Errorf("settle finalized interrupted source-republish claim: %w", err)
				}
				claim.State = "quiescent"
			}
		}
		var hasClaim bool
		claimEvidence := make([]json.RawMessage, 0)
		for _, claim := range claims {
			if claim.OperationID != attempt.OperationID {
				continue
			}
			if claim.State != "quiescent" || claim.Epoch != attempt.Epoch {
				return fmt.Errorf("publication delivery claim has not been returned")
			}
			hasClaim = hasClaim || claim.ApplicationAttempt == operation.Attempt && claim.RiverJobID == *operation.RiverJobID
			claimEvidence = append(claimEvidence, json.RawMessage(claim.Witness))
		}
		if !hasClaim && (len(claimEvidence) != 0 || attempt.Phase != "queued" || operation.StartedAt != nil) {
			return fmt.Errorf("publication delivery claim has not been returned")
		}
		// Keep exact operation-identity blockers for dependencies not retired by
		// this graph; unrelated cleanup at the same position is not authority.
		var unsupported bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM source_cleanup_item WHERE operation_id=?
			UNION ALL
			SELECT 1 FROM obsolete_publication_output_cleanup WHERE operation_id=?
		)`, attempt.OperationID, attempt.OperationID).Scan(ctx, &unsupported); err != nil {
			return err
		}
		if unsupported {
			return fmt.Errorf("publication has unsupported cleanup dependencies")
		}
		var holdRowsText, coverRowsText, claimRowsText, reservationRowsText, currentRowsText, currentPublicationText string
		if err := tx.NewRaw(`SELECT COALESCE(jsonb_agg(to_jsonb(h) ORDER BY h.operation_id),'[]'::jsonb)::text
			FROM publication_source_hold h WHERE h.operation_id=?`, attempt.OperationID).Scan(ctx, &holdRowsText); err != nil {
			return err
		}
		holdWitnesses[attempt.OperationID] = holdRowsText
		if err := tx.NewRaw(`SELECT COALESCE(jsonb_agg(to_jsonb(c)),'[]'::jsonb)::text FROM publication_attempt_cover_input c WHERE c.operation_id=?`, attempt.OperationID).Scan(ctx, &coverRowsText); err != nil {
			return err
		}
		coverWitnesses[attempt.OperationID] = coverRowsText
		if err := tx.NewRaw(`SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY c.id),'[]'::jsonb)::text
			FROM publication_namespace_claim c WHERE c.epoch=? AND c.id IN (
				SELECT r.namespace_claim_id FROM publication_namespace_reservation r
				WHERE r.position_id=? AND r.generation=?)`, attempt.Epoch, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &claimRowsText); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id),'[]'::jsonb)::text
			FROM publication_namespace_reservation r WHERE r.position_id=? AND r.generation=?`, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &reservationRowsText); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id),'[]'::jsonb)::text
			FROM publication_namespace_reservation r JOIN track_publication p
			ON p.position_id=r.position_id AND p.generation=r.generation
			WHERE r.position_id=? AND p.epoch=?`, attempt.PositionID, attempt.Epoch).Scan(ctx, &currentRowsText); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT COALESCE((SELECT to_jsonb(p)::text FROM track_publication p
			WHERE p.position_id=? AND p.epoch=?),'null')`, attempt.PositionID, attempt.Epoch).Scan(ctx, &currentPublicationText); err != nil {
			return err
		}
		var namespaceIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT r.namespace_claim_id FROM publication_namespace_reservation r
			WHERE r.position_id=? AND r.generation=? ORDER BY r.namespace_claim_id`, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &namespaceIDs); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var operationEvidence string
		for _, row := range opRows {
			if row.ID == attempt.OperationID {
				operationEvidence = row.Witness
				break
			}
		}
		evidenceFields := map[string]json.RawMessage{
			"operation": json.RawMessage(operationEvidence), "attempt": json.RawMessage(attempt.Witness),
			"source_holds": json.RawMessage(holdRowsText), "cover_input": json.RawMessage(coverRowsText),
			"namespace_claims": json.RawMessage(claimRowsText), "candidate_reservations": json.RawMessage(reservationRowsText),
			"current_reservations": json.RawMessage(currentRowsText), "current_publication": json.RawMessage(currentPublicationText),
			"execution_claims": mustPublicationJSON(claimEvidence),
		}
		if len(republishReturnEvidence) != 0 {
			evidenceFields["source_republish_return"] = republishReturnEvidence
		}
		if isRecheck {
			receipt, err := json.Marshal(member)
			if err != nil {
				return fmt.Errorf("encode abandoned matching recheck member: %w", err)
			}
			evidenceFields["matching_recheck_member"] = receipt
			if member.SamePath {
				// This file claim still belongs to CURRENT, not to the
				// abandoned candidate. Keep it out of the archive's live
				// namespace protection and remove only the candidate hold.
				before := len(namespaceIDs)
				namespaceIDs = withoutMatchingRecheckPredecessorClaim(namespaceIDs, *member.PredecessorClaimID)
				result, err := tx.NewRaw(`DELETE FROM publication_namespace_reservation r
					WHERE namespace_claim_id=? AND position_id=? AND generation=? AND ?::jsonb @> jsonb_build_array(to_jsonb(r))`,
					*member.PredecessorClaimID, member.PositionID, member.CandidateGeneration, reservationRowsText).Exec(ctx)
				if err != nil {
					return err
				}
				if err := checkPublicationRecoveryMutation(result, int64(before-len(namespaceIDs)), "retire matching candidate reservation"); err != nil {
					return err
				}
			}
		}
		evidence, err := json.Marshal(evidenceFields)
		if err != nil {
			return fmt.Errorf("encode publication abandonment evidence: %w", err)
		}
		// The receipt outlives the attempt and is never revised by root cleanup.
		result, err := tx.ExecContext(ctx, `INSERT INTO publication_root_abandonment
			(operation_id,root_id,epoch,position_id,candidate_generation,namespace_claim_ids,evidence)
			VALUES (?,?,?,?,?,?::uuid[],?::jsonb) ON CONFLICT DO NOTHING`, attempt.OperationID, rootID, attempt.Epoch, attempt.PositionID,
			attempt.CandidateGeneration, uuidArray(namespaceIDs), string(evidence))
		if err != nil {
			return err
		}
		if err := checkPublicationRecoveryMutation(result, 1, "archive abandoned publication"); err != nil {
			return err
		}
	}
	if err := cancelRootAbandonmentJobs(ctx, tx, operations, jobs); err != nil {
		return err
	}
	for _, claim := range claims {
		result, err := tx.NewRaw(`DELETE FROM publication_execution_claim c
			WHERE operation_id=? AND application_attempt=? AND state='quiescent' AND to_jsonb(c)=?::jsonb`,
			claim.OperationID, claim.ApplicationAttempt, claim.Witness).Exec(ctx)
		if err != nil {
			return err
		}
		if err := checkPublicationRecoveryMutation(result, 1, "retire abandoned execution claim"); err != nil {
			return err
		}
	}
	for _, attempt := range attempts {
		holdWitness := holdWitnesses[attempt.OperationID]
		_, isRecheck := byOperation[attempt.OperationID]
		var holdCount int64
		if holdWitness != "[]" {
			holdCount = 1
		} else if !isRecheck {
			return errPublicationDeliveryChanged
		}
		result, err := tx.NewRaw(`DELETE FROM publication_source_hold h WHERE operation_id=?
			AND (? OR h.source_root_id=?) AND ?::jsonb @> jsonb_build_array(to_jsonb(h))`+holdReleaseWakeSQL,
			attempt.OperationID, isRecheck, rootID, holdWitness).Exec(ctx)
		if err != nil {
			return err
		}
		if err := checkPublicationRecoveryMutation(result, holdCount, "retire abandoned publication source hold"); err != nil {
			return err
		}
		result, err = tx.NewRaw(`WITH released AS (
			DELETE FROM track_publication_attempt a WHERE operation_id=? AND to_jsonb(a)=?::jsonb
			AND EXISTS (SELECT 1 FROM publication_namespace_state n WHERE n.singleton AND n.output_epoch=a.epoch)
			AND NOT EXISTS (SELECT 1 FROM publication_ordinary_install_permit p
				WHERE p.epoch=a.epoch AND (p.position_id=a.position_id OR p.predecessor_position_id=a.position_id))
			AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit p WHERE p.operation_id=a.operation_id)
			AND COALESCE((SELECT jsonb_agg(to_jsonb(c)) FROM publication_attempt_cover_input c
				WHERE c.operation_id=a.operation_id),'[]'::jsonb)=?::jsonb
			RETURNING position_id) `+advanceReleasedOwnersSQL,
			attempt.OperationID, attempt.Witness, coverWitnesses[attempt.OperationID]).Exec(ctx)
		if err != nil {
			return err
		}
		if err := checkPublicationRecoveryMutation(result, 1, "retire abandoned publication attempt"); err != nil {
			return err
		}
		if err := NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID); err != nil {
			return err
		}
	}
	if err := checkRootAbandonmentJobs(ctx, tx, operations, jobs); err != nil {
		return err
	}
	for _, op := range opRows {
		result, err := tx.NewRaw(operationWriteSQL(`DELETE FROM operation o WHERE id=? AND to_jsonb(o)=?::jsonb
			AND NOT EXISTS (SELECT 1 FROM publication_execution_claim c WHERE c.operation_id=o.id)
			AND NOT EXISTS (SELECT 1 FROM publication_source_hold h WHERE h.operation_id=o.id)
			AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.operation_id=o.id)
			AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind IN (?,?)
				AND (j.id=o.river_job_id OR j.args->>'operation_id'=o.id::text)
				AND j.state NOT IN ('completed','cancelled','discarded'))
			AND NOT EXISTS (SELECT 1 FROM source_cleanup_item s WHERE s.operation_id=o.id)
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup c WHERE c.operation_id=o.id)`),
			op.ID, op.Witness, (publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind()).Exec(ctx)
		if err != nil {
			return err
		}
		if err := checkPublicationRecoveryMutation(result, 1, "retire abandoned publication operation"); err != nil {
			return err
		}
	}
	return nil
}

type rootAbandonmentJob struct {
	ID          int64
	Kind        string
	State       string
	Attempt     int
	OperationID string
	FinalizedAt *time.Time
	Witness     string
}

func (job rootAbandonmentJob) terminal() bool {
	return job.State == "completed" || job.State == "cancelled" || job.State == "discarded"
}

func readRootAbandonmentJobs(ctx context.Context, tx bun.Tx, operations []uuid.UUID) ([]rootAbandonmentJob, error) {
	var jobs []rootAbandonmentJob
	err := tx.NewRaw(`SELECT job.id,job.kind,job.state,job.attempt,job.finalized_at,
		COALESCE(job.args->>'operation_id','') AS operation_id,to_jsonb(job)::text AS witness
		FROM river_job job WHERE job.kind IN (?,?)
		AND EXISTS (SELECT 1 FROM operation op WHERE op.id IN (?)
			AND (op.river_job_id=job.id OR job.args->>'operation_id'=op.id::text))
		ORDER BY job.id`, (publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind(), bun.List(operations)).Scan(ctx, &jobs)
	return jobs, err
}

func cancelRootAbandonmentJobs(ctx context.Context, tx bun.Tx, operations []uuid.UUID, jobs []rootAbandonmentJob) error {
	for i := range jobs {
		job := &jobs[i]
		switch job.State {
		case "available", "pending", "retryable", "scheduled":
			err := tx.NewRaw(`UPDATE river_job j SET state='cancelled',finalized_at=now()
				WHERE j.id=? AND to_jsonb(j)=?::jsonb RETURNING to_jsonb(j)::text`, job.ID, job.Witness).Scan(ctx, &job.Witness)
			if errors.Is(err, sql.ErrNoRows) {
				return errPublicationDeliveryChanged
			}
			if err != nil {
				return fmt.Errorf("cancel abandoned publication delivery: %w", err)
			}
		}
	}
	return checkRootAbandonmentJobs(ctx, tx, operations, jobs)
}

func checkRootAbandonmentJobs(ctx context.Context, tx bun.Tx, operations []uuid.UUID, expected []rootAbandonmentJob) error {
	jobs, err := readRootAbandonmentJobs(ctx, tx, operations)
	if err != nil {
		return err
	}
	if len(jobs) != len(expected) {
		return errPublicationDeliveryChanged
	}
	for i, job := range jobs {
		if job.ID != expected[i].ID || job.Witness != expected[i].Witness || !job.terminal() {
			return errPublicationDeliveryChanged
		}
	}
	return nil
}

func withoutMatchingRecheckPredecessorClaim(ids []uuid.UUID, predecessor uuid.UUID) []uuid.UUID {
	remaining := ids[:0]
	for _, id := range ids {
		if id != predecessor {
			remaining = append(remaining, id)
		}
	}
	return remaining
}

// MarkPublicationDeliveryReturned records that the exact delivery owner has
// stopped using its native inputs. It checks retained ownership, not a running
// operation, a retained River row, or current-generation authority.
func (repository *SetupManagerRepository) MarkPublicationDeliveryReturned(ctx context.Context, guard PublicationDeliveryGuard) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	// The callback can outlive River retention. Only the exact writer has
	// stopped: this says nothing about rename. An outstanding install permit
	// still owns the workspace and requires inspection, not a private retry.
	result, err := repository.db.ExecContext(ctx, `UPDATE publication_execution_claim c SET state='quiescent'
		FROM track_publication_attempt a JOIN operation o ON o.id=a.operation_id
		WHERE c.operation_id=? AND c.application_attempt=? AND c.state='executing'
		AND c.river_job_id=? AND c.river_attempt=? AND c.river_attempted_at IS NOT DISTINCT FROM ?
		AND c.claim_uuid=? AND c.boot_uuid=? AND c.delivery_token=? AND c.epoch=?
		AND o.id=c.operation_id AND o.kind='publish_track_v1' AND o.attempt=c.application_attempt
		AND o.river_job_id=c.river_job_id AND a.epoch=c.epoch AND a.position_id=? AND a.candidate_generation=?`,
		guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.RiverAttemptedAt,
		guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch, guard.ExpectedPositionID, guard.CandidateGeneration)
	if err != nil {
		return fmt.Errorf("return publication delivery: record quiescence: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("return publication delivery: check quiescence: %w", err)
	}
	if n > 1 {
		return fmt.Errorf("return publication delivery: changed %d claims", n)
	}
	return nil // Zero is a stale or already returned callback.
}

// CheckPublicationTargetReplacement permits replacement unless the exact
// frozen target is held only by an archived, non-CURRENT publication claim.
func (repository *SetupManagerRepository) CheckPublicationTargetReplacement(ctx context.Context, guard PublicationDeliveryGuard, relativePath string) (bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil || relativePath == "" {
		return false, errInvalidPublicationDeliveryGuard
	}
	var allowed bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		crossNamespaceAdoption, err := publicationMatchingRecheckCrossPositionNamespaceAdoption(ctx, tx, guard.OperationID)
		if err != nil {
			return fmt.Errorf("check publication target replacement: read matching recheck namespace authority: %w", err)
		}
		if crossNamespaceAdoption {
			if err := lockMatchingRecheckOperationRetirement(ctx, tx, guard.OperationID, guard.Epoch); err != nil {
				return fmt.Errorf("check publication target replacement: guard predecessor retirement: %w", err)
			}
		}
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, "check publication target replacement", true)
		if err != nil {
			return err
		}
		if snapshot == nil {
			return fmt.Errorf("check publication target replacement: stale delivery guard")
		}
		attempt := &snapshot.Attempt
		version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
		if err != nil {
			return fmt.Errorf("check publication target replacement: read frozen input version: %w", err)
		}
		if version == PublicationSourceRepublishInputsVersion {
			input, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil {
				return fmt.Errorf("check publication target replacement: decode source-republish inputs: %w", err)
			}
			var manifest struct {
				Version int                        `json:"version"`
				Nodes   []PublicationNamespaceNode `json:"nodes"`
			}
			if decodeStrictJSON(attempt.NamespaceManifest, &manifest) != nil || manifest.Version != 1 || validatePublicationManifest(manifest.Nodes) != nil {
				return fmt.Errorf("check publication target replacement: invalid source-republish namespace manifest: %w", ErrPublicationAdmissionConflict)
			}
			var targetPath string
			for _, node := range manifest.Nodes {
				if node.NodeKind != "file" {
					continue
				}
				if targetPath != "" {
					return fmt.Errorf("check publication target replacement: ambiguous source-republish destination: %w", ErrPublicationAdmissionConflict)
				}
				targetPath = node.RelativePath
			}
			if !validSourceRepublishPreparation(input) || input.SourceRepublish == nil || attempt.ExpectedGeneration == nil ||
				*attempt.ExpectedGeneration != input.SourceRepublish.Current.Generation ||
				targetPath == "" || relativePath != targetPath {
				return fmt.Errorf("check publication target replacement: source-republish target differs from frozen manifest destination")
			}
			if _, err := checkSourceRepublishAttemptNamespace(ctx, tx, attempt, input); err != nil {
				return fmt.Errorf("check publication target replacement: validate source-republish CURRENT namespace: %w", err)
			}
		}
		if crossNamespaceAdoption {
			// Same native path only: the destination installs over the exact
			// predecessor CURRENT. The receipt, not the path text, is the
			// authority, and it must remain retirable by this member.
			member, err := readMatchingRecheckNamespaceMember(ctx, tx, attempt.OperationID)
			if err != nil {
				return fmt.Errorf("check publication target replacement: read matching recheck receipt: %w", err)
			}
			if member == nil || !member.SamePath {
				return fmt.Errorf("check publication target replacement: namespace adoption receipt changed: %w", ErrPublicationAdmissionConflict)
			}
			if err := validateMatchingRecheckNamespaceReplacementTx(ctx, tx, attempt, member, relativePath); err != nil {
				return fmt.Errorf("check publication target replacement: %w", err)
			}
		}
		var pathMatches bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_namespace_reservation r
			JOIN publication_namespace_claim c ON c.id=r.namespace_claim_id
			WHERE r.position_id=? AND r.generation=? AND c.relative_path=?)`,
			attempt.PositionID, attempt.CandidateGeneration, relativePath).Scan(ctx, &pathMatches); err != nil {
			return err
		}
		if !pathMatches {
			return fmt.Errorf("check publication target replacement: target differs from frozen namespace")
		}
		var abandoned bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_root_abandonment a
			JOIN publication_namespace_claim c ON c.id=ANY(a.namespace_claim_ids)
			WHERE c.epoch=? AND c.relative_path=? AND NOT EXISTS (
				SELECT 1 FROM track_publication p JOIN publication_namespace_reservation r
				ON r.position_id=p.position_id AND r.generation=p.generation
				WHERE p.position_id=a.position_id AND p.epoch=a.epoch
				AND r.namespace_claim_id=c.id))`, attempt.Epoch, relativePath).Scan(ctx, &abandoned); err != nil {
			return err
		}
		allowed = !abandoned
		return nil
	})
	return allowed, err
}
