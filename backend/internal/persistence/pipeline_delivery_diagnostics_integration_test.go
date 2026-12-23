//go:build integration

package persistence

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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
	retry := insert("snoozed_child", "scheduled", `{}`, safe(started, 2, "http_status",
		`,"delivery_http_status":503,"delivery_action":"provider_request","delivery_stage":"http_request",
		"delivery_duration_ms":0,"delivery_duration_basis":"http_exchange"`), &started)
	stale := insert("stale_child", "retryable", `{}`, safe(started.Add(-time.Hour), 1, "http_status",
		`,"delivery_http_status":503,"delivery_duration_ms":123,"delivery_duration_basis":"http_exchange"`), &started)
	fallback := insert("completed_with_fallback", "completed", `{}`,
		safe(started, 1, "http_status", `,"delivery_http_status":503,"delivery_failed":true`), &started)
	cancelled := insert("cancelled_after_retry", "cancelled", `{}`, safe(started, 2, "http_status", `,"delivery_http_status":503,"delivery_cancelled":true`), &started)
	adminCancelled := insert("admin_cancelled", "cancelled", `{}`, safe(started, 1, "http_status",
		`,"delivery_http_status":503,"delivery_stage":"http_request"`), &started)
	unsafe := insert("unsafe_child", "discarded", `{}`, safe(started, 1, "password=secret", `,"delivery_http_status":"503"`), &started)
	unknownReason := insert("unknown_cause_child", "discarded", `{}`, safe(started, 1, "unsupported_reason",
		`,"delivery_http_status":429,"delivery_action":"secret-url","delivery_stage":"reading_state","delivery_sqlstate":"secret-password","delivery_os_code":13`), &started)
	workerCancelled := insert("worker_cancelled", "cancelled", `{}`, safe(started, 1, "invalid_input",
		`,"delivery_cancelled":true,"delivery_action":"analyze_source"`), &started)
	workerCancelledWithoutCause := insert("worker_cancelled_unknown_cause", "cancelled", `{}`, safe(started, 1, "unsupported_reason",
		`,"delivery_cancelled":true,"delivery_action":"analyze_source"`), &started)
	insert("ordinary_scheduled", "scheduled", `{}`, `{}`, nil)
	insert("ordinary_completed", "completed", `{}`, safe(started, 2, "http_status", `,"delivery_failed":true`), &started)
	parentArgs := fmt.Sprintf(`{"operation_id":%q}`, parent)
	represented := insert("genre_catalog_refresh_v1", "retryable", parentArgs, `{}`, &started)
	if _, err := db.NewRaw(`UPDATE operation SET river_job_id=? WHERE id=?`, represented, parent).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	child := insert("child_with_parent", "retryable", parentArgs, safe(started, 1, "http_status", `,"delivery_http_status":503`), &started)

	rows, err := listPipelineDetachedDeliveries(ctx, db)
	if err != nil || len(rows) != 10 {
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
	ms := 0
	wantRetry := DeliveryDiagnostic{
		Reference: (deliverydiagnostic.ExecutionStamp{JobID: retry, Attempt: 2, AttemptedAt: started}).Reference(),
		Action:    deliverydiagnostic.ActionProviderRequest, Stage: deliverydiagnostic.StageHTTPRequest,
		DurationMS: &ms, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
	}
	if got := index[retry].DeliveryDiagnostic; !reflect.DeepEqual(got, &wantRetry) {
		t.Fatalf("snoozed retry detail = %+v; want %+v", got, wantRetry)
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
	wantUnknown := DeliveryDiagnostic{
		Reference: (deliverydiagnostic.ExecutionStamp{JobID: unknownReason, Attempt: 1, AttemptedAt: started}).Reference(),
		Stage:     deliverydiagnostic.StageReadingState, OSCode: 13,
	}
	if got := index[unknownReason].DeliveryDiagnostic; got == nil || *got != wantUnknown {
		t.Fatalf("unknown reason lost safe independent facts or leaked a secret: %+v", got)
	}
	if index[stale].DeliveryDiagnostic != nil {
		t.Fatal("stale delivery unexpectedly has diagnostic detail")
	}
	for _, id := range []int64{cancelled, adminCancelled} {
		if row := index[id]; row.DeliveryReason != "cancelled" || row.DeliveryHTTPStatus != nil || row.DeliveryDiagnostic != nil {
			t.Fatalf("cancellation reused unconfirmed worker evidence: %+v", row)
		}
	}
	if row := index[workerCancelledWithoutCause]; row.DeliveryReason != "cancelled" ||
		row.DeliveryDiagnostic == nil || row.DeliveryDiagnostic.Action != deliverydiagnostic.ActionAnalyzeSource {
		t.Fatalf("known cancellation lost its fallback or its valid details: %+v", row)
	}
	if row := index[workerCancelled]; row.DeliveryReason != "invalid_input" ||
		row.DeliveryDiagnostic == nil || row.DeliveryDiagnostic.Action != deliverydiagnostic.ActionAnalyzeSource {
		t.Fatalf("current worker cancellation lost its diagnostic: %+v", row)
	}
}

func TestCurrentOrdinaryRetryUsesExactRiverOutputWithoutDetachedDuplicate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	started := time.Now().UTC().Truncate(time.Microsecond)
	retryAt := started.Add(time.Hour)
	operationID := uuid.New()
	var jobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,attempt,attempted_at,scheduled_at,state,metadata)
		VALUES ('genre_catalog_refresh_v1','provider-musicbrainz',jsonb_build_object('operation_id',?::text),
			1,?,?,'scheduled',jsonb_build_object('snoozes',1,'output',jsonb_build_object(
				'delivery_attempted_at',?::timestamptz,'delivery_attempt',2,'delivery_reason','http_status',
				'delivery_http_status',503,'delivery_action','provider_request','delivery_stage','http_request',
				'delivery_impact','waiting','delivery_next_step','wait','raw_error','unapproved secret',
				'delivery_cleanup',jsonb_build_object('delivery_reason','permission_denied','delivery_os_code',13,
					'delivery_stage','cleaning_up','delivery_duration_ms',15,'delivery_duration_basis','response_body',
					'delivery_cleanup',jsonb_build_object('delivery_os_code',25)))))
		RETURNING id`, operationID, started, retryAt, started).Scan(ctx, &jobID); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,safe_error,river_job_id)
		VALUES (?,'refresh_genre_catalog_v1','running','refreshing','{}',4,'Known safe error.',?)`, operationID, jobID)
	read := func() CurrentOperationRow {
		t.Helper()
		rows, total, _, err := NewSetupManagerRepository(db).ListCurrentOperationsWithIssueCount(ctx, CurrentOperationsFilter{Status: "all"})
		if err != nil || len(rows) != 1 || total != 1 {
			t.Fatalf("read after reopening projection: rows=%+v total=%d err=%v", rows, total, err)
		}
		detached, err := listPipelineDetachedDeliveries(ctx, db)
		if err != nil || len(detached) != 0 {
			t.Fatalf("owned retry doubled as detached: rows=%+v err=%v", detached, err)
		}
		if rows[0].SafeError == nil || *rows[0].SafeError != "Known safe error." ||
			rows[0].ApplicationAttempt == nil || *rows[0].ApplicationAttempt != 4 {
			t.Fatalf("known safe error or distinct operation attempt was lost: %+v", rows[0])
		}
		return rows[0]
	}

	for range 2 {
		row := read()
		detail := row.DeliveryDiagnostic
		wantReference := (deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: 2, AttemptedAt: started}).Reference()
		if row.DisplayState != "waiting_retry" || row.RetryScheduledAt == nil || !row.RetryScheduledAt.Equal(retryAt) ||
			row.DeliveryReason == nil || *row.DeliveryReason != "http_status" ||
			row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 503 || row.RiverAttempt == nil || *row.RiverAttempt != 2 ||
			detail == nil || detail.Reference != wantReference || detail.Action != deliverydiagnostic.ActionProviderRequest ||
			detail.Impact != "waiting" || detail.NextStep != "wait" ||
			detail.Cleanup == nil || detail.Cleanup.OSCode != 13 || detail.Cleanup.Cleanup != nil ||
			detail.Cleanup.DurationMS == nil || *detail.Cleanup.DurationMS != 15 ||
			detail.Cleanup.DurationBasis != deliverydiagnostic.DurationBasisResponseBody {
			t.Fatalf("known snoozed retry lost its stamped evidence: row=%+v detail=%+v", row, detail)
		}
	}
	exec(`UPDATE river_job SET state='retryable',metadata=metadata-'snoozes' WHERE id=?`, jobID)
	row := read()
	if row.DisplayState != "waiting_retry" || row.RetryScheduledAt == nil || row.DeliveryDiagnostic != nil ||
		row.DeliveryReason != nil {
		t.Fatalf("ordinary retry reused mismatched attempt: %+v", row)
	}
	exec(`UPDATE river_job SET attempt=2 WHERE id=?`, jobID)
	row = read()
	if row.DisplayState != "waiting_retry" || row.DeliveryReason == nil || *row.DeliveryReason != "http_status" {
		t.Fatalf("ordinary retry lost exact reason: %+v", row)
	}
	exec(`UPDATE river_job SET state='scheduled',attempt=1,metadata=metadata||'{"snoozes":2}'::jsonb WHERE id=?`, jobID)
	exec(`UPDATE river_job SET attempted_at=? WHERE id=?`, started.Add(time.Minute), jobID)
	row = read()
	if row.DisplayState != "waiting_retry" || row.RetryScheduledAt == nil || row.DeliveryReason != nil ||
		row.DeliveryDiagnostic != nil || row.DeliveryHTTPStatus != nil || row.RiverAttempt != nil {
		t.Fatalf("snooze reused stale attempt output: %+v", row)
	}
	exec(`UPDATE river_job SET state='running',attempt=2 WHERE id=?`, jobID)
	row = read()
	if row.DisplayState != "running" || row.RetryScheduledAt != nil || row.DeliveryReason != nil || row.DeliveryDiagnostic != nil {
		t.Fatalf("uncommitted schedule or stale evidence leaked to running attempt: %+v", row)
	}
}
