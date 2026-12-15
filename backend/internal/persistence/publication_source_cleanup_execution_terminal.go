package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Missing, untouched queued deliveries remain eligible for ordinary maintenance
// redelivery. A retained claim is never evidence that its writer has exited.
const publicationSourceCleanupExecutionTerminalFilter = `(
	(job.id IS NULL AND (op.state='running' OR op.started_at IS NOT NULL OR EXISTS (
		SELECT 1 FROM publication_execution_claim claim WHERE claim.operation_id=op.id)))
	OR (job.kind=op.kind AND job.queue=? AND job.args=jsonb_build_object('operation_id',op.id::text)
		AND job.state IN ('completed','cancelled','discarded'))
)`

// RecoverTerminalPublicationSourceCleanupExecutions settles the visible state of
// a stranded cleanup execution, never a cleanup request. A zero job ID catches
// up after reconnect. The listener cannot publish owner return or replay unlink.
func (repository *SetupManagerRepository) RecoverTerminalPublicationSourceCleanupExecutions(ctx context.Context, jobID int64) error {
	if jobID < 0 {
		return errors.New("recover terminal source cleanup execution: invalid job identity")
	}
	const batchSize = 128
	var after uuid.UUID
	for {
		var candidates []Operation
		err := repository.db.NewRaw(`SELECT op.id,op.kind,op.attempt,op.river_job_id
			FROM operation op LEFT JOIN river_job job ON job.id=op.river_job_id
			WHERE op.kind IN ('cleanup_publication_sources_v1','retry_publication_sources_v1')
			AND op.state IN ('queued','running') AND op.river_job_id IS NOT NULL
			AND op.id>? AND (?=0 OR op.river_job_id=?) AND `+publicationSourceCleanupExecutionTerminalFilter+`
			ORDER BY op.id LIMIT ?`, after, jobID, jobID, MaintenanceQueue, batchSize).Scan(ctx, &candidates)
		if err != nil {
			return fmt.Errorf("list terminal source cleanup executions: %w", err)
		}
		for _, candidate := range candidates {
			if err := repository.settleTerminalPublicationSourceCleanupExecution(ctx, candidate); err != nil {
				return fmt.Errorf("settle terminal source cleanup execution %s: %w", candidate.ID, err)
			}
			after = candidate.ID
		}
		if len(candidates) < batchSize {
			return nil
		}
	}
}

func (repository *SetupManagerRepository) settleTerminalPublicationSourceCleanupExecution(ctx context.Context, expected Operation) error {
	err := runPublicationSourceCleanupDeliveryTx(ctx, repository.db, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var operation Operation
		err := tx.NewSelect().Model(&operation).Where("id=?", expected.ID).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read source cleanup operation: %w", err)
		}
		if operation.Kind != expected.Kind || operation.Attempt != expected.Attempt ||
			!sameScanJobID(operation.RiverJobID, expected.RiverJobID) ||
			operation.State != "queued" && operation.State != "running" {
			return nil
		}
		witness, err := readPublicationSourceCleanupDeliveryWitness(ctx, tx, operation.ID)
		if err != nil {
			return fmt.Errorf("read terminal cleanup delivery witness: %w", err)
		}
		// An operator may have retried the terminal job after discovery.
		var riverState string
		var exactDelivery bool
		err = tx.NewRaw(`SELECT state,kind=? AND queue=? AND args=jsonb_build_object('operation_id',?::text)
			FROM river_job WHERE id=?`, operation.Kind, MaintenanceQueue, operation.ID, operation.RiverJobID).
			Scan(ctx, &riverState, &exactDelivery)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return fmt.Errorf("read source cleanup River job: %w", err)
		}
		if !missing && (!exactDelivery || riverState != "completed" && riverState != "cancelled" && riverState != "discarded") {
			return nil
		}
		var retainedClaim bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_execution_claim WHERE operation_id=?)`,
			operation.ID).Scan(ctx, &retainedClaim); err != nil {
			return fmt.Errorf("check retained source cleanup claim: %w", err)
		}
		unstarted := !retainedClaim && operation.State == "queued" && operation.StartedAt == nil
		if missing && unstarted {
			return nil
		}

		stage := "finished"
		safeError := "Source cleanup delivery ended before files could be removed."
		var releaseCount int64
		if operation.Kind == "cleanup_publication_sources_v1" && unstarted {
			releaseCount, err = countUnstartedTerminalSourceCleanupItems(ctx, tx, operation)
			if err != nil {
				return err
			}
			if releaseCount == 0 {
				unstarted = false
			}
		}
		if operation.Kind == "retry_publication_sources_v1" {
			// A terminal River row cannot unconsume a retry grant or supersede
			// the original recovery frontier. Leave the entire binding intact.
			stage = "cleanup_retry_recovery_required"
			safeError = "The source cleanup retry delivery ended; recovery remains blocked."
		} else if !unstarted {
			stage = "cleanup_recovery_required"
			safeError = "Source cleanup delivery ended without confirmed completion. Automatic source removal is blocked."
		}
		result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation o SET state='failed',stage=?,safe_error=?,finished_at=now(),updated_at=now()
			WHERE id=? AND kind=? AND state=? AND attempt=? AND river_job_id=?
			  AND (`+publicationSourceCleanupDeliveryWitnessSQL+`)=?::jsonb`), stage, safeError,
			operation.ID, operation.Kind, operation.State, operation.Attempt, operation.RiverJobID, witness).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail stranded source cleanup operation: %w", err)
		}
		if err := expectPublicationSourceCleanupWrite(result, 1); err != nil {
			return err
		}
		if releaseCount == 0 {
			return nil
		}
		result, err = tx.NewRaw(`DELETE FROM source_cleanup_owner s WHERE operation_id=?
			AND to_jsonb(s) IN (SELECT value FROM jsonb_array_elements(?::jsonb->'owners'))`, operation.ID, witness).Exec(ctx)
		if err != nil {
			return fmt.Errorf("release unstarted cleanup owners: %w", err)
		}
		if err := expectPublicationSourceCleanupWrite(result, releaseCount); err != nil {
			return err
		}
		result, err = tx.NewRaw(`DELETE FROM source_cleanup_item i WHERE operation_id=? AND state='queued'
			AND mutation_claim_uuid IS NULL AND mutation_started_at IS NULL AND mutation_completed_at IS NULL
			AND to_jsonb(i) IN (SELECT value FROM jsonb_array_elements(?::jsonb->'items'))`, operation.ID, witness).Exec(ctx)
		if err != nil {
			return fmt.Errorf("release unstarted cleanup items: %w", err)
		}
		return expectPublicationSourceCleanupWrite(result, releaseCount)
	})
	if errors.Is(err, errStalePublicationSourceCleanupWrite) {
		return nil
	}
	return err
}

func countUnstartedTerminalSourceCleanupItems(ctx context.Context, tx bun.Tx, operation Operation) (int64, error) {
	if operation.Stage != "queued" || operation.RiverJobID == nil {
		return 0, nil
	}
	var count int64
	if err := tx.NewRaw(`SELECT count(*) FROM source_cleanup_item i
		FULL JOIN source_cleanup_owner s ON s.item_id=i.id AND s.operation_id=i.operation_id
		WHERE COALESCE(i.operation_id,s.operation_id)=?
		HAVING bool_and(COALESCE(i.state='queued' AND i.mutation_claim_uuid IS NULL AND
			i.mutation_started_at IS NULL AND i.mutation_completed_at IS NULL AND s.application_attempt=? AND s.river_job_id=?,false))`,
		operation.ID, operation.Attempt, operation.RiverJobID).Scan(ctx, &count); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read unstarted terminal cleanup reservation: %w", err)
	}
	return count, nil
}
