//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ReadScanPipelineStatus reads a consistent snapshot and freezes the first
// terminal snapshot. No dispatcher or retry behavior depends on this ledger.
func (repository *SourceInventoryRepository) ReadScanPipelineStatus(ctx context.Context, scanID uuid.UUID, attempt int) (ScanPipelineStatus, error) {
	return repository.readScanPipelineStatus(ctx, scanID, attempt, true)
}

// ReadScanPipelineStatusReadOnly derives the same status without freezing it.
// Read-only callers such as the Operations snapshot must not compete for the
// single terminal ledger write.
func (repository *SourceInventoryRepository) ReadScanPipelineStatusReadOnly(ctx context.Context, scanID uuid.UUID, attempt int) (ScanPipelineStatus, error) {
	return repository.readScanPipelineStatus(ctx, scanID, attempt, false)
}

func (repository *SourceInventoryRepository) readScanPipelineStatus(ctx context.Context, scanID uuid.UUID, attempt int, freeze bool) (ScanPipelineStatus, error) {
	var status ScanPipelineStatus
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !freeze}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		status, err = readScanPipelineStatusTx(ctx, tx, scanID, attempt, freeze)
		return err
	})
	if err != nil {
		return ScanPipelineStatus{}, fmt.Errorf("read scan pipeline status: %w", err)
	}
	return status, nil
}

// ReadScanPipelineCurrentErrors derives a new, read-only view over the bounded
// dashboard run list. It never uses the terminal ledger as live state.
func (repository *SourceInventoryRepository) ReadScanPipelineCurrentErrors(
	ctx context.Context,
	refs []PipelineScanRunRef,
) ([]ScanPipelineCurrentErrors, error) {
	var rows []ScanPipelineCurrentErrors
	if len(refs) == 0 {
		return []ScanPipelineCurrentErrors{}, nil
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw("SET LOCAL jit = off").Exec(ctx); err != nil {
			return fmt.Errorf("disable jit for scan pipeline current errors: %w", err)
		}
		var err error
		rows, err = readScanPipelineCurrentErrorsTx(ctx, tx, refs)
		return err
	})
	return rows, err
}
