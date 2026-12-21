//go:build integration

package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func CreateConcurrentMatchingRelease(ctx context.Context, tx bun.Tx, provider, release uuid.UUID, policy string) (uuid.UUID, error) {
	id, _, err := ensureLocalRelease(ctx, tx, provider, release, "Fixture Album", materializationAuthority{
		method: "automatic", policyVersion: &policy, bindings: make(matchingBindingChanges),
	})
	return id, err
}
