package service

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// operationCompletionReceiptReader is the REST-only terminal fallback for a
// physically deleted successful operation. Worker and retry reads use Get and
// never consult receipts, so a deleted row cannot be retried or replayed.
type operationCompletionReceiptReader interface {
	ReadOperationCompletionReceipt(context.Context, uuid.UUID) (*persistence.OperationCompletionReceipt, error)
}

// operationCompletionSnapshot projects a receipt into the same client shape as
// a live operation. Only the fields needed for a positive terminal response are
// populated; targets, progress, errors, and input snapshots were not retained.
func operationCompletionSnapshot(receipt *persistence.OperationCompletionReceipt) OperationSnapshot {
	finishedAt := receipt.FinishedAt
	return OperationSnapshot{
		ID:         receipt.OperationID,
		Kind:       receipt.Kind,
		State:      "succeeded",
		Stage:      receipt.Stage,
		CreatedAt:  receipt.CreatedAt,
		FinishedAt: &finishedAt,
		UpdatedAt:  receipt.UpdatedAt,
	}
}
