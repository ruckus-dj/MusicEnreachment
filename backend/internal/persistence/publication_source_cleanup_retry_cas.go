package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

var errPublicationSourceCleanupRetryChanged = errors.New("publication source cleanup retry authority changed")

func requireCleanupRetryWrite(result sql.Result, expected int64, action string) error {
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: count changed rows: %w", action, err)
	}
	if count != expected {
		return fmt.Errorf("%s: matched %d of %d rows: %w", action, count, expected, errPublicationSourceCleanupRetryChanged)
	}
	return nil
}

const cleanupRetryClaimIdentity = `operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=?
	AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND epoch=? AND state=?`

func cleanupRetryClaimArguments(guard PublicationSourceCleanupDeliveryGuard, state string) []any {
	return []any{guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt,
		guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch, state}
}

const cleanupRetryGrantIdentity = `g.id=? AND g.recovery_operation_id=? AND g.original_operation_id=?
	AND g.original_application_attempt=? AND g.original_river_job_id=? AND g.original_claim_uuid=?
	AND g.position_id=? AND g.epoch=? AND g.publication_generation=? AND g.binding=?::jsonb
	AND g.frontier_revision IS NOT DISTINCT FROM ? AND g.consumed_application_attempt IS NOT DISTINCT FROM ?
	AND g.consumed_river_job_id IS NOT DISTINCT FROM ? AND g.consumed_claim_uuid IS NOT DISTINCT FROM ?`

func cleanupRetryGrantArguments(grant SourceCleanupExplicitRetry) []any {
	return []any{grant.ID, grant.RecoveryOperationID, grant.OriginalOperationID, grant.OriginalApplicationAttempt,
		grant.OriginalRiverJobID, grant.OriginalClaimUUID, grant.PositionID, grant.Epoch, grant.PublicationGeneration,
		string(grant.Binding), grant.FrontierRevision, grant.ConsumedApplicationAttempt, grant.ConsumedRiverJobID, grant.ConsumedClaimUUID}
}

// River's running row is checked when taking new authority, not when recording
// the outcome of an already-started one-shot native action.
const cleanupRetryJobRoute = `j.id=? AND j.attempt=? AND j.state='running' AND j.queue=?
	AND j.kind='retry_publication_sources_v1' AND j.args=jsonb_build_object('operation_id', ?::uuid)`

const cleanupRetryRunningJob = `EXISTS (SELECT 1 FROM river_job j WHERE ` + cleanupRetryJobRoute + `
	AND j.attempted_at IS NOT DISTINCT FROM ?)`

func cleanupRetryJobArguments(guard PublicationSourceCleanupDeliveryGuard, attemptedAt *time.Time) []any {
	return []any{guard.RiverJobID, guard.RiverAttempt, MaintenanceQueue, guard.OperationID, attemptedAt}
}

func readCleanupRetryRunningJob(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard) (*time.Time, bool, error) {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if tracked && (!stamp.Valid() || stamp.JobID != guard.RiverJobID || stamp.Attempt != guard.RiverAttempt) {
		return nil, false, nil
	}
	var attemptedAt *time.Time
	err := tx.NewRaw(`SELECT j.attempted_at FROM river_job j WHERE `+cleanupRetryJobRoute,
		guard.RiverJobID, guard.RiverAttempt, MaintenanceQueue, guard.OperationID).Scan(ctx, &attemptedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read running explicit cleanup retry delivery: %w", err)
	}
	if tracked && !samePublicationExecutionTime(attemptedAt, &stamp.AttemptedAt) {
		return nil, false, nil
	}
	return attemptedAt, true, nil
}

func cleanupRetryClaimMatchesContext(ctx context.Context, claim PublicationExecutionClaim, guard PublicationSourceCleanupDeliveryGuard) bool {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	return publicationSourceCleanupClaimMatches(claim, guard) && (!tracked ||
		stamp.Valid() && stamp.JobID == guard.RiverJobID && stamp.Attempt == guard.RiverAttempt &&
			samePublicationExecutionTime(claim.RiverAttemptedAt, &stamp.AttemptedAt))
}

const cleanupRetryExecutingOwner = `EXISTS (
	SELECT 1 FROM operation o JOIN source_cleanup_explicit_retry g ON g.recovery_operation_id=o.id
	WHERE o.id=? AND o.kind='retry_publication_sources_v1' AND o.state='running' AND o.stage='cleanup_retry_running'
		AND o.attempt=? AND o.river_job_id=? AND g.id=? AND g.position_id=? AND g.epoch=?
		AND o.input_snapshot @> jsonb_build_object('version',1,'position_id',g.position_id,
			'output_epoch',g.epoch,'original_operation_id',g.original_operation_id,'original_claim_uuid',g.original_claim_uuid)
		AND g.consumed_application_attempt=o.attempt AND g.consumed_river_job_id=o.river_job_id AND g.consumed_claim_uuid=?
		AND EXISTS (SELECT 1 FROM publication_execution_claim WHERE ` + cleanupRetryClaimIdentity + `
			AND (NOT ? OR river_attempted_at=?))
		AND NOT EXISTS (SELECT 1 FROM publication_execution_claim c WHERE c.operation_id=o.id AND c.application_attempt<>o.attempt))`

func cleanupRetryOwnerArguments(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, grantID uuid.UUID) []any {
	args := []any{guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, grantID, guard.PositionID, guard.Epoch, guard.ClaimUUID}
	args = append(args, cleanupRetryClaimArguments(guard, "executing")...)
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	var attemptedAt *time.Time
	if tracked && stamp.Valid() && stamp.JobID == guard.RiverJobID && stamp.Attempt == guard.RiverAttempt {
		attemptedAt = &stamp.AttemptedAt
	}
	return append(args, tracked, attemptedAt)
}
