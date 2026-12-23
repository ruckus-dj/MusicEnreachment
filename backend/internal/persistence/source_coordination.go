package persistence

import (
	"context"

	"github.com/uptrace/bun"
)

// lockToolsMoveExclusive excludes all tools-root readers while a move runs.
func lockToolsMoveExclusive(ctx context.Context, tx bun.IDB) error {
	return advisoryXactLock(ctx, tx, false, toolsCoordinationNamespace, toolsMoveGateKey)
}

// lockPackageActivations serializes activation against readers selecting the
// same package kinds. Multiple kinds are acquired in sorted order.
func lockPackageActivations(ctx context.Context, tx bun.IDB, packageKinds []string) error {
	return lockPackageKinds(ctx, tx, packageKinds, false)
}
