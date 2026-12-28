package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Only automatically admitted provider refreshes always hand off a durable
// candidate before touching CURRENT. Neither a manual intent nor a refresh
// retaining a candidate can be retired by this rule.
func releaseSupersededPublicationRefresh(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (bool, error) {
	if !guard.validPendingUpdate() || guard.SupersededRefreshID == uuid.Nil {
		return false, ErrPublicationAdmissionConflict
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return false, err
	}
	snapshot, err := readPublicationRetrySnapshot(ctx, tx, guard.SupersededRefreshID)
	if err != nil {
		return false, missingPublicationRefreshRow(err)
	}
	attempt := snapshot.TrackPublicationAttempt
	if attempt.PositionID != guard.PositionID || attempt.Epoch != guard.OutputEpoch || snapshot.OrdinarySnapshot != "" || snapshot.PreparedSnapshot != "" {
		return false, nil
	}
	if attempt.PreparedCandidate != nil || attempt.ExpectedGeneration == nil || attempt.IntentKind != "rewrite" ||
		attempt.ExecutionStart != nil && attempt.ExecutionStart.NativeResult != nil {
		return false, nil
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return false, err
	}
	if input.ProviderTags == nil || input.ProviderTags.Refresh == nil || !publicationPreparedCandidateInput(attempt, input) ||
		input.ProviderTags.Refresh.ObservedGeneration <= 0 {
		return false, nil
	}
	observed := input.ProviderTags.Refresh.ObservedGeneration
	if input.ProviderTags.Refresh.MetadataRequestID != uuid.Nil {
		approval, err := readMetadataGuard(ctx, tx, attempt.PositionID)
		if err != nil {
			return false, err
		}
		if !approval.Matches(attempt.Epoch, attempt.PositionID, input.ProviderTags, input.DesiredTags) {
			return false, ErrPublicationAdmissionConflict
		}
	}
	if start := attempt.ExecutionStart; start != nil && start.Inputs.ProviderTags != nil && start.Inputs.ProviderTags.Refresh != nil {
		if start.Inputs.ProviderTags.Refresh.MetadataRequestID != input.ProviderTags.Refresh.MetadataRequestID ||
			start.Inputs.metadataSource() != input.metadataSource() {
			return false, ErrPublicationAdmissionConflict
		}
		observed = max(observed, start.Inputs.ProviderTags.Refresh.ObservedGeneration)
	}
	if observed >= guard.ObservedGeneration {
		return false, nil
	}
	var operation Operation
	if err := tx.NewSelect().Model(&operation).Where("id=?", attempt.OperationID).Scan(ctx); err != nil {
		return false, missingPublicationRefreshRow(err)
	}
	if operation.Kind != "publish_track_v1" || operation.State != "failed" {
		return false, nil
	}
	var job publicationRetryJob
	if operation.RiverJobID != nil {
		job, err = readPublicationRetryJob(ctx, tx, operation.ID, *operation.RiverJobID)
		if err != nil || job.State != "missing" && (!job.terminal() || !job.ArgsMatch) {
			return false, err
		}
	}
	var tools []uuid.UUID
	if err := tx.NewRaw(`SELECT installation_id FROM operation_tool_read_hold WHERE operation_id=?`, operation.ID).Scan(ctx, &tools); err != nil {
		return false, err
	}
	claim, err := readPublicationRetryClaim(ctx, tx, operation.ID)
	if err != nil || claim.RetrySnapshot != "" && (claim.State != "quiescent" || claim.ApplicationAttempt != operation.Attempt) {
		return false, err
	}
	// Consume the exact failed attempt, not the demand. A newer generation
	// must remain visible even if it arrives during namespace retirement.
	deleted, err := tx.ExecContext(ctx, `WITH released AS (
		DELETE FROM track_publication_attempt a USING publication_reconciliation_request r,publication_namespace_state ns
		WHERE a.operation_id=? AND to_jsonb(a)=?::jsonb AND ns.singleton AND ns.output_epoch=a.epoch
		AND r.output_epoch=a.epoch AND r.position_id=a.position_id AND r.requested_generation=?
		AND r.requested_generation>r.reconciled_generation AND `+publicationRefreshSupersedingDemand+`
		AND NOT EXISTS (SELECT FROM publication_ordinary_install_permit WHERE operation_id=a.operation_id)
		AND NOT EXISTS (SELECT FROM publication_prepared_install_permit WHERE operation_id=a.operation_id)
		RETURNING a.epoch,a.position_id`+wakeReleasedPublicationSQL, operation.ID, snapshot.RetrySnapshot, guard.ObservedGeneration)
	if err != nil {
		return false, err
	}
	if n, err := deleted.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	write := tx.NewUpdate().Model(&operation).
		Set("stage=?,tools_read_required=false,updated_at=now()", CurrentFirstPublicationReturnedStage).
		WherePK().Where("kind='publish_track_v1' AND state='failed' AND stage=? AND attempt=? AND updated_at=?",
		operation.Stage, operation.Attempt, operation.UpdatedAt).
		Where("river_job_id IS NOT DISTINCT FROM ?", operation.RiverJobID).
		Where(`COALESCE((SELECT to_jsonb(c)::text FROM publication_execution_claim c WHERE c.operation_id=operation.id),'')=?`, claim.RetrySnapshot)
	if operation.RiverJobID != nil {
		if job.State == "missing" {
			write.Where("NOT EXISTS (SELECT FROM river_job WHERE id=?)", job.ID)
		} else {
			write.Where("EXISTS (SELECT FROM river_job WHERE "+publicationRetryJobIdentity+")", job.identity(operation.ID)...)
		}
	}
	updated, err := execOperationUpdate(ctx, tx, write)
	if err := publicationRetryWrite(updated, err, 1, "retire failed provider refresh"); err != nil {
		return false, err
	}
	if err := claim.delete(ctx, tx); err != nil {
		return false, err
	}
	if len(tools) > 0 {
		removed, err := tx.ExecContext(ctx, `DELETE FROM operation_tool_read_hold WHERE operation_id=? AND installation_id IN (?)`, operation.ID, bun.List(tools))
		if err := publicationRetryWrite(removed, err, int64(len(tools)), "release superseded refresh tools"); err != nil {
			return false, err
		}
	}
	if err := releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt); err != nil {
		return false, fmt.Errorf("release superseded publication refresh reservation: %w", err)
	}
	err = validateSourceAnalysisOwnership(ctx, tx, attempt.OperationID)
	return err == nil, err
}

// Other settlement paths also wake work not visible in the deletion snapshot.
// Supersession only releases the pending refresh that authorized it.
const wakeReleasedPublicationSQL = `), advanced AS (` + advanceReleasedOwnersSQL + `)
SELECT pg_notify('` + PublicationReconciliationWakeChannel + `', r.epoch::text || ':' || r.position_id::text)
FROM released r
JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=r.epoch
JOIN publication_reconciliation_request q ON q.output_epoch=r.epoch AND q.position_id=r.position_id
WHERE q.requested_generation>q.reconciled_generation
AND EXISTS (SELECT 1 FROM publication_reconciliation_dirty_scope s
	WHERE s.output_epoch=r.epoch AND s.position_id=r.position_id)`

func missingPublicationRefreshRow(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
