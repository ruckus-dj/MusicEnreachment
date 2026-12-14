//go:build integration

package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ReadMatchingRecheckMoveProtectionForTest stamps synthetic move receipts in
// the executor integration fixtures without duplicating the production digest.
func ReadMatchingRecheckMoveProtectionForTest(ctx context.Context, tx bun.Tx, release, position uuid.UUID) (string, error) {
	return readMatchingRecheckProtection(ctx, tx, release, position)
}
