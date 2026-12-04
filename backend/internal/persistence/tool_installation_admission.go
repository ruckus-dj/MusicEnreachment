package persistence

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	toolsInstallationAdmissionKey int32 = 8
	toolInstallationJobTag              = "melotrove-tool-installation"
	liveRiverDelivery                   = `job.state IN ('available', 'pending', 'running', 'scheduled', 'retryable')`
)

var (
	ErrWorkBlocksToolInstallation = errors.New("wait for unfinished work before starting a tool installation")
	ErrToolInstallationActive     = errors.New("wait for the tool installation to finish before starting work")
)

// The install is reserved until the owning delivery is terminal or the
// operation and its filesystem claim have been settled. In the latter case,
// River may still rescue a stale delivery after startup, but it can no longer
// install files. A borrowed claim always protects a worker still on disk.
const installationReserved = `(claim.borrowed IS TRUE OR (` + liveRiverDelivery + `
	AND (operation.state IN ('queued', 'running') OR claim.operation_id IS NOT NULL)))`

const activeInstallation = `
	SELECT EXISTS (
		SELECT 1 FROM operation
		LEFT JOIN river_job job ON job.id=operation.river_job_id
		LEFT JOIN tools_execution_claim claim ON claim.operation_id=operation.id AND claim.river_job_id=operation.river_job_id
		WHERE operation.kind='install' AND ` + installationReserved + `
	)`

// River marks periodic ticks with metadata.periodic. Any work they enqueue
// has a separate River row. The app tags installation deliveries so River
// rescue of a superseded install delivery cannot turn it into ordinary work.
const unfinishedWork = activeInstallation + ` OR EXISTS (
		SELECT 1 FROM river_job job
		WHERE ` + liveRiverDelivery + `
		  AND job.metadata->'periodic' IS DISTINCT FROM 'true'::jsonb
		  AND NOT ($1=ANY(job.tags))
		  AND NOT EXISTS (SELECT 1 FROM operation WHERE kind='install' AND river_job_id=job.id)
	)`

type installationAdmissionKey struct{}

// reserveToolInstallation takes the exclusive side before inserting the
// install's delivery. The matching operation and River delivery serve as the
// durable reservation after this transaction commits.
func reserveToolInstallation(ctx context.Context, tx *sql.Tx) (context.Context, error) {
	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`,
		toolsCoordinationNamespace, toolsInstallationAdmissionKey).Scan(&locked); err != nil {
		return nil, fmt.Errorf("lock tool installation admission: %w", err)
	}
	if !locked {
		return nil, ErrWorkBlocksToolInstallation
	}
	var busy bool
	if err := tx.QueryRowContext(ctx, unfinishedWork, toolInstallationJobTag).Scan(&busy); err != nil {
		return nil, fmt.Errorf("check unfinished work before installing tools: %w", err)
	}
	if busy {
		return nil, ErrWorkBlocksToolInstallation
	}
	return context.WithValue(ctx, installationAdmissionKey{}, tx), nil
}

func installationInsertOpts(opts *river.InsertOpts) *river.InsertOpts {
	var tagged river.InsertOpts
	if opts != nil {
		tagged = *opts
	}
	tagged.Tags = append(slices.Clone(tagged.Tags), toolInstallationJobTag)
	return &tagged
}

func admitWorkDuringToolInstallation(ctx context.Context, tx *sql.Tx) error {
	if ctx.Value(installationAdmissionKey{}) == tx {
		return nil
	}
	// Both sides use try-locks: callers may already hold workflow-specific
	// locks, so neither side waits for the other while holding those locks.
	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock_shared($1, $2)`,
		toolsCoordinationNamespace, toolsInstallationAdmissionKey).Scan(&locked); err != nil {
		return fmt.Errorf("lock work admission: %w", err)
	}
	if !locked {
		return ErrToolInstallationActive
	}
	return checkToolInstallationReservation(ctx, tx)
}

func checkToolInstallationReservation(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var active bool
	if err := db.QueryRowContext(ctx, activeInstallation).Scan(&active); err != nil {
		return fmt.Errorf("check active tool installation: %w", err)
	}
	if active {
		return ErrToolInstallationActive
	}
	return nil
}

// RunInlineWork protects concrete background work that has no River delivery.
// The session lock covers the computation without holding a SQL transaction.
func (repository *SetupManagerRepository) RunInlineWork(ctx context.Context, run func(context.Context) error) (resultErr error) {
	conn, err := repository.db.DB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire inline work connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock_shared($1, $2)`,
		toolsCoordinationNamespace, toolsInstallationAdmissionKey).Scan(&locked); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return fmt.Errorf("lock inline work admission: %w", err)
	}
	if !locked {
		return ErrToolInstallationActive
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var unlocked bool
		err := conn.QueryRowContext(unlockCtx, `SELECT pg_advisory_unlock_shared($1, $2)`,
			toolsCoordinationNamespace, toolsInstallationAdmissionKey).Scan(&unlocked)
		if err != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			if err == nil {
				err = errors.New("inline work lock was not held")
			}
			resultErr = errors.Join(resultErr, fmt.Errorf("unlock inline work admission: %w", err))
		}
	}()
	if err := checkToolInstallationReservation(ctx, conn); err != nil {
		return err
	}
	return run(ctx)
}

type workRiverClient interface {
	RiverInserter
	RiverBatchInserter
}

// RiverRetrier re-arms an existing River delivery in the caller's transaction.
type RiverRetrier interface {
	JobRetryTx(context.Context, *sql.Tx, int64) (*rivertype.JobRow, error)
}

// WorkEnqueuer is the application insertion boundary. The checks run on the
// same transaction as the River insert and any owning workflow changes.
// Idle River periodic ticks deliberately do not use this enqueuer.
type WorkEnqueuer struct {
	db     *sql.DB
	client workRiverClient
}

func NewWorkEnqueuer(db *sql.DB, client workRiverClient) *WorkEnqueuer {
	return &WorkEnqueuer{db: db, client: client}
}

func (e *WorkEnqueuer) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	// These are durable dispatch requests, not tool work. Their consumers must
	// still pass normal admission before creating concrete work. They must be
	// insertable even while an installation owns or is acquiring the gate.
	switch args.(type) {
	case SourceAnalysisRootWakeArgs, PublicationSourceCleanupRequestArgs:
	default:
		if err := admitWorkDuringToolInstallation(ctx, tx); err != nil {
			return nil, err
		}
	}
	return e.client.InsertTx(ctx, tx, args, opts)
}

func (e *WorkEnqueuer) JobRetryTx(ctx context.Context, tx *sql.Tx, id int64) (*rivertype.JobRow, error) {
	if err := admitWorkDuringToolInstallation(ctx, tx); err != nil {
		return nil, err
	}
	client, ok := e.client.(RiverRetrier)
	if !ok {
		return nil, fmt.Errorf("retry River job: transactional retry is unavailable")
	}
	return client.JobRetryTx(ctx, tx, id)
}

func (e *WorkEnqueuer) InsertManyTx(ctx context.Context, tx *sql.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	if len(params) > 0 {
		if err := admitWorkDuringToolInstallation(ctx, tx); err != nil {
			return nil, err
		}
	}
	return e.client.InsertManyTx(ctx, tx, params)
}

func (e *WorkEnqueuer) Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := e.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}
