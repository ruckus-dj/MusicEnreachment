//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func assertRetryStateBeforeAdmission(t *testing.T, ctx context.Context, repository *SetupManagerRepository, originalID uuid.UUID) {
	t.Helper()
	state, err := repository.ReadPublicationSourceCleanupExplicitRetryState(ctx, originalID)
	if err != nil {
		t.Fatal(err)
	}
	if state.OperationID != originalID || state.Kind != "cleanup_publication_sources_v1" || state.State != "failed" || state.Stage != "cleanup_recovery_required" || !state.SnapshotValid || state.PositionID == uuid.Nil || state.OutputEpoch == uuid.Nil {
		t.Fatalf("failed original advisory state = %+v", state)
	}
	if state.CurrentGrant || state.RecoveryFrontier {
		t.Fatalf("initial state unexpectedly reports recovery grant/frontier: %+v", state)
	}
}

func assertQueuedRetryState(t *testing.T, ctx context.Context, fixture publicationExecutionFixture, repository *SetupManagerRepository, originalID, recoveryID uuid.UUID) {
	t.Helper()
	state, err := repository.ReadPublicationSourceCleanupExplicitRetryState(ctx, originalID)
	if err != nil {
		t.Fatal(err)
	}
	if !state.CurrentGrant || !state.RecoveryGrantValid || state.RecoveryOperationID != recoveryID || state.RecoveryKind != "retry_publication_sources_v1" || state.RecoveryState != "queued" || state.RecoveryStage != "queued" || !state.RecoverySnapshotValid || state.RecoveryClaimState != "" || state.RecoveryFrontier {
		t.Fatalf("queued recovery advisory state = %+v", state)
	}
	// Reading routing metadata must not claim or consume the new grant.
	var consumed int
	if err := fixture.db.NewRaw(`SELECT count(*) FROM source_cleanup_explicit_retry WHERE recovery_operation_id=? AND consumed_claim_uuid IS NOT NULL`, recoveryID).Scan(ctx, &consumed); err != nil || consumed != 0 {
		t.Fatalf("selector changed retry grant consumption: count=%d err=%v", consumed, err)
	}
}
