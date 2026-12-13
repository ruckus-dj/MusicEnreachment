//go:build integration

package persistence

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPipelineDetachedDeliversOnlyAttemptScopedSafeDiagnostics(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	started := time.Now().UTC().Truncate(time.Microsecond)
	retryAt := started.Add(time.Hour)
	parent := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES (?,'refresh_genre_catalog_v1','running','refreshing','{}')`, parent).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	insert := func(name, state, args, metadata string, attemptedAt *time.Time) int64 {
		t.Helper()
		var id int64
		err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,attempt,attempted_at,scheduled_at,state,metadata,finalized_at)
			VALUES (?,'maintenance',?::jsonb,1,?, ?,?::river_job_state,?::jsonb,
				CASE WHEN ? IN ('discarded','cancelled','completed') THEN CURRENT_TIMESTAMP END) RETURNING id`,
			name, args, attemptedAt, retryAt, state, metadata, state).Scan(ctx, &id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	safe := func(at time.Time, attempt int, reason, more string) string {
		return fmt.Sprintf(`{"snoozes":1,"output":{"delivery_attempted_at":%q,"delivery_reason":%q,"delivery_attempt":%d%s}}`,
			at.Format(time.RFC3339Nano), reason, attempt, more)
	}
	retry := insert("snoozed_child", "scheduled", `{}`, safe(started, 2, "http_status", `,"delivery_http_status":503`), &started)
	stale := insert("stale_child", "retryable", `{}`, safe(started.Add(-time.Hour), 1, "http_status", `,"delivery_http_status":503`), &started)
	fallback := insert("completed_with_fallback", "completed", `{}`,
		safe(started, 1, "http_status", `,"delivery_http_status":503,"delivery_failed":true`), &started)
	cancelled := insert("cancelled_after_retry", "cancelled", `{}`, safe(started, 2, "http_status", `,"delivery_http_status":503,"delivery_cancelled":true`), &started)
	unsafe := insert("unsafe_child", "discarded", `{}`, safe(started, 1, "password=secret", `,"delivery_http_status":"503"`), &started)
	unknownReason := insert("unknown_cause_child", "discarded", `{}`, safe(started, 1, "unsupported_reason", `,"delivery_http_status":429`), &started)
	insert("ordinary_scheduled", "scheduled", `{}`, `{}`, nil)
	insert("ordinary_completed", "completed", `{}`, safe(started, 2, "http_status", `,"delivery_failed":true`), &started)
	parentArgs := fmt.Sprintf(`{"operation_id":%q}`, parent)
	represented := insert("genre_catalog_refresh_v1", "retryable", parentArgs, `{}`, &started)
	if _, err := db.NewRaw(`UPDATE operation SET river_job_id=? WHERE id=?`, represented, parent).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	child := insert("child_with_parent", "retryable", parentArgs, safe(started, 1, "http_status", `,"delivery_http_status":503`), &started)

	rows, err := listPipelineDetachedDeliveries(ctx, db)
	if err != nil || len(rows) != 7 {
		t.Fatalf("detached deliveries = %+v, %v", rows, err)
	}
	index := map[int64]PipelineDetachedDelivery{}
	for _, row := range rows {
		index[row.JobID] = row
	}
	if row := index[child]; row.RetryScheduledAt == nil || row.DeliveryReason != "http_status" {
		t.Fatalf("child using parent operation ID disappeared: %+v", row)
	}
	if _, exists := index[represented]; exists {
		t.Fatal("same delivery appears in the operation and detached diagnostics")
	}
	if row := index[retry]; row.RetryScheduledAt == nil || !row.RetryScheduledAt.Equal(retryAt) ||
		row.FinishedAt != nil || row.Attempt != 2 || row.DeliveryReason != "http_status" ||
		row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 503 {
		t.Fatalf("confirmed scheduled retry = %+v", row)
	}
	if row := index[fallback]; row.FinishedAt == nil || row.RetryScheduledAt != nil || row.DeliveryReason != "http_status" ||
		row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 503 {
		t.Fatalf("completed child failure disappeared: %+v", row)
	}
	for _, id := range []int64{stale, unsafe} {
		if row := index[id]; row.DeliveryReason != "reason_unknown" || row.DeliveryHTTPStatus != nil {
			t.Fatalf("unsafe or stale diagnostic exposed: %+v", row)
		}
	}
	if row := index[unknownReason]; row.DeliveryReason != "reason_unknown" ||
		row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 429 {
		t.Fatalf("valid HTTP status was discarded with unknown cause: %+v", row)
	}
	if row := index[cancelled]; row.DeliveryReason != "cancelled" || row.DeliveryHTTPStatus != nil {
		t.Fatalf("cancellation reused an old failure: %+v", row)
	}
}
