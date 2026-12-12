//go:build integration

package persistence

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCurrentOperationsDeliveryReasonsAreSafeAndAttemptScoped(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	operationID := uuid.New()
	attemptedAt := time.Now().UTC().Truncate(time.Microsecond)
	retryAt := attemptedAt.Add(time.Hour)

	var jobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at,scheduled_at)
		VALUES ('genre_catalog_refresh_v1',jsonb_build_object('operation_id',?::text),
			'running','maintenance',2,?,?) RETURNING id`, operationID, attemptedAt, retryAt).Scan(ctx, &jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,river_job_id,input_snapshot)
		VALUES (?,'refresh_genre_catalog_v1','running','refreshing',?,'{}')`, operationID, jobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		jobState    string
		reason      string
		reportedAt  time.Time
		wantDisplay string
		wantRetry   bool
		wantReason  string
		httpJSON    string
		wantHTTP    int
	}{
		{"running hides diagnostic", "running", "http_status", attemptedAt, "running", false, "", "503", 0},
		{"short snooze has actual saved time", "available", "provider_cooldown", attemptedAt, "waiting_retry", true, "provider_cooldown", "", 0},
		{"retry hides previous delivery's diagnosis", "retryable", "http_status", attemptedAt.Add(-time.Minute), "waiting_retry", true, "", "503", 0},
		{"retry rejects arbitrary diagnostic", "retryable", "database_error secret=password", attemptedAt, "waiting_retry", true, "", "", 0},
		{"retry displays provider HTTP failure", "retryable", "http_status", attemptedAt, "waiting_retry", true, "http_status", "503", 503},
		{"retry rejects out of range HTTP status", "retryable", "http_status", attemptedAt, "waiting_retry", true, "http_status", "600", 0},
		{"retry rejects string HTTP status", "retryable", "http_status", attemptedAt, "waiting_retry", true, "http_status", `"503"`, 0},
		{"retry only displays HTTP status with its reason", "retryable", "network_error", attemptedAt, "waiting_retry", true, "network_error", "503", 0},
		{"terminal reason survives", "discarded", "http_status", attemptedAt, "unconfirmed", false, "http_status", "503", 503},
		{"cancellation takes precedence over previous retry", "cancelled", "http_status", attemptedAt, "unconfirmed", false, "cancelled", "503", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := db.NewRaw(`UPDATE river_job SET state=?::river_job_state,
				finalized_at=CASE WHEN ? IN ('discarded','cancelled') THEN CURRENT_TIMESTAMP END,
				metadata=jsonb_build_object('snoozes',1,'output',jsonb_build_object(
					'delivery_attempted_at',?::timestamptz, 'delivery_reason',?::text, 'delivery_http_status',NULLIF(?,'')::jsonb)) WHERE id=?`,
				tt.jobState, tt.jobState, tt.reportedAt, tt.reason, tt.httpJSON, jobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			// Status filtering and status sorting project dispatch data before
			// paging; ordinary reads apply the same projection after paging.
			for _, sort := range []string{"state", ""} {
				rows, _, err := repo.ListCurrentOperations(ctx, CurrentOperationsFilter{Status: "all", Sort: sort})
				if err != nil || len(rows) != 1 {
					t.Fatalf("current operations: got %d rows, err=%v", len(rows), err)
				}
				row := rows[0]
				if row.DisplayState != tt.wantDisplay || row.Stage != "refreshing" || row.State != "running" {
					t.Fatalf("operation status = %s/%s/%s", row.DisplayState, row.State, row.Stage)
				}
				if got := row.RetryScheduledAt; tt.wantRetry != (got != nil) || (got != nil && !got.Equal(retryAt)) {
					t.Fatalf("retry schedule = %v; want persisted schedule: %t", got, tt.wantRetry)
				}
				if got := row.DeliveryReason; (tt.wantReason == "") != (got == nil) || (got != nil && *got != tt.wantReason) {
					t.Fatalf("delivery reason = %v; want %q", got, tt.wantReason)
				}
				if got := row.DeliveryHTTPStatus; (tt.wantHTTP == 0) != (got == nil) || (got != nil && *got != tt.wantHTTP) {
					t.Fatalf("delivery HTTP status = %v; want %d", got, tt.wantHTTP)
				}
			}
		})
	}
}
