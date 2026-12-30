package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// OperationDiagnosticOwner captures the application attempt before delivery work.
type OperationDiagnosticOwner struct {
	OperationID      uuid.UUID
	OperationAttempt int
}

type OperationDiagnosticStore struct {
	db *sql.DB
}

func NewOperationDiagnosticStore(database *sql.DB) *OperationDiagnosticStore {
	return &OperationDiagnosticStore{db: database}
}

// RecordOutput updates the one bounded River diagnostic while the exact
// execution still owns the job. River's ordinary output merge is not fenced
// by attempt or start time, so a rescued worker must not use it to overwrite
// a later execution's diagnostic.
func (store *OperationDiagnosticStore) RecordOutput(ctx context.Context, stamp deliverydiagnostic.ExecutionStamp, output deliverydiagnostic.DeliveryOutput) error {
	_, err := recordRiverDiagnosticOutput(ctx, store.db, stamp, output)
	return err
}

type riverDiagnosticExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func recordRiverDiagnosticOutput(ctx context.Context, db riverDiagnosticExecer, stamp deliverydiagnostic.ExecutionStamp, output deliverydiagnostic.DeliveryOutput) (bool, error) {
	if !stamp.Valid() {
		return false, nil
	}
	raw, err := json.Marshal(output.SafeFor(stamp))
	if err != nil {
		return false, fmt.Errorf("encode River diagnostic output: %w", err)
	}
	result, err := db.ExecContext(ctx, `UPDATE river_job SET metadata=jsonb_set(metadata,'{output}',$4::jsonb,true)
		WHERE id=$1 AND attempt=$2 AND attempted_at=$3 AND state='running'`,
		stamp.JobID, stamp.Attempt, stamp.AttemptedAt, string(raw))
	if err != nil {
		return false, fmt.Errorf("record fenced River diagnostic output: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("confirm River diagnostic output write: %w", err)
	}
	return rows == 1, nil
}

// A job argument alone is not ownership. Check the stored binding and explicit
// route. A matching evaluation wake instead belongs to its registered run and
// cannot be promoted to direct operation ownership by this store.
const operationDiagnosticDeliveryMatch = `delivery.id=op.river_job_id
	AND delivery.args->>'operation_id'=op.id::text
	AND CASE
		WHEN op.kind='publish_track_v1' THEN
			(delivery.kind='publish_track_v1' AND delivery.queue IN ('publication','publication-preparation'))
			OR (delivery.kind='prepare_publication_assets_v1' AND delivery.queue='provider-lrclib')
		WHEN op.kind='prepare_publication_lyrics_v1' THEN delivery.kind=op.kind AND delivery.queue='provider-lrclib'
		WHEN op.kind IN ('install','activate','delete','move_tools_root') THEN delivery.kind='operation_v1' AND delivery.queue='tools'
		WHEN op.kind='scan_source' THEN delivery.kind='scan_source_v1' AND delivery.queue='source-scan'
		WHEN op.kind='analyze_source' THEN delivery.kind='analyze_source_v1' AND delivery.queue='source_analysis'
		WHEN op.kind='cleanup_source_analysis_artifacts' THEN delivery.kind='cleanup_source_analysis_artifacts_v1' AND delivery.queue='maintenance'
		WHEN op.kind='refresh_genre_catalog_v1' THEN delivery.kind='genre_catalog_refresh_v1' AND delivery.queue='provider-musicbrainz'
		WHEN op.kind IN ('delete_library_v1','cleanup_publication_sources_v1','retry_publication_sources_v1',
			'obsolete_publication_output_cleanup_v1') THEN delivery.kind=op.kind AND delivery.queue='maintenance'
		WHEN op.kind='matching_apply_v1' THEN delivery.kind=op.kind AND delivery.queue='matching-local'
		WHEN op.kind='provider_acoustid_lookup' THEN delivery.kind='provider_fetch_v1' AND delivery.queue='provider-acoustid'
		WHEN op.kind IN ('provider_release_lookup','provider_recording_lookup','provider_release_search',
			'provider_recording_search','provider_artist_search','provider_artist_lookup','provider_artist_release_browse')
			THEN (delivery.kind='provider_fetch_v1'
				OR (delivery.kind='musicbrainz_ttl_fetch_v1'
					AND op.kind IN ('provider_release_lookup','provider_recording_lookup','provider_artist_lookup','provider_artist_release_browse')
					AND op.input_snapshot @> '{"ttl_refresh":true}'::jsonb))
			AND delivery.queue='provider-musicbrainz'
		ELSE FALSE
	END`

const operationDiagnosticRunningStamp = `delivery.id=$2 AND delivery.attempt=$3
	AND delivery.attempted_at=$4 AND delivery.state='running'`

const providerExecutionArgs = `delivery.args=jsonb_build_object('operation_id',op.id::text) ||
	CASE WHEN op.kind='provider_artist_release_browse' AND op.input_snapshot @> '{"discography":true}'::jsonb
	THEN '{"discography":true}'::jsonb ELSE '{}'::jsonb END`

var errProviderTransitionExecutionLost = errors.New("transition provider operation: River execution is no longer current")

// Pair the operation transition with the exact execution that requested it.
// Failures already write the execution's diagnostic in the same transaction.
func recordProviderTransitionExecution(ctx context.Context, tx bun.Tx, op *Operation) error {
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok {
		return nil
	}
	if !stamp.Valid() {
		return errProviderTransitionExecutionLost
	}
	result, err := tx.Tx.ExecContext(ctx, `UPDATE river_job AS delivery
		SET metadata=jsonb_set(delivery.metadata,'{melotrove_provider_transition}',
			jsonb_build_object('epoch',op.provider_execution_epoch,'state',op.state,
				'attempt',delivery.attempt,'started_at',delivery.attempted_at),true)
		FROM operation op WHERE op.id=$1 AND `+operationDiagnosticRunningStamp+`
			AND `+operationDiagnosticDeliveryMatch+` AND `+providerExecutionArgs+`
			AND op.attempt=$5 AND op.provider_execution_epoch=$6 AND op.provider_execution_epoch>0`,
		op.ID, stamp.JobID, stamp.Attempt, stamp.AttemptedAt, op.Attempt, op.ProviderExecutionEpoch)
	if err != nil {
		return fmt.Errorf("record provider execution transition: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("confirm provider execution transition: %w", err)
	}
	if rows != 1 {
		return errProviderTransitionExecutionLost
	}
	return nil
}

// FindOwner snapshots verified ownership before invoking the worker. Record
// repeats verification in conditional writes; this lookup alone authorizes no write.
func (store *OperationDiagnosticStore) FindOwner(ctx context.Context, stamp deliverydiagnostic.ExecutionStamp, operationID uuid.UUID) (OperationDiagnosticOwner, bool, error) {
	if operationID == uuid.Nil || !stamp.Valid() {
		return OperationDiagnosticOwner{}, false, nil
	}
	owner := OperationDiagnosticOwner{OperationID: operationID}
	err := store.db.QueryRowContext(ctx, `SELECT op.attempt FROM operation op JOIN river_job delivery ON `+
		operationDiagnosticDeliveryMatch+` WHERE op.id=$1 AND op.state IN ('queued','running') AND `+
		operationDiagnosticRunningStamp, operationID, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(&owner.OperationAttempt)
	if errors.Is(err, sql.ErrNoRows) {
		return OperationDiagnosticOwner{}, false, nil
	}
	if err != nil {
		return OperationDiagnosticOwner{}, false, fmt.Errorf("find operation diagnostic owner: %w", err)
	}
	return owner, true, nil
}

// Record saves safe facts before River acknowledges the execution. Empty facts
// clear the slot only for a durable success, not for a no-work acknowledgement.
// The result indicates a changed slot, not merely that the owner still exists.
func (store *OperationDiagnosticStore) Record(ctx context.Context, owner OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp, facts deliverydiagnostic.Facts, businessFailed bool) (bool, error) {
	if owner.OperationID == uuid.Nil || owner.OperationAttempt < 1 || !stamp.Valid() {
		return false, nil
	}
	for attempt := 1; ; attempt++ {
		changed, err := store.recordAttempt(ctx, owner, stamp, facts.Safe(), businessFailed)
		if attempt == 3 || ctx.Err() != nil || !isMatchingWriteContention(err) {
			return changed, err
		}
	}
}

func (store *OperationDiagnosticStore) recordAttempt(ctx context.Context, owner OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp, facts deliverydiagnostic.Facts, businessFailed bool) (bool, error) {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin operation diagnostic: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	action := diagnosticSave
	if facts == (deliverydiagnostic.Facts{}) && !businessFailed {
		action = diagnosticClear
	}
	state, err := advanceDiagnosticRevision(ctx, tx, owner, stamp, action)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var changed bool
	if action == diagnosticClear {
		changed, err = clearOperationDiagnostic(ctx, tx, owner.OperationID)
	} else {
		changed, err = saveOperationDiagnostic(ctx, tx, owner, stamp, facts, businessFailed, state == "failed", nil)
	}
	if err != nil || !changed {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit operation diagnostic: %w", err)
	}
	return changed, nil
}

type diagnosticAction uint8

const (
	diagnosticSave diagnosticAction = iota
	diagnosticClear
	diagnosticTerminal
)

// Terminal callers own the state transition in the same transaction. Some
// write the failure before changing the state, others immediately afterwards.
// The middleware instead has to check the committed state for save vs clear.
func advanceDiagnosticRevision(ctx context.Context, tx *sql.Tx, owner OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp, action diagnosticAction) (string, error) {
	var state string
	var revision int64
	err := tx.QueryRowContext(ctx, operationWriteReturningSQL(`UPDATE operation SET delivery_diagnostic_revision=delivery_diagnostic_revision+1
		WHERE id=$1 AND attempt=$2 AND river_job_id=$3 AND ($5 OR (state='succeeded')=$4)
		AND (NOT $4 OR EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=$1))`, "state,delivery_diagnostic_revision, id", "state,delivery_diagnostic_revision"),
		owner.OperationID, owner.OperationAttempt, stamp.JobID, action == diagnosticClear, action == diagnosticTerminal).Scan(&state, &revision)
	if err != nil {
		return "", fmt.Errorf("advance operation diagnostic revision: %w", err)
	}
	// A slot change is not a new worker output. Keep only the corresponding
	// revision on this execution, including when success clears the slot.
	var jobID int64
	err = tx.QueryRowContext(ctx, `UPDATE river_job AS delivery
		SET metadata=jsonb_set(delivery.metadata,'{melotrove_diagnostic_revision}',to_jsonb($5::bigint),true)
		FROM operation op WHERE op.id=$1 AND `+operationDiagnosticDeliveryMatch+` AND `+operationDiagnosticRunningStamp+`
		RETURNING delivery.id`, owner.OperationID, stamp.JobID, stamp.Attempt, stamp.AttemptedAt, revision).Scan(&jobID)
	if err != nil {
		return "", fmt.Errorf("record River diagnostic revision: %w", err)
	}
	return state, nil
}

// writeProviderFailureDiagnosticsTx fences the failure on River's exact execution
// while writing its output. The caller has already transitioned the operation
// under its provider fence. A stale delivery aborts the entire settlement.
func writeProviderFailureDiagnosticsTx(ctx context.Context, tx bun.Tx, op *Operation, outcome deliverydiagnostic.Outcome) error {
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok {
		return nil // Calls outside a worker have no exact River execution to record.
	}
	if !stamp.Valid() {
		return errors.New("record provider operation failure: invalid River execution stamp")
	}
	facts := outcome.Safe()
	if facts.Stage == "" {
		facts.Stage = deliverydiagnostic.LastStage(ctx)
	}
	if facts.Reason == "" {
		facts.Reason = deliverydiagnostic.ReasonUnknown
	}
	if facts.Reason == deliverydiagnostic.ReasonUnknown && facts.NextStep == "" {
		facts.NextStep = deliverydiagnostic.NextInspectLogs
	}
	if facts.Impact == "" {
		facts.Impact = deliverydiagnostic.ImpactFailed
	}
	output := deliverydiagnostic.DeliveryOutput{Facts: facts, Failed: true}
	raw, err := json.Marshal(output.SafeFor(stamp))
	if err != nil {
		return fmt.Errorf("encode River provider failure output: %w", err)
	}
	// If another writer owns the River row, the UPDATE rechecks the stamp
	// and route against the resulting row before it can replace the output.
	result, err := tx.Tx.ExecContext(ctx, `UPDATE river_job AS delivery
		SET metadata=jsonb_set(delivery.metadata,'{output}',$5::jsonb,true)
		FROM operation op
		WHERE op.id=$1 AND `+operationDiagnosticRunningStamp+` AND `+operationDiagnosticDeliveryMatch+`
			AND op.state='failed' AND op.attempt=$6 AND op.provider_execution_epoch=$7
			AND op.provider_execution_epoch>0
			AND `+providerExecutionArgs,
		op.ID, stamp.JobID, stamp.Attempt, stamp.AttemptedAt,
		string(raw), op.Attempt, op.ProviderExecutionEpoch)
	if err != nil {
		return fmt.Errorf("record River provider failure output: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("confirm River provider failure output: %w", err)
	}
	if rows != 1 {
		return errors.New("record provider operation failure: River execution is no longer current")
	}
	if err := writeProviderOperationDiagnosticTx(ctx, tx, op, stamp, outcome); err != nil {
		return fmt.Errorf("record provider operation diagnostic: %w", err)
	}
	return nil
}

// writeProviderOperationDiagnosticTx saves a confirmed provider failure in
// the same transaction as the fenced River output and operation transition.
func writeProviderOperationDiagnosticTx(ctx context.Context, tx bun.Tx, op *Operation, stamp deliverydiagnostic.ExecutionStamp, outcome deliverydiagnostic.Outcome) error {
	if op == nil || op.State != "failed" || op.RiverJobID == nil || *op.RiverJobID != stamp.JobID ||
		op.ProviderExecutionEpoch < 1 || !stamp.Valid() {
		return nil
	}
	saved, err := saveOperationDiagnostic(ctx, tx.Tx, OperationDiagnosticOwner{OperationID: op.ID, OperationAttempt: op.Attempt},
		stamp, outcome.Safe(), true, true, &op.ProviderExecutionEpoch)
	t := deliveryTickets(ctx)
	if err != nil || !saved || op.Kind != "provider_recording_lookup" || t == nil || t.fingerprint == "" {
		return err
	}
	// A successor starts at River attempt one. Preserve the actual count of
	// this request before the terminal ACK can discard its private checkpoint.
	_, err = tx.Tx.ExecContext(ctx, `UPDATE operation_delivery_diagnostic diag SET musicbrainz_attempts=d.attempts
		FROM river_job j JOIN provider_musicbrainz_delivery d ON d.obligation=j.metadata->>'mb_scope'
		WHERE diag.operation_id=$1 AND diag.operation_attempt=$2 AND diag.provider_execution_epoch=$3
			AND j.id=diag.river_job_id AND j.attempt=diag.river_attempt AND j.attempted_at=diag.river_attempted_at
			AND d.job_id=j.id AND d.fingerprint=$4 AND d.obligation=$5 AND (j.metadata->>'mb_application_attempt')::int=$2
			AND d.state='failed' AND d.unavailable AND d.status=COALESCE((diag.facts->>'delivery_http_status')::int,0)`,
		op.ID, op.Attempt, op.ProviderExecutionEpoch, t.fingerprint, t.obligation)
	return err
}

func saveOperationDiagnostic(ctx context.Context, tx *sql.Tx, owner OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp,
	facts deliverydiagnostic.Facts, businessFailed, terminalFailure bool, providerEpoch *int64,
) (bool, error) {
	if facts.Stage == "" {
		facts.Stage = deliverydiagnostic.LastStage(ctx)
	}
	if facts.Reason == "" {
		facts.Reason = "reason_unknown"
	}
	payload, err := json.Marshal(facts)
	if err != nil {
		return false, fmt.Errorf("encode operation diagnostic facts: %w", err)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO operation_delivery_diagnostic AS old
		(operation_id, operation_attempt, river_job_id, river_attempt, river_attempted_at, provider_execution_epoch, business_failed, terminal_failure, facts)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb)
		ON CONFLICT (operation_id) DO UPDATE SET
			operation_attempt=excluded.operation_attempt, river_job_id=excluded.river_job_id,
			river_attempt=excluded.river_attempt, river_attempted_at=excluded.river_attempted_at,
			provider_execution_epoch=excluded.provider_execution_epoch, business_failed=excluded.business_failed,
			terminal_failure=excluded.terminal_failure, facts=excluded.facts, musicbrainz_attempts=excluded.musicbrainz_attempts
		WHERE (excluded.provider_execution_epoch IS NOT NULL OR
			(old.provider_execution_epoch IS NULL AND NOT (old.business_failed AND old.terminal_failure)) OR
			(old.operation_attempt,old.river_job_id,old.river_attempt,old.river_attempted_at) <>
				(excluded.operation_attempt,excluded.river_job_id,excluded.river_attempt,excluded.river_attempted_at))
			AND old IS DISTINCT FROM excluded`,
		owner.OperationID, owner.OperationAttempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt,
		providerEpoch, businessFailed, terminalFailure, string(payload))
	return notifyOperationDiagnostic(ctx, tx, owner.OperationID, result, err)
}

func clearOperationDiagnostic(ctx context.Context, tx *sql.Tx, operationID uuid.UUID) (bool, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM operation_delivery_diagnostic WHERE operation_id=$1`, operationID)
	return notifyOperationDiagnostic(ctx, tx, operationID, result, err)
}

func notifyOperationDiagnostic(ctx context.Context, tx *sql.Tx, id uuid.UUID, result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("write operation diagnostic: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count changed operation diagnostics: %w", err)
	}
	if count == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify($1, $2)`, OperationChangeChannel, id.String()); err != nil {
		return false, fmt.Errorf("notify operation diagnostic change: %w", err)
	}
	return true, nil
}
