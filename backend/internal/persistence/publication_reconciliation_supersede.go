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
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`).Scan(ctx, &epoch); err != nil || epoch != guard.OutputEpoch {
		return false, err
	}
	var position uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE`, guard.PositionID).Scan(ctx, &position); err != nil {
		return false, missingPublicationRefreshRow(err)
	}
	attempt := new(TrackPublicationAttempt)
	err := tx.NewSelect().Model(attempt).Where("operation_id=? AND position_id=? AND epoch=?",
		guard.SupersededRefreshID, position, epoch).For("UPDATE").Scan(ctx)
	if err != nil {
		return false, missingPublicationRefreshRow(err)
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
	if start := attempt.ExecutionStart; start != nil && start.Inputs.ProviderTags != nil && start.Inputs.ProviderTags.Refresh != nil {
		observed = max(observed, start.Inputs.ProviderTags.Refresh.ObservedGeneration)
	}
	if observed >= guard.ObservedGeneration {
		return false, nil
	}
	var operation Operation
	if err := tx.NewSelect().Model(&operation).Where("id=?", attempt.OperationID).For("UPDATE").Scan(ctx); err != nil {
		return false, missingPublicationRefreshRow(err)
	}
	if operation.Kind != "publish_track_v1" || operation.State != "failed" {
		return false, nil
	}
	if operation.RiverJobID != nil {
		var state string
		err := tx.NewRaw(`SELECT state FROM river_job WHERE id=? FOR UPDATE`, *operation.RiverJobID).Scan(ctx, &state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil && state != "discarded" && state != "cancelled" && state != "completed" {
			return false, nil
		}
	}
	var busy bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=? AND state<>'quiescent')`,
		attempt.OperationID).Scan(ctx, &busy); err != nil || busy {
		return false, err
	}
	found, err := lockPublicationReconciliationRequest(ctx, tx, epoch, position)
	if err != nil || !found {
		return false, err
	}
	var pending bool
	if err := tx.NewRaw(`SELECT r.requested_generation=? AND r.requested_generation>r.reconciled_generation
		AND `+publicationRefreshSupersedingDemand+`
		FROM publication_reconciliation_request r
		JOIN track_publication_attempt a ON a.operation_id=? AND a.position_id=r.position_id
		WHERE r.output_epoch=? AND r.position_id=?`,
		guard.ObservedGeneration, attempt.OperationID, epoch, position).Scan(ctx, &pending); err != nil || !pending {
		return false, err
	}
	for _, query := range []string{
		`DELETE FROM publication_execution_claim WHERE operation_id=?`,
		`DELETE FROM operation_tool_read_hold WHERE operation_id=?`,
		deleteAttemptAndWakePendingSQL,
	} {
		if _, err := tx.ExecContext(ctx, query, attempt.OperationID); err != nil {
			return false, fmt.Errorf("release superseded publication refresh: %w", err)
		}
	}
	if err := releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt); err != nil {
		return false, fmt.Errorf("release superseded publication refresh reservation: %w", err)
	}
	_, err = tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET stage=?,tools_read_required=false,updated_at=now() WHERE id=?`),
		CurrentFirstPublicationReturnedStage, attempt.OperationID)
	if err != nil {
		return false, err
	}
	err = validateSourceAnalysisOwnership(ctx, tx, attempt.OperationID)
	return err == nil, err
}

// Other settlement paths also wake work not visible in the deletion snapshot.
// Supersession only releases the pending refresh that authorized it.
const deleteAttemptAndWakePendingSQL = `WITH released AS (
	DELETE FROM track_publication_attempt WHERE operation_id=? RETURNING epoch,position_id
), advanced AS (` + advanceReleasedOwnersSQL + `)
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
