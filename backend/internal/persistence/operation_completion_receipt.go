package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// genreCatalogRefreshOperationKind is the first kind eligible for physical
// success deletion. Its published catalog lives in genre_catalog, and no
// durable claim, receipt, proof, or replay table references its operation row.
const genreCatalogRefreshOperationKind = "refresh_genre_catalog_v1"

// completionReceiptOperationKinds is the explicit first-wave allowlist for
// physical success deletion. A kind is added only after confirming that no
// table references its operation row and that REST followers can finish from
// the minimal completion receipt.
var completionReceiptOperationKinds = []string{genreCatalogRefreshOperationKind}

// OperationCompletionReceipt is the minimal terminal projection retained after
// a successful operation row is physically deleted. It intentionally excludes
// the input snapshot, targets, progress, safe error, and River identity:
// deletion must not copy the operation into a second history.
type OperationCompletionReceipt struct {
	bun.BaseModel `bun:"table:operation_completion_receipt"`

	OperationID uuid.UUID `bun:"operation_id,pk,type:uuid"`
	Kind        string    `bun:"kind"`
	Stage       string    `bun:"stage"`
	CreatedAt   time.Time `bun:"created_at"`
	UpdatedAt   time.Time `bun:"updated_at"`
	FinishedAt  time.Time `bun:"finished_at"`
}

// ReadOperationCompletionReceipt reads the receipt of a physically deleted
// successful operation. Only REST snapshots consult it; worker and retry reads
// stay authoritative against the operation table.
func (repository *SetupManagerRepository) ReadOperationCompletionReceipt(ctx context.Context, id uuid.UUID) (*OperationCompletionReceipt, error) {
	if id == uuid.Nil {
		return nil, fmt.Errorf("read operation completion receipt: operation is required")
	}
	receipt := new(OperationCompletionReceipt)
	if err := repository.db.NewSelect().Model(receipt).Where("operation_id = ?", id).Scan(ctx); err != nil {
		return nil, fmt.Errorf("read operation completion receipt: %w", err)
	}
	return receipt, nil
}

// DeleteSucceededWithCompletionReceiptsBefore atomically records a completion
// receipt and physically deletes each eligible successful operation. Both
// statements share one transaction, so a REST follower observes either the live
// operation or its terminal receipt, never a gap. Only
// completionReceiptOperationKinds are affected; other kinds remain owned by the
// existing guarded cleanup.
func (repository *SetupManagerRepository) DeleteSucceededWithCompletionReceiptsBefore(ctx context.Context, before time.Time) (int64, error) {
	kinds := completionReceiptOperationKinds
	if len(kinds) == 0 {
		return 0, nil
	}
	var deleted int64
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`
			INSERT INTO operation_completion_receipt (operation_id, kind, stage, created_at, updated_at, finished_at)
			SELECT id, kind, stage, created_at, updated_at, finished_at
			FROM operation
			WHERE state = 'succeeded' AND finished_at < ? AND kind IN (?)
			ON CONFLICT (operation_id) DO NOTHING`,
			before, bun.List(kinds),
		).Exec(ctx); err != nil {
			return fmt.Errorf("record operation completion receipts: %w", err)
		}
		result, err := tx.NewRaw(operationWriteSQL(`
			DELETE FROM operation
			WHERE state = 'succeeded' AND finished_at < ? AND kind IN (?)`),
			before, bun.List(kinds),
		).Exec(ctx)
		if err != nil {
			return fmt.Errorf("delete succeeded operations: %w", err)
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count deleted operations: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("delete succeeded operations with completion receipts: %w", err)
	}
	return deleted, nil
}
