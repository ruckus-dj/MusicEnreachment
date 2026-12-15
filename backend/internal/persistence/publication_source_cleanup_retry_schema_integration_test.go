//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Keep the SQL-guard cases on one admitted retry: setting up the publication
// cleanup lifecycle is deliberately expensive, while each rejected mutation is
// isolated by its own rolled-back transaction.
func TestPublicationSourceCleanupExplicitRetrySchemaGuardsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, fixture, repository, _, originalID := failedPublicationSourceCleanupForRetry(t)
	result, err := repository.AdmitPublicationSourceCleanupExplicitRetry(ctx, originalID, new(publicationSourceCleanupTestInserter))
	if err != nil || result.OperationID == uuid.Nil || len(result.Blockers) != 0 {
		t.Fatalf("admit valid grant baseline: %+v, %v", result, err)
	}
	var grant SourceCleanupExplicitRetry
	if err := fixture.db.NewSelect().Model(&grant).Where("recovery_operation_id = ?", result.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	var op Operation
	if err := fixture.db.NewSelect().Model(&op).Where("id=?", result.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	op.ID = uuid.New()
	if err := repository.CreateOperation(ctx, &op); err == nil || !strings.Contains(err.Error(), "require dedicated admission") {
		t.Fatalf("generic creation of retry without a grant: %v", err)
	}
	if err := repository.CreateOperationAndEnqueue(ctx, &op, new(publicationSourceCleanupTestInserter), publicationSourceCleanupRetryJobArgs{OperationID: op.ID}, nil); err == nil || !strings.Contains(err.Error(), "require dedicated admission") {
		t.Fatalf("generic enqueue of retry without a grant: %v", err)
	}

	// PostgreSQL CHECK treats NULL as success unless the expression is TRUE.
	// Prove the all-NULL baseline first, then reject all six partial-null masks.
	for mask := 1; mask < 7; mask++ {
		sets, args := make([]string, 0, 3), make([]any, 0, 4)
		fields, values := []string{"consumed_application_attempt", "consumed_river_job_id", "consumed_claim_uuid"}, []any{2, int64(987654321), uuid.New()}
		for i, field := range fields {
			if mask&(1<<i) != 0 {
				sets = append(sets, field+" = NULL")
			} else {
				sets = append(sets, field+" = ?")
				args = append(args, values[i])
			}
		}
		args = append(args, grant.ID)
		assertRetrySchemaRejects(t, ctx, fixture.db, "source_cleanup_explicit_retry_consumption_complete", func(tx bun.Tx) error {
			_, err := tx.NewRaw("UPDATE source_cleanup_explicit_retry SET "+strings.Join(sets, ",")+" WHERE id = ?", args...).Exec(ctx)
			return err
		})
	}

	var fresh publicationSourceCleanupRetryBinding
	if err := decodeStrictJSON(grant.Binding, &fresh); err != nil || !fresh.valid() {
		t.Fatalf("admitted binding is invalid: %+v, %v", fresh, err)
	}
	if same, err := publicationSourceCleanupRetryBindingMatches(ctx, fixture.db, fresh, grant); err != nil || !same {
		t.Fatalf("admitted binding does not match: %t, %v", same, err)
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"non-object", nil},
		{"empty-object", func(b map[string]any) { clear(b) }},
		{"missing-version", func(b map[string]any) { delete(b, "version") }},
		{"non-integer-version", func(b map[string]any) { b["version"] = json.Number("1.0") }},
		{"missing-original-identity", func(b map[string]any) { delete(b, "original_operation_id") }},
		{"wrong-original-identity", func(b map[string]any) { b["original_operation_id"] = uuid.NewString() }},
		{"item-object-missing-key", func(b map[string]any) { b["items"].([]any)[0].(map[string]any)["work_id"] = nil }},
		{"null-item", func(b map[string]any) { b["items"] = []any{nil} }},
		{"wrong-type", func(b map[string]any) { b["original_application_attempt"] = "1" }},
		{"missing-nullable-item-key", func(b map[string]any) { delete(b["items"].([]any)[0].(map[string]any), "safe_error") }},
		{"extra-item-key", func(b map[string]any) { b["items"].([]any)[0].(map[string]any)["unknown"] = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Compare malformed retained evidence at the application boundary.
			// An otherwise equivalent decode could silently drop missing keys.
			var encoded []byte
			if tc.mutate == nil {
				encoded = []byte("null")
			} else {
				var candidate map[string]any
				if err := json.Unmarshal(grant.Binding, &candidate); err != nil {
					t.Fatal(err)
				}
				tc.mutate(candidate)
				var err error
				encoded, err = json.Marshal(candidate)
				if err != nil {
					t.Fatal(err)
				}
			}
			malformed := grant
			malformed.Binding = encoded
			if same, err := publicationSourceCleanupRetryBindingMatches(ctx, fixture.db, fresh, malformed); err != nil || same {
				t.Fatalf("malformed retained binding matched: %t, %v", same, err)
			}
		})
	}
	wrongColumns := grant
	wrongColumns.PublicationGeneration = uuid.New()
	if same, err := publicationSourceCleanupRetryBindingMatches(ctx, fixture.db, fresh, wrongColumns); err != nil || same {
		t.Fatalf("binding with inconsistent grant columns matched: %t, %v", same, err)
	}

	var recoveryJobID int64
	if err := fixture.db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, grant.RecoveryOperationID).Scan(ctx, &recoveryJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.NewRaw(`UPDATE river_job SET state='running',attempt=1,queue=?,attempted_at=clock_timestamp() WHERE id=?`, MaintenanceQueue, recoveryJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	guard := PublicationSourceCleanupDeliveryGuard{OperationID: grant.RecoveryOperationID, ApplicationAttempt: 1,
		RiverJobID: recoveryJobID, RiverAttempt: 1, ClaimUUID: uuid.New(), BootUUID: uuid.New(),
		DeliveryToken: "test-owned-recovery", Epoch: grant.Epoch, PositionID: grant.PositionID}
	for _, want := range []PublicationDeliveryClaimOutcome{PublicationDeliveryAcquired, PublicationDeliveryAlreadyOwned} {
		if got, err := repository.ClaimPublicationSourceCleanupExplicitRetryDelivery(ctx, guard); err != nil || got != want {
			t.Fatalf("claim existing grant=%q,%v; want %q", got, err, want)
		}
	}
	foreign := guard
	foreign.ClaimUUID = uuid.New()
	if got, err := repository.ClaimPublicationSourceCleanupExplicitRetryDelivery(ctx, foreign); err != nil || got != PublicationDeliveryBlocked {
		t.Fatalf("rebind consumed grant=%q,%v; want blocked", got, err)
	}
	if err := fixture.db.NewSelect().Model(&grant).WherePK().Scan(ctx); err != nil || grant.ConsumedClaimUUID == nil || *grant.ConsumedClaimUUID != guard.ClaimUUID {
		t.Fatalf("original grant consumption changed: %+v, %v", grant, err)
	}

}

func assertRetrySchemaRejects(t *testing.T, ctx context.Context, db *bun.DB, message string, mutate func(bun.Tx) error) {
	t.Helper()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error { return mutate(tx) })
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("schema mutation error = %v, want %q", err, message)
	}
}
