//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type scanRetryFailingRiver struct {
	RiverInserter
	calls int
}

type missingScanRetryArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (missingScanRetryArgs) Kind() string { return "scan_source_v1" }

func TestSourceScanRetryRestoresPrunedDeliveryPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	manager := NewSetupManagerRepository(db)
	root := &SourceRoot{ID: uuid.New(), ConfiguredPath: t.TempDir(), DisplayName: "Music", ProcessingMode: "in_place"}
	if err := NewSourceInventoryRepository(db).CreateSourceRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	snapshot, err := json.Marshal(sourceScanSnapshot{SchemaVersion: 3, SourceRootID: root.ID})
	if err != nil {
		t.Fatal(err)
	}
	missingID := int64(9000000)
	safeError := "scan failed"
	finished := time.Now()
	op := &Operation{ID: id, Kind: sourceScanOperationKind, State: "failed", Stage: "traversing",
		InputSnapshot: snapshot, TargetSourceRootID: &root.ID, Attempt: 1, RiverJobID: &missingID, SafeError: &safeError, FinishedAt: &finished}
	if err := manager.CreateOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	opts := &river.InsertOpts{Queue: "source-scan"}
	if _, err := manager.RetrySourceScanOperationAndEnqueue(ctx, id, client, missingScanRetryArgs{OperationID: uuid.New()}, opts); err == nil {
		t.Fatal("retry accepted a replacement targeting another operation")
	}
	retried, err := manager.RetrySourceScanOperationAndEnqueue(ctx, id, client, missingScanRetryArgs{OperationID: id}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if retried.ID != id || retried.Attempt != 2 || retried.State != "queued" ||
		retried.RiverJobID == nil || *retried.RiverJobID == missingID {
		t.Fatalf("unexpected replacement delivery: %+v", retried)
	}
	var matches bool
	if err := db.NewRaw(`SELECT kind='scan_source_v1' AND queue='source-scan' AND state='available'
		AND args=jsonb_build_object('operation_id', ?::text) FROM river_job WHERE id=?`,
		id.String(), *retried.RiverJobID).Scan(ctx, &matches); err != nil || !matches {
		t.Fatalf("replacement job matches=%t, err=%v", matches, err)
	}
}

func (r *scanRetryFailingRiver) JobRetryTx(context.Context, *sql.Tx, int64) (*rivertype.JobRow, error) {
	r.calls++
	return nil, errors.New("retry failed")
}

func TestSourceScanRetryRejectsUnsafeDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	for _, tc := range []struct {
		name, state, kind string
		args              func(uuid.UUID) string
	}{
		{"live", "available", "scan_source_v1", func(id uuid.UUID) string { return `{"operation_id":"` + id.String() + `"}` }},
		{"wrong kind", "discarded", "other", func(id uuid.UUID) string { return `{"operation_id":"` + id.String() + `"}` }},
		{"wrong operation", "discarded", "scan_source_v1", func(uuid.UUID) string { return `{"operation_id":"` + uuid.NewString() + `"}` }},
		{"extra args", "discarded", "scan_source_v1", func(id uuid.UUID) string { return `{"operation_id":"` + id.String() + `","extra":true}` }},
		{"retry failure", "discarded", "scan_source_v1", func(id uuid.UUID) string { return `{"operation_id":"` + id.String() + `"}` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			manager := NewSetupManagerRepository(db)
			inventory := NewSourceInventoryRepository(db)
			root := &SourceRoot{ID: uuid.New(), ConfiguredPath: t.TempDir(), DisplayName: "Music", ProcessingMode: "in_place"}
			if err := inventory.CreateSourceRoot(ctx, root); err != nil {
				t.Fatal(err)
			}
			id := uuid.New()
			snapshot, err := json.Marshal(sourceScanSnapshot{SchemaVersion: 3, SourceRootID: root.ID})
			if err != nil {
				t.Fatal(err)
			}
			var jobID int64
			if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,finalized_at)
				VALUES (?, ?::jsonb, ?::river_job_state, 'source_scan', 1,
					CASE WHEN ? = 'discarded' THEN now() ELSE NULL END) RETURNING id`,
				tc.kind, tc.args(id), tc.state, tc.state).Scan(ctx, &jobID); err != nil {
				t.Fatal(err)
			}
			safeError := "scan failed"
			finished := time.Now()
			op := &Operation{ID: id, Kind: sourceScanOperationKind, State: "failed", Stage: "traversing",
				InputSnapshot: snapshot, TargetSourceRootID: &root.ID, Attempt: 1, RiverJobID: &jobID, SafeError: &safeError, FinishedAt: &finished}
			if err := manager.CreateOperation(ctx, op); err != nil {
				t.Fatal(err)
			}
			client := &scanRetryFailingRiver{}
			if _, err := manager.RetrySourceScanOperationAndEnqueue(ctx, id, client, nil, nil); err == nil {
				t.Fatal("expected retry to fail")
			}
			expectedCalls := 0
			if tc.name == "retry failure" {
				expectedCalls = 1
			}
			if client.calls != expectedCalls {
				t.Fatalf("River retry calls = %d, want %d", client.calls, expectedCalls)
			}
			var state string
			var attempt int
			if err := db.NewRaw(`SELECT state, attempt FROM operation WHERE id=?`, id).Scan(ctx, &state, &attempt); err != nil {
				t.Fatal(err)
			}
			if state != "failed" || attempt != 1 {
				t.Fatalf("operation changed after failed retry: state=%s attempt=%d", state, attempt)
			}
		})
	}
}
