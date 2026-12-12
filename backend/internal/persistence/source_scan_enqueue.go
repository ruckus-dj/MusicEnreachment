package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// SourceScanSnapshotVersion is the schema version of the durable source-scan
// operation snapshot. Producers and consumers share this version through the
// persistence package so a tool hold validates the same contract as the worker.
const (
	SourceScanSnapshotVersion = 3
	SourceScanJobKind         = "scan_source_v1"
	SourceScanQueue           = "source-scan"
)

// SourceScanJobArgs identifies the durable command, not the directory or
// settings that its delivery will use.
type SourceScanJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (SourceScanJobArgs) Kind() string { return SourceScanJobKind }

func (SourceScanJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: SourceScanQueue}
}

// CreateSourceScanOperationAndEnqueue records a queued scan of a root and its
// River job in one transaction: neither record is visible if either insert
// fails, so no scan is ever left without the job that would run it and no job
// is ever left without its operation.
//
// The transaction locks the source root, as do DeleteSourceRoot and
// UpdateSourceRoot, so scan admission cannot race a root edit or deletion.
// Holding that lock, the method
// refuses a root whose scan is already queued or running with
// ErrSourceRootActiveScan, which serializes two concurrent starts of the same
// root. The partial unique index on active scans stays the durable backstop of
// that check.
func (repository *SourceInventoryRepository) CreateSourceScanOperationAndEnqueue(ctx context.Context, operation *Operation, client RiverInserter, args river.JobArgs, options *river.InsertOpts) error {
	if client == nil {
		return fmt.Errorf("enqueue source scan: River client is required")
	}
	if operation == nil || operation.Kind != "scan_source" || operation.TargetSourceRootID == nil {
		return fmt.Errorf("enqueue source scan: operation must be a scan of a source root")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("enqueue source scan: lock output admission gate: %w", err)
		}
		root := new(SourceRoot)
		if err := tx.NewRaw("SELECT * FROM source_root WHERE id = ? FOR UPDATE", *operation.TargetSourceRootID).Scan(ctx, root); err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("enqueue source scan: the source root no longer exists")
			}
			return fmt.Errorf("enqueue source scan: lock source root: %w", err)
		}
		active, err := activeSourceScan(ctx, tx, root.ID)
		if err != nil {
			return fmt.Errorf("enqueue source scan: check the active scan of the root: %w", err)
		}
		if active {
			return fmt.Errorf("enqueue source scan: %w", ErrSourceRootActiveScan)
		}
		// The job is inserted first so the operation row carries the id River
		// assigned to it; either insert failing rolls back both rows.
		result, err := client.InsertTx(ctx, tx.Tx, args, options)
		if err != nil {
			return fmt.Errorf("enqueue source scan: insert River job: %w", err)
		}
		operation.RiverJobID = &result.Job.ID
		if operation.Attempt == 0 {
			operation.Attempt = 1
		}
		if _, err := tx.NewInsert().Model(operation).Exec(ctx); err != nil {
			return fmt.Errorf("enqueue source scan: create operation: %w", err)
		}
		return nil
	})
}
