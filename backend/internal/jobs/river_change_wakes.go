package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// River writes through both the root executor and existing transactions
// (including caller-owned InsertTx, JobRetryTx and JobCompleteTx). Reuse those
// transactions so their wakes cannot escape a rollback. A root executor has
// already committed: a failed wake must not cause River to retry its write.
type riverChangeExecutor struct {
	riverdriver.Executor
	transactional bool
}

type riverChangeTx struct {
	riverChangeExecutor
	tx riverdriver.ExecutorTx
}

func wrapRiverChangeTx(tx riverdriver.ExecutorTx) *riverChangeTx {
	return &riverChangeTx{riverChangeExecutor{Executor: tx, transactional: true}, tx}
}

func (tx *riverChangeTx) Commit(ctx context.Context) error   { return tx.tx.Commit(ctx) }
func (tx *riverChangeTx) Rollback(ctx context.Context) error { return tx.tx.Rollback(ctx) }

func (e *riverChangeExecutor) Begin(ctx context.Context) (riverdriver.ExecutorTx, error) {
	tx, err := e.Executor.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return wrapRiverChangeTx(tx), nil
}

func (e *riverChangeExecutor) JobInsertFastMany(ctx context.Context, params *riverdriver.JobInsertFastManyParams) ([]*riverdriver.JobInsertFastResult, error) {
	results, err := e.Executor.JobInsertFastMany(ctx, params)
	if err != nil {
		return nil, err
	}
	for _, result := range results {
		if !result.UniqueSkippedAsDuplicate && result.Job.State != rivertype.JobStatePending {
			return results, e.wake(ctx, riverChangeWakes{pipeline: true})
		}
	}
	return results, nil
}

func (e *riverChangeExecutor) JobInsertFastManyNoReturning(ctx context.Context, params *riverdriver.JobInsertFastManyParams) (int, error) {
	count, err := e.Executor.JobInsertFastManyNoReturning(ctx, params)
	if err != nil || count == 0 {
		return count, err
	}
	for _, job := range params.Jobs {
		if job.State != rivertype.JobStatePending {
			return count, e.wake(ctx, riverChangeWakes{pipeline: true})
		}
	}
	return count, nil
}

func (e *riverChangeExecutor) JobGetAvailable(ctx context.Context, params *riverdriver.JobGetAvailableParams) (*riverdriver.JobGetAvailableResult, error) {
	result, err := e.Executor.JobGetAvailable(ctx, params)
	if err != nil || result == nil {
		return result, err
	}
	return result, e.wakeForChangedJobs(ctx, result.Jobs)
}

func (e *riverChangeExecutor) JobSetStateIfRunningMany(ctx context.Context, params *riverdriver.JobSetStateIfRunningManyParams) ([]*rivertype.JobRow, error) {
	jobs, err := e.Executor.JobSetStateIfRunningMany(ctx, params)
	if err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if job.Queue == persistence.MusicBrainzFetchQueue && job.AttemptedAt != nil && terminalRiverState(job.State) {
			err := e.Exec(ctx, persistence.CompactMusicBrainzDeliverySQL, job.ID, job.Attempt, *job.AttemptedAt)
			if err != nil && e.transactional {
				return nil, err
			}
			if err != nil {
				slog.WarnContext(ctx, "compact MusicBrainz delivery", "reason", classifyBackgroundError(err))
			}
		}
	}
	return jobs, e.wakeForChangedJobs(ctx, jobs)
}

func (e *riverChangeExecutor) JobSchedule(ctx context.Context, params *riverdriver.JobScheduleParams) ([]*riverdriver.JobScheduleResult, error) {
	results, err := e.Executor.JobSchedule(ctx, params)
	if err != nil {
		return nil, err
	}
	var wakes riverChangeWakes
	for _, result := range results {
		wakes.changed(&result.Job)
	}
	return results, e.wake(ctx, wakes)
}

func (e *riverChangeExecutor) JobRescueMany(ctx context.Context, params *riverdriver.JobRescueManyParams) (*struct{}, error) {
	result, err := e.Executor.JobRescueMany(ctx, params)
	if err != nil || len(params.ID) == 0 {
		return result, err
	}
	// Rescue doesn't return rows. Read the resulting rows without locking;
	// owner recovery revalidates the state if another delivery won the race.
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	jobs, err := e.JobGetByIDMany(readCtx, &riverdriver.JobGetByIDManyParams{ID: params.ID, Schema: params.Schema})
	if err != nil {
		return result, e.wakeError(ctx, fmt.Errorf("read rescued River jobs: %w", err))
	}
	var wakes riverChangeWakes
	for _, job := range jobs {
		if job.State != rivertype.JobStateRunning {
			wakes.changed(job)
		}
	}
	return result, e.wake(ctx, wakes)
}

func (e *riverChangeExecutor) JobRetry(ctx context.Context, params *riverdriver.JobRetryParams) (*rivertype.JobRow, error) {
	job, err := e.Executor.JobRetry(ctx, params)
	if err != nil || job.State == rivertype.JobStateRunning {
		return job, err
	}
	return job, e.wakeForChangedJobs(ctx, []*rivertype.JobRow{job})
}

func (e *riverChangeExecutor) JobUpdate(ctx context.Context, params *riverdriver.JobUpdateParams) (*rivertype.JobRow, error) {
	job, err := e.Executor.JobUpdate(ctx, params)
	if err != nil {
		return nil, err
	}
	// River's metadata update is also used for resumable checkpoints. Only
	// delivery output is visible in the pipeline.
	var metadata map[string]json.RawMessage
	if json.Unmarshal(params.Metadata, &metadata) != nil || metadata["output"] == nil {
		return job, nil
	}
	wakes := riverChangeWakes{pipeline: true}
	if failedRiverOutput(job) {
		wakes.execution(job, false)
	}
	return job, e.wake(ctx, wakes)
}

func (e *riverChangeExecutor) JobCancel(ctx context.Context, params *riverdriver.JobCancelParams) (*rivertype.JobRow, error) {
	job, err := e.Executor.JobCancel(ctx, params)
	if err != nil || job.State != rivertype.JobStateCancelled {
		// A running job only receives a cancellation request here. Its
		// settlement will publish the terminal wake.
		return job, err
	}
	return job, e.wakeForChangedJobs(ctx, []*rivertype.JobRow{job})
}

func (e *riverChangeExecutor) JobDelete(ctx context.Context, params *riverdriver.JobDeleteParams) (*rivertype.JobRow, error) {
	job, err := e.Executor.JobDelete(ctx, params)
	if err != nil {
		return nil, err
	}
	var wakes riverChangeWakes
	wakes.deleted(job)
	return job, e.wake(ctx, wakes)
}

func (e *riverChangeExecutor) JobDeleteMany(ctx context.Context, params *riverdriver.JobDeleteManyParams) ([]*rivertype.JobRow, error) {
	jobs, err := e.Executor.JobDeleteMany(ctx, params)
	if err != nil {
		return nil, err
	}
	var wakes riverChangeWakes
	for _, job := range jobs {
		wakes.deleted(job)
	}
	return jobs, e.wake(ctx, wakes)
}

func (e *riverChangeExecutor) JobDeleteBefore(ctx context.Context, params *riverdriver.JobDeleteBeforeParams) (int, error) {
	count, err := e.Executor.JobDeleteBefore(ctx, params)
	if err != nil || count == 0 {
		return count, err
	}
	// River's cleaner only removes terminal rows. The deleted rows are not
	// returned, so invalidate the pipeline (which includes failed deliveries).
	return count, e.wake(ctx, riverChangeWakes{pipeline: true})
}

func (e *riverChangeExecutor) wakeForChangedJobs(ctx context.Context, jobs []*rivertype.JobRow) error {
	var wakes riverChangeWakes
	for _, job := range jobs {
		wakes.changed(job)
	}
	return e.wake(ctx, wakes)
}

type riverChangeWakes struct {
	pipeline   bool
	operations []riverExecutionChange
	terminal   []int64
}

type riverExecutionChange struct {
	JobID         int64     `json:"job_id"`
	OperationID   uuid.UUID `json:"operation_id"`
	MatchingChild bool      `json:"matching_child"`
	FailedOutput  bool      `json:"failed_output"`
}

func (w *riverChangeWakes) changed(job *rivertype.JobRow) {
	w.pipeline = true
	w.execution(job, false)
	if terminalRiverState(job.State) && ownsTerminalWake(job, false) {
		w.terminal = append(w.terminal, job.ID)
	}
}

func (w *riverChangeWakes) deleted(job *rivertype.JobRow) {
	w.pipeline = w.pipeline || job.State != rivertype.JobStatePending &&
		(job.State != rivertype.JobStateCompleted || failedRiverOutput(job))
	if !terminalRiverState(job.State) {
		w.execution(job, true)
		if ownsTerminalWake(job, true) {
			w.terminal = append(w.terminal, job.ID)
		}
	}
}

func (w *riverChangeWakes) execution(job *rivertype.JobRow, deleted bool) {
	var args struct {
		OperationID string `json:"operation_id"`
	}
	if json.Unmarshal(job.EncodedArgs, &args) != nil || args.OperationID == "" {
		return
	}
	operationID, err := uuid.Parse(args.OperationID)
	if err != nil || operationID.String() != args.OperationID {
		return
	}
	w.operations = append(w.operations, riverExecutionChange{
		JobID: job.ID, OperationID: operationID,
		MatchingChild: !deleted && slices.Contains([]string{"matching_evaluation_v1", "matching_artist_calculation_v1", "matching_fallback_calculation_v1"}, job.Kind),
		FailedOutput:  !deleted && failedRiverOutput(job),
	})
}

func failedRiverOutput(job *rivertype.JobRow) bool {
	if job.State != rivertype.JobStateCompleted {
		return false
	}
	var metadata struct {
		Output struct {
			Failed bool `json:"delivery_failed"`
		} `json:"output"`
	}
	return json.Unmarshal(job.Metadata, &metadata) == nil && metadata.Output.Failed
}

func (e *riverChangeExecutor) wake(ctx context.Context, wakes riverChangeWakes) error {
	if !wakes.pipeline && len(wakes.operations) == 0 && len(wakes.terminal) == 0 {
		return nil
	}
	if !e.transactional {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
	}
	return e.wakeError(ctx, wakes.notify(ctx, e.Executor))
}

func (e *riverChangeExecutor) wakeError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if e.transactional {
		return fmt.Errorf("publish River change wakes: %w", err)
	}
	slog.WarnContext(ctx, "publish committed River change wakes", "reason", classifyBackgroundError(err))
	return nil
}

func (w riverChangeWakes) notify(ctx context.Context, exec riverdriver.Executor) error {
	if len(w.operations) == 0 && len(w.terminal) == 0 {
		return exec.Exec(ctx, `SELECT pg_notify('pipeline_changed', '')`)
	}
	operations, err := json.Marshal(w.operations)
	if err != nil {
		return err
	}
	terminal, err := json.Marshal(w.terminal)
	if err != nil {
		return err
	}
	// Only shared operation subscribers need to reload for a River-only
	// change. Check ownership without reading or locking any River jobs.
	return exec.Exec(ctx, `SELECT pg_notify('pipeline_changed', '') WHERE $1
		UNION ALL
		SELECT pg_notify('operation_changed', '') WHERE EXISTS (
			SELECT 1 FROM jsonb_to_recordset(COALESCE(NULLIF($2::jsonb, 'null'), '[]')) AS
				change(job_id bigint, operation_id uuid, matching_child boolean, failed_output boolean)
			JOIN public.operation op ON op.id = change.operation_id
			WHERE (op.river_job_id = change.job_id AND (op.state IN ('queued','running')
				OR (op.state = 'failed' AND change.failed_output)))
			OR (change.matching_child AND op.state IN ('queued','running') AND EXISTS (
				SELECT 1 FROM public.matching_delivery registered
				JOIN public.matching_run run ON run.id = registered.run_id AND run.quiesced_at IS NULL
				WHERE registered.river_job_id = change.job_id AND registered.consumed_at IS NULL
				AND run.operation_id = op.id AND registered.operation_attempt = op.attempt
			))
		)
		UNION ALL
		SELECT pg_notify('river_terminal', id) FROM jsonb_array_elements_text(
			COALESCE(NULLIF($3::jsonb, 'null'), '[]')) AS ids(id)`, w.pipeline, string(operations), string(terminal))
}
