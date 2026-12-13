package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// OperationChangeChannel carries committed operation-row and related delivery
// changes. It is a wake-up only; clients re-read their snapshot.
const OperationChangeChannel = "operation_changed"

// PipelineChangeChannel carries committed changes to River queue occupancy.
const PipelineChangeChannel = "pipeline_changed"

// PipelineQueueState is one River pool's current read-only view.
type PipelineQueueState struct {
	Name    string
	Busy    int
	Ready   int
	Running []PipelineQueueRunning
}

// PipelineQueueSnapshot reads active and detached deliveries at one committed
// point in time. A job that settles during the read cannot appear on both sides.
type PipelineQueueSnapshot struct {
	Queues             []PipelineQueueState
	DetachedDeliveries []PipelineDetachedDelivery
}

// PipelineQueueRunning names one job holding a pool slot. Operation metadata is
// empty for periodic, dispatch, and other jobs that own no operation row.
type PipelineQueueRunning struct {
	Kind           string
	JobID          int64
	Attempt        int
	AttemptedAt    *time.Time
	ProviderEpoch  int64
	OperationID    *uuid.UUID
	OperationKind  string
	OperationState string
}

// PipelineScanRunRef identifies one recent scan attempt for the Operations
// snapshot. Target is the configured root path captured at read time.
type PipelineScanRunRef struct {
	ScanID  uuid.UUID
	Attempt int
	Target  string
}

// ScanPipelineWorkload counts obligations by current disposition, not queue
// occupancy or the scan's historical result.
type ScanPipelineWorkload struct {
	Active            int `json:"active"`
	Ready             int `json:"ready"`
	WaitingDependency int `json:"waiting_dependency"`
	Delayed           int `json:"delayed"`
	Blocked           int `json:"blocked"`
	Failed            int `json:"failed"`
	// Partial marks counts that cover only the attributable subset. Zero
	// buckets in a partial workload do not establish an absence of work.
	Partial bool `json:"partial,omitempty"`
}

// ScanPipelineAttemptSnapshot pairs the attempt's ledger with its live overlay.
// A missing workload entry means a stage cannot be attributed reliably.
type ScanPipelineAttemptSnapshot struct {
	Status        ScanPipelineStatus
	CurrentErrors ScanPipelineCurrentErrors
	Workload      map[string]ScanPipelineWorkload
	Retries       map[string]ScanPipelineRetrySummary
	AsOf          time.Time
}

// ReadScanPipelineAttemptSnapshot reads one exact attempt without freezing its
// result or using the global queue or detached-delivery views.
func (repository *SourceInventoryRepository) ReadScanPipelineAttemptSnapshot(
	ctx context.Context, scanID uuid.UUID, attempt int,
) (ScanPipelineAttemptSnapshot, error) {
	var snapshot ScanPipelineAttemptSnapshot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewRaw("SELECT statement_timestamp()").Scan(ctx, &snapshot.AsOf); err != nil {
			return fmt.Errorf("read scan pipeline snapshot clock: %w", err)
		}
		if _, err := tx.NewRaw("SET LOCAL jit = off").Exec(ctx); err != nil {
			return fmt.Errorf("disable jit for scan pipeline snapshot: %w", err)
		}
		rows, err := readScanPipelineCurrentErrorsTx(ctx, tx, []PipelineScanRunRef{{ScanID: scanID, Attempt: attempt}})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return sql.ErrNoRows
		}
		snapshot.CurrentErrors = rows[0]
		workload, err := readScanPipelineWorkload(ctx, tx, scanID, attempt, snapshot.AsOf, snapshot.CurrentErrors)
		if err != nil {
			return err
		}
		snapshot.Workload = workload.stages
		snapshot.Status, err = readScanPipelineStatusWithWorkload(ctx, tx, scanID, attempt, false, &workload)
		if err != nil {
			return err
		}
		snapshot.Retries, err = readScanPipelineRetries(ctx, tx, scanID, attempt, snapshot.AsOf)
		return err
	})
	if err != nil {
		return ScanPipelineAttemptSnapshot{}, fmt.Errorf("read scan pipeline attempt snapshot: %w", err)
	}
	return snapshot, nil
}

const pipelineRunningDetailLimit = 512

// ReadPipelineQueueStates reads current running and ready counts plus the
// identities of jobs holding running slots. It never claims, retries, or writes
// River rows.
func (repository *SetupManagerRepository) ReadPipelineQueueStates(ctx context.Context, queues []string) ([]PipelineQueueState, error) {
	snapshot, err := repository.readPipelineQueueSnapshot(ctx, queues, false)
	return snapshot.Queues, err
}

func (repository *SetupManagerRepository) ReadPipelineQueueSnapshot(ctx context.Context, queues []string) (PipelineQueueSnapshot, error) {
	return repository.readPipelineQueueSnapshot(ctx, queues, true)
}

func (repository *SetupManagerRepository) readPipelineQueueSnapshot(ctx context.Context, queues []string, includeDetached bool) (PipelineQueueSnapshot, error) {
	states := make([]PipelineQueueState, 0, len(queues))
	var detached []PipelineDetachedDelivery
	if len(queues) == 0 && !includeDetached {
		return PipelineQueueSnapshot{Queues: states}, nil
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if includeDetached {
			rows, err := listPipelineDetachedDeliveries(ctx, tx)
			if err != nil {
				return err
			}
			detached = rows
		}
		if len(queues) == 0 {
			return nil
		}
		var counts []struct {
			Queue string `bun:"queue"`
			Busy  int    `bun:"busy"`
			Ready int    `bun:"ready"`
		}
		if err := tx.NewRaw(`SELECT queue,
				count(*) FILTER (WHERE state='running') AS busy,
				count(*) FILTER (WHERE state='available' AND scheduled_at <= CURRENT_TIMESTAMP) AS ready
			FROM river_job
			WHERE queue IN (?) AND state IN ('running','available')
			GROUP BY queue`, bun.List(queues)).Scan(ctx, &counts); err != nil {
			return fmt.Errorf("read pipeline queue counts: %w", err)
		}
		byName := make(map[string]*PipelineQueueState, len(queues))
		for _, queue := range queues {
			states = append(states, PipelineQueueState{Name: queue, Running: []PipelineQueueRunning{}})
			byName[queue] = &states[len(states)-1]
		}
		for _, count := range counts {
			state := byName[count.Queue]
			if state == nil {
				continue
			}
			state.Busy, state.Ready = count.Busy, count.Ready
		}

		var running []struct {
			Queue          string         `bun:"queue"`
			Kind           string         `bun:"kind"`
			JobID          int64          `bun:"job_id"`
			Attempt        int            `bun:"attempt"`
			AttemptedAt    *time.Time     `bun:"attempted_at"`
			ProviderEpoch  int64          `bun:"provider_epoch"`
			OperationID    sql.NullString `bun:"operation_id"`
			OperationKind  sql.NullString `bun:"operation_kind"`
			OperationState sql.NullString `bun:"operation_state"`
		}
		if err := tx.NewRaw(`SELECT job.queue, job.kind, job.id AS job_id, job.attempt, job.attempted_at, job.args->>'operation_id' AS operation_id,
				op.kind AS operation_kind, op.state AS operation_state, COALESCE(op.provider_execution_epoch, 0) AS provider_epoch
			FROM river_job job
			LEFT JOIN operation op ON op.id = CASE
				WHEN jsonb_exists(job.args, 'operation_id') AND pg_input_is_valid(job.args->>'operation_id', 'uuid')
				THEN (job.args->>'operation_id')::uuid
			END
			WHERE job.state='running' AND job.queue IN (?)
			ORDER BY job.queue, job.id
			LIMIT ?`, bun.List(queues), pipelineRunningDetailLimit).Scan(ctx, &running); err != nil {
			return fmt.Errorf("read running pipeline jobs: %w", err)
		}
		for _, job := range running {
			state := byName[job.Queue]
			if state == nil {
				continue
			}
			entry := PipelineQueueRunning{
				Kind: job.Kind, JobID: job.JobID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt, ProviderEpoch: job.ProviderEpoch,
			}
			if job.OperationID.Valid {
				if id, err := uuid.Parse(job.OperationID.String); err == nil {
					entry.OperationID = &id
				}
			}
			entry.OperationKind = job.OperationKind.String
			entry.OperationState = job.OperationState.String
			state.Running = append(state.Running, entry)
		}
		return nil
	})
	if err != nil {
		return PipelineQueueSnapshot{}, err
	}
	return PipelineQueueSnapshot{Queues: states, DetachedDeliveries: detached}, nil
}

// ListRecentScanPipelineRuns returns a bounded newest-first list of scan
// attempts. The caller derives each status separately.
func (repository *SourceInventoryRepository) ListRecentScanPipelineRuns(ctx context.Context, limit int) ([]PipelineScanRunRef, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	var rows []struct {
		ScanID  uuid.UUID      `bun:"scan_operation_id"`
		Attempt int            `bun:"scan_attempt"`
		Target  sql.NullString `bun:"target"`
	}
	err := repository.db.NewRaw(`SELECT run.scan_operation_id, run.scan_attempt,
			root.configured_path AS target
		FROM scan_pipeline_run run
		JOIN operation op ON op.id=run.scan_operation_id
		LEFT JOIN source_root root ON root.id=op.target_source_root_id
		ORDER BY run.started_at DESC, run.scan_operation_id DESC, run.scan_attempt DESC
		LIMIT ?`, limit).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("list recent scan pipeline runs: %w", err)
	}
	runs := make([]PipelineScanRunRef, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, PipelineScanRunRef{
			ScanID: row.ScanID, Attempt: row.Attempt, Target: row.Target.String,
		})
	}
	return runs, nil
}
