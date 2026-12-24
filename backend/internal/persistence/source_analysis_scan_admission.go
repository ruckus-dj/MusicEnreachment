package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

const (
	SourceAnalysisJobKind = "analyze_source_v1"
	SourceAnalysisQueue   = "source_analysis"

	// enumeratedSourceAnalysisBatchSize bounds one River batch and its
	// accompanying operation/hold/step statements. Every batch stays in the
	// caller's transaction, so the size only bounds statement parameters.
	enumeratedSourceAnalysisBatchSize = 200
)

// RiverBatchInserter is the subset of a River client used to enqueue a scan's
// whole analysis batch. It is the batch counterpart of RiverInserter: callers
// pass their regular River client for the same concrete SQL transaction type.
type RiverBatchInserter interface {
	InsertManyTx(context.Context, *sql.Tx, []river.InsertManyParams) ([]*rivertype.JobInsertResult, error)
}

// SourceAnalysisJobArgs identifies the durable operation whose inputs the worker loads.
type SourceAnalysisJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (SourceAnalysisJobArgs) Kind() string {
	return SourceAnalysisJobKind
}

type enumeratedSourceAnalysisWork struct {
	ID    uuid.UUID
	Steps []SourceStepName
}

type enumeratedQueuedSourceAnalysisStep struct {
	WorkID      uuid.UUID
	Step        SourceStepName
	OperationID uuid.UUID
	Attempt     int
	JobID       int64
	Input       json.RawMessage
}

// enqueueEnumeratedSourceAnalysis admits every fresh ordinary step of the work
// this scan created. It runs with the applied inventory already visible, so it
// needs no additional installation or global lock: the caller holds the root,
// and a running scan excludes any other analysis admission for that root.
//
// One batch operation is created per work, because the durable batch contract
// pins exactly one work item and its explicit selected steps. The operation,
// its work hold and each step's queued execution triple are written together
// with its River job. Tool selections are deliberately not recorded here: the
// delivery resolves the active setup selection when it starts.
//
// The caller must run this in a transaction that sees the scan's applied
// locations, work and steps and holds the root lock. It is safe either before
// or after recordScanPipelineInventory: the open pipeline links are bound
// set-wise when they already exist, and the inventory linker reads the queued
// execution when they do not. All batches use the caller's transaction, so a
// failed batch leaves neither a job nor a queued step behind.
func enqueueEnumeratedSourceAnalysis(ctx context.Context, tx bun.Tx, rootID, scanID uuid.UUID, client RiverBatchInserter) error {
	if client == nil {
		return fmt.Errorf("enqueue enumerated source analysis: River batch inserter is required")
	}
	if rootID == uuid.Nil || scanID == uuid.Nil {
		return fmt.Errorf("enqueue enumerated source analysis: source root and scan operation are required")
	}
	works, err := loadEnumeratedSourceAnalysisWork(ctx, tx, rootID, scanID)
	if err != nil {
		return err
	}
	for start := 0; start < len(works); start += enumeratedSourceAnalysisBatchSize {
		end := start + enumeratedSourceAnalysisBatchSize
		if end > len(works) {
			end = len(works)
		}
		if err := enqueueEnumeratedSourceAnalysisBatch(ctx, tx, rootID, works[start:end], client); err != nil {
			return err
		}
	}
	if len(works) == 0 {
		return nil
	}
	return bindEnumeratedScanPipelineAnalysis(ctx, tx, rootID, scanID)
}

// loadEnumeratedSourceAnalysisWork selects only work created by this exact scan
// and only its fresh ordinary pending steps. A retained step, a queued/running
// or terminal step, a held or cleanup-owned work, and any work whose location
// is no longer the current exact file are excluded.
func loadEnumeratedSourceAnalysisWork(ctx context.Context, tx bun.Tx, rootID, scanID uuid.UUID) ([]enumeratedSourceAnalysisWork, error) {
	var rows []struct {
		WorkID uuid.UUID `bun:"work_id,type:uuid"`
		Step   string    `bun:"step"`
	}
	if err := tx.NewRaw(`SELECT work.id AS work_id, step.step AS step
		FROM source_analysis_work work
		JOIN source_root root ON root.id=work.source_root_id
		JOIN source_location location ON location.id=work.current_location_id
		JOIN source_analysis_step step ON step.work_id=work.id
		WHERE work.source_root_id=?
		  AND work.origin_scan_operation_id=?
		  AND work.invalidated_at IS NULL
		  AND work.current_location_id IS NOT NULL
		  AND work.current_location_id=work.location_id
		  AND location.id=work.location_id
		  AND location.source_root_id=work.source_root_id
		  AND location.relative_path=work.relative_path
		  AND location.size_bytes=work.size_bytes
		  AND location.mtime=work.mtime
		  AND work.configured_path=root.configured_path
		  AND work.inventory_path=root.configured_path
		  AND step.state='pending'
		  AND EXISTS (SELECT 1 FROM source_analysis_step sha WHERE sha.work_id=work.id AND sha.step='sha256'
		    AND ((sha.state='pending' AND (sha.input_snapshot IS NULL OR sha.input_snapshot='null'::jsonb))
		      OR (sha.state='succeeded' AND sha.success_sha_variant_id IS NOT NULL)))
		  AND (step.input_snapshot IS NULL OR step.input_snapshot='null'::jsonb)
		  AND NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold WHERE hold.work_id=work.id)
		  AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner owner
		      WHERE owner.work_id=work.id OR owner.source_location_id=location.id)
		ORDER BY work.id, step.step`, rootID, scanID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("enqueue enumerated source analysis: select fresh work: %w", err)
	}
	works := make([]enumeratedSourceAnalysisWork, 0)
	for _, row := range rows {
		if row.WorkID == uuid.Nil {
			return nil, fmt.Errorf("enqueue enumerated source analysis: work identity is empty")
		}
		step := SourceStepName(row.Step)
		if !validSourceStep(step) {
			return nil, fmt.Errorf("enqueue enumerated source analysis: unsupported step %q", row.Step)
		}
		if len(works) == 0 || works[len(works)-1].ID != row.WorkID {
			works = append(works, enumeratedSourceAnalysisWork{ID: row.WorkID})
		}
		work := &works[len(works)-1]
		work.Steps = append(work.Steps, step)
	}
	return works, nil
}

func enqueueEnumeratedSourceAnalysisBatch(ctx context.Context, tx bun.Tx, rootID uuid.UUID, works []enumeratedSourceAnalysisWork, client RiverBatchInserter) error {
	operations := make([]Operation, 0, len(works))
	snapshots := make([]SourceAnalysisOperationSnapshot, 0, len(works))
	params := make([]river.InsertManyParams, 0, len(works))
	for i := range works {
		work := &works[i]
		rerun := false
		snapshot := SourceAnalysisOperationSnapshot{
			SchemaVersion: SourceAnalysisOperationSnapshotVersion,
			Mode:          SourceAnalysisModeBatch,
			WorkIDs:       []uuid.UUID{work.ID},
			RerunTarget:   &rerun,
		}
		for _, step := range work.Steps {
			snapshot.SelectedSteps = append(snapshot.SelectedSteps, SourceAnalysisStepSelection{WorkID: work.ID, Step: step})
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return fmt.Errorf("enqueue enumerated source analysis: encode snapshot: %w", err)
		}
		operation := Operation{
			ID:                 uuid.New(),
			Kind:               analysisSourceOperationKind,
			State:              "queued",
			Stage:              "queued",
			InputSnapshot:      raw,
			Attempt:            1,
			SourceAnalysisMode: snapshot.Mode,
			TargetSourceRootID: &rootID,
		}
		operations = append(operations, operation)
		snapshots = append(snapshots, snapshot)
		params = append(params, river.InsertManyParams{
			Args:       SourceAnalysisJobArgs{OperationID: operation.ID},
			InsertOpts: &river.InsertOpts{Queue: SourceAnalysisQueue},
		})
	}
	results, err := client.InsertManyTx(ctx, tx.Tx, params)
	if err != nil {
		return fmt.Errorf("enqueue enumerated source analysis: insert River jobs: %w", err)
	}
	if len(results) != len(params) {
		return fmt.Errorf("enqueue enumerated source analysis: River returned %d results for %d jobs", len(results), len(params))
	}
	jobByOperation, err := enumeratedSourceAnalysisJobIDs(results)
	if err != nil {
		return err
	}
	for i := range operations {
		operation := &operations[i]
		jobID, exists := jobByOperation[operation.ID]
		if !exists {
			return fmt.Errorf("enqueue enumerated source analysis: River result is missing operation %s", operation.ID)
		}
		operation.RiverJobID = &jobID
	}
	if _, err := tx.NewInsert().Model(&operations).Exec(ctx); err != nil {
		return fmt.Errorf("enqueue enumerated source analysis: insert operations: %w", err)
	}
	holds := make([]sourceAnalysisWorkHold, 0, len(operations))
	operationIDs := make([]uuid.UUID, 0, len(operations))
	for i, operation := range operations {
		holds = append(holds, sourceAnalysisWorkHold{operationID: operation.ID, workID: works[i].ID})
		operationIDs = append(operationIDs, operation.ID)
	}
	if err := notifyInsertedOperations(ctx, tx, operationIDs); err != nil {
		return err
	}
	if err := insertSourceAnalysisWorkHolds(ctx, tx, holds); err != nil {
		return err
	}
	queued := make([]enumeratedQueuedSourceAnalysisStep, 0, len(operations)*2)
	for i := range operations {
		operation := operations[i]
		for _, step := range works[i].Steps {
			input, err := ProjectSourceAnalysisStepSnapshot(snapshots[i], works[i].ID, step)
			if err != nil {
				return fmt.Errorf("enqueue enumerated source analysis: project %s step: %w", step, err)
			}
			queued = append(queued, enumeratedQueuedSourceAnalysisStep{
				WorkID: works[i].ID, Step: step, OperationID: operation.ID,
				Attempt: operation.Attempt, JobID: *operation.RiverJobID, Input: input,
			})
		}
	}
	if err := queueEnumeratedSourceAnalysisSteps(ctx, tx, queued); err != nil {
		return err
	}
	return validateSourceAnalysisOwnership(ctx, tx, operationIDs...)
}

// enumeratedSourceAnalysisJobIDs maps each inserted job back to its operation
// through the encoded JSON args. River does not promise that the result slice
// follows the request order, so the operation ID is the only safe key.
func enumeratedSourceAnalysisJobIDs(results []*rivertype.JobInsertResult) (map[uuid.UUID]int64, error) {
	jobByOperation := make(map[uuid.UUID]int64, len(results))
	for _, result := range results {
		if result == nil || result.Job == nil || result.Job.ID < 1 {
			return nil, fmt.Errorf("enqueue enumerated source analysis: River returned no job identity")
		}
		var args SourceAnalysisJobArgs
		if err := json.Unmarshal(result.Job.EncodedArgs, &args); err != nil || args.OperationID == uuid.Nil {
			return nil, fmt.Errorf("enqueue enumerated source analysis: River job %d has no operation identity", result.Job.ID)
		}
		if _, exists := jobByOperation[args.OperationID]; exists {
			return nil, fmt.Errorf("enqueue enumerated source analysis: duplicate operation %s in River results", args.OperationID)
		}
		jobByOperation[args.OperationID] = result.Job.ID
	}
	return jobByOperation, nil
}

func queueEnumeratedSourceAnalysisSteps(ctx context.Context, tx bun.Tx, steps []enumeratedQueuedSourceAnalysisStep) error {
	if len(steps) == 0 {
		return nil
	}
	values := make([]string, 0, len(steps))
	args := make([]any, 0, len(steps)*6)
	for _, step := range steps {
		values = append(values, "(?::uuid,?::text,?::uuid,?::integer,?::bigint,?::jsonb)")
		args = append(args, step.WorkID, string(step.Step), step.OperationID, step.Attempt, step.JobID, step.Input)
	}
	result, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step AS cutoff
		SET state='queued',input_snapshot=queued.input_snapshot,safe_error=NULL,skip_reason=NULL,
			execution_operation_id=queued.operation_id,execution_operation_attempt=queued.attempt,
			execution_job_id=queued.job_id,updated_at=now()
		FROM (VALUES `+strings.Join(values, ",")+`)
			AS queued(work_id,step,operation_id,attempt,job_id,input_snapshot)
		WHERE cutoff.work_id=queued.work_id AND cutoff.step=queued.step AND cutoff.state='pending'
		  AND (cutoff.input_snapshot IS NULL OR cutoff.input_snapshot='null'::jsonb)`, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("enqueue enumerated source analysis: queue steps: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("enqueue enumerated source analysis: count queued steps: %w", err)
	}
	if affected != int64(len(steps)) {
		return fmt.Errorf("enqueue enumerated source analysis: %d selected steps changed during admission", int64(len(steps))-affected)
	}
	return nil
}

// bindEnumeratedScanPipelineAnalysis binds the open links of this scan attempt
// to the queued execution it just created. When the inventory linker later
// creates the links it already reads that execution, so this is a no-op then.
func bindEnumeratedScanPipelineAnalysis(ctx context.Context, tx bun.Tx, rootID, scanID uuid.UUID) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_analysis link SET operation_id=step.execution_operation_id
		FROM source_analysis_step step
		JOIN operation execution ON execution.id=step.execution_operation_id
		WHERE link.scan_operation_id=?
		  AND link.scan_attempt=(SELECT attempt FROM operation WHERE id=?)
		  AND link.outcome IS NULL
		  AND step.work_id=link.work_id AND step.step=link.step
		  AND execution.kind=? AND execution.state='queued' AND execution.target_source_root_id=?`,
		scanID, scanID, analysisSourceOperationKind, rootID).Exec(ctx); err != nil {
		return fmt.Errorf("enqueue enumerated source analysis: bind scan pipeline links: %w", err)
	}
	return nil
}
