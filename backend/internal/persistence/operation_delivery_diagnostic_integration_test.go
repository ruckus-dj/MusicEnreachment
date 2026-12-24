//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type operationDiagnosticFixture struct {
	db    *bun.DB
	store *OperationDiagnosticStore
	id    uuid.UUID
	stamp deliverydiagnostic.ExecutionStamp
}

func newOperationDiagnosticFixture(t *testing.T) operationDiagnosticFixture {
	t.Helper()
	return seedOperationDiagnostic(t, testpostgres.OpenMigratedWithRiver(t))
}

func seedOperationDiagnostic(t *testing.T, db *bun.DB) operationDiagnosticFixture {
	t.Helper()
	f := operationDiagnosticFixture{
		db: db, store: NewOperationDiagnosticStore(db.DB), id: uuid.New(),
		stamp: deliverydiagnostic.ExecutionStamp{Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)},
	}
	f.stamp.JobID = f.insertJob(t, f.id, "genre_catalog_refresh_v1", MusicBrainzFetchQueue)
	f.exec(t, `INSERT INTO operation(id,kind,state,stage,river_job_id,input_snapshot)
		VALUES (?,'refresh_genre_catalog_v1','running','refreshing',?,'{}')`, f.id, f.stamp.JobID)
	return f
}

func (f operationDiagnosticFixture) insertJob(t *testing.T, operationID uuid.UUID, kind, queue string) int64 {
	t.Helper()
	var id int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at)
		VALUES (?,jsonb_build_object('operation_id',?::text),'running',?,?,?) RETURNING id`,
		kind, operationID, queue, f.stamp.Attempt, f.stamp.AttemptedAt).Scan(t.Context(), &id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f operationDiagnosticFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f operationDiagnosticFixture) find(t *testing.T, stamp deliverydiagnostic.ExecutionStamp, want bool) OperationDiagnosticOwner {
	t.Helper()
	owner, found, err := f.store.FindOwner(t.Context(), stamp, f.id)
	if found != want || err != nil {
		t.Fatalf("find owner for %+v: found=%v err=%v, want found=%v", stamp, found, err, want)
	}
	return owner
}

func (f operationDiagnosticFixture) record(t *testing.T, owner OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp,
	facts deliverydiagnostic.Facts, businessFailed, wantChanged bool,
) {
	t.Helper()
	changed, err := f.store.Record(t.Context(), owner, stamp, facts, businessFailed)
	if changed != wantChanged || err != nil {
		t.Fatalf("record: changed=%v err=%v, want changed=%v", changed, err, wantChanged)
	}
}

func (f operationDiagnosticFixture) assertCurrent(t *testing.T, display, reason string, httpStatus int, retryAt time.Time, diagnostic ...DeliveryDiagnostic) {
	t.Helper()
	repo := NewSetupManagerRepository(f.db)
	// Both status sorting (before paging) and ordinary reads use this projection.
	for _, sort := range []string{"state", ""} {
		rows, _, _, err := repo.ListCurrentOperationsWithIssueCount(t.Context(), CurrentOperationsFilter{Status: "all", Sort: sort})
		if err != nil || len(rows) != 1 {
			t.Fatalf("current operations: got %d rows, err=%v", len(rows), err)
		}
		row := rows[0]
		if row.DisplayState != display {
			t.Fatalf("operation display state = %s; want %s", row.DisplayState, display)
		}
		if got := row.RetryScheduledAt; (got == nil) != retryAt.IsZero() || (got != nil && !got.Equal(retryAt)) {
			t.Fatalf("retry schedule = %v; want persisted schedule %v", got, retryAt)
		}
		if got := row.DeliveryReason; (got == nil) != (reason == "") || (got != nil && *got != reason) {
			t.Fatalf("delivery reason = %v; want %q (row %+v)", got, reason, row)
		}
		if got := row.DeliveryHTTPStatus; (got == nil) != (httpStatus == 0) || (got != nil && *got != httpStatus) {
			t.Fatalf("delivery HTTP status = %v; want %d", got, httpStatus)
		}
		if got := row.DeliveryDiagnostic; (len(diagnostic) == 0 && got != nil) ||
			(len(diagnostic) != 0 && !reflect.DeepEqual(got, &diagnostic[0])) {
			t.Fatalf("delivery diagnostic = %+v; want %v", got, diagnostic)
		}
	}
}

func TestOperationDiagnosticSameAttemptNewStart(t *testing.T) {
	t.Parallel()
	f := newOperationDiagnosticFixture(t)
	owner := f.find(t, f.stamp, true)
	retryAt := f.stamp.AttemptedAt.Add(time.Hour)
	ms := 0
	httpFailure := deliverydiagnostic.Facts{
		Reason: "http_status", HTTPStatus: 503, DurationMS: &ms, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
	}
	f.record(t, owner, f.stamp, httpFailure, false, true)
	f.record(t, owner, f.stamp, deliverydiagnostic.Facts{}, false, false) // no-work ack
	f.assertCurrent(t, "running", "", 0, time.Time{})

	// Snoozing restores the counter but not the last execution timestamp.
	f.exec(t, `UPDATE river_job SET state='available',attempt=attempt-1,metadata='{"snoozes":1}',scheduled_at=? WHERE id=?`,
		retryAt, f.stamp.JobID)
	f.assertCurrent(t, "waiting_retry", "http_status", 503, retryAt, DeliveryDiagnostic{
		Reference: f.stamp.Reference(), DurationMS: &ms, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
	})
	f.record(t, owner, f.stamp, httpFailure, false, false)

	// The next pickup reuses the actual attempt number. The old stamp can no
	// longer read or write the slot even when the new execution is running.
	next := f.stamp
	next.AttemptedAt = retryAt
	f.exec(t, `UPDATE river_job SET state='running',attempt=attempt+1,attempted_at=? WHERE id=?`, next.AttemptedAt, next.JobID)
	f.find(t, f.stamp, false)
	nextOwner := f.find(t, next, true)
	f.record(t, owner, f.stamp, httpFailure, false, false)
	f.exec(t, `UPDATE river_job SET state='retryable',scheduled_at=?,
		metadata=metadata || jsonb_build_object('output',jsonb_build_object(
			'delivery_attempted_at',?::timestamptz,'delivery_reason','http_status','delivery_http_status',503))
		WHERE id=?`, retryAt, next.AttemptedAt, next.JobID)
	f.assertCurrent(t, "waiting_retry", "", 0, retryAt)

	f.exec(t, `UPDATE river_job SET state='running' WHERE id=?`, next.JobID)
	f.record(t, nextOwner, next, deliverydiagnostic.Facts{
		Reason: "secret: password", Action: "secret: url", Stage: deliverydiagnostic.StageHTTPRequest,
		HTTPStatus: 429, Cleanup: &deliverydiagnostic.Facts{Reason: "secret: token", OSCode: 13},
	}, false, true)
	f.record(t, owner, f.stamp, httpFailure, false, false)
	var facts string
	if err := f.db.NewRaw(`SELECT facts::text FROM operation_delivery_diagnostic WHERE operation_id=?`, f.id).Scan(t.Context(), &facts); err != nil {
		t.Fatal(err)
	}
	var parsed deliverydiagnostic.Facts
	if err := json.Unmarshal([]byte(facts), &parsed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(facts, "secret") || parsed.Reason != "reason_unknown" || parsed.Action != "" ||
		parsed.Stage != deliverydiagnostic.StageHTTPRequest || parsed.HTTPStatus != 429 ||
		parsed.Cleanup == nil || parsed.Cleanup.Reason != "reason_unknown" || parsed.Cleanup.OSCode != 13 {
		t.Fatalf("unexpected persisted facts: %s", facts)
	}
	f.exec(t, `UPDATE river_job SET state='retryable' WHERE id=?`, next.JobID)
	f.assertCurrent(t, "waiting_retry", "reason_unknown", 429, retryAt, DeliveryDiagnostic{
		Reference: next.Reference(), Stage: deliverydiagnostic.StageHTTPRequest,
		Cleanup: &deliverydiagnostic.Facts{Reason: "reason_unknown", OSCode: 13},
	})
	// Even a malformed stored projection value must not escape or raise SQL errors.
	f.exec(t, `UPDATE operation_delivery_diagnostic SET facts='{
		"delivery_reason":{"token":"secret"},
		"delivery_action":"secret-URL",
		"delivery_stage":"saving_result",
		"delivery_http_status":"503",
		"delivery_sqlstate":"55P03",
		"delivery_database_action":"lock_publication_binding_rows",
		"delivery_os_code":13,
		"delivery_duration_ms":9999999999,
		"delivery_duration_basis":"http_exchange",
		"delivery_cleanup":{
			"delivery_reason":"secret-argument",
			"delivery_duration_ms":0,
			"delivery_duration_basis":"secret-basis"
		}
	}' WHERE operation_id=?`, f.id)
	detail := DeliveryDiagnostic{
		Reference: next.Reference(), Stage: deliverydiagnostic.StageSavingResult, OSCode: 13,
		SQLState: "55P03", DatabaseAction: deliverydiagnostic.LockPublicationBindingRows,
	}
	f.assertCurrent(t, "waiting_retry", "reason_unknown", 0, retryAt, detail)
	f.exec(t, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, next.JobID)
	f.assertCurrent(t, "unconfirmed", "reason_unknown", 0, time.Time{}, detail)
	f.exec(t, `UPDATE river_job SET state='cancelled' WHERE id=?`, next.JobID)
	f.assertCurrent(t, "unconfirmed", "cancelled", 0, time.Time{})
}

func TestRiverDiagnosticOutputRejectsStaleStartForDetachedDelivery(t *testing.T) {
	t.Parallel()

	f := newOperationDiagnosticFixture(t)
	first := f.stamp
	first.JobID = f.insertJob(t, uuid.Nil, "library_edition_artwork_v1", "library-release-covers")
	next := first
	next.AttemptedAt = first.AttemptedAt.Add(time.Second)
	f.exec(t, `UPDATE river_job SET attempted_at=? WHERE id=?`, next.AttemptedAt, next.JobID)
	if err := f.store.RecordOutput(t.Context(), next, deliverydiagnostic.DeliveryOutput{
		Facts: deliverydiagnostic.Facts{Reason: "http_deadline"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecordOutput(t.Context(), first, deliverydiagnostic.DeliveryOutput{
		Facts: deliverydiagnostic.Facts{Reason: "cancelled"},
	}); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := f.db.NewRaw(`SELECT metadata->'output'->>'delivery_reason' FROM river_job WHERE id=?`,
		next.JobID).Scan(t.Context(), &reason); err != nil || reason != "http_deadline" {
		t.Fatalf("new execution lost its diagnostic: reason=%q err=%v", reason, err)
	}
}

func TestOperationDiagnosticReplacementAndDurableSuccess(t *testing.T) {
	t.Parallel()
	f := newOperationDiagnosticFixture(t)
	owner := f.find(t, f.stamp, true)
	facts := deliverydiagnostic.Facts{Reason: "network_error"}
	f.record(t, owner, f.stamp, facts, false, true)
	f.exec(t, `UPDATE operation SET attempt=attempt+1 WHERE id=?`, f.id)
	f.record(t, owner, f.stamp, facts, false, false)
	owner = f.find(t, f.stamp, true)
	for _, tc := range []struct {
		name        string
		operationID uuid.UUID
		kind, queue string
	}{
		{"wrong args", uuid.New(), "genre_catalog_refresh_v1", MusicBrainzFetchQueue},
		{"wrong kind", f.id, "provider_fetch_v1", MusicBrainzFetchQueue},
		{"wrong queue", f.id, "genre_catalog_refresh_v1", MaintenanceQueue},
		{"direct owner", f.id, "genre_catalog_refresh_v1", MusicBrainzFetchQueue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamp := f.stamp
			stamp.JobID = f.insertJob(t, tc.operationID, tc.kind, tc.queue)
			f.exec(t, `UPDATE operation SET river_job_id=? WHERE id=?`, stamp.JobID, f.id)
			f.record(t, owner, f.stamp, facts, false, false)
			f.record(t, owner, f.stamp, deliverydiagnostic.Facts{}, false, false)
			if tc.name != "direct owner" {
				f.find(t, stamp, false)
				f.record(t, owner, stamp, facts, false, false)
				return
			}
			current := f.find(t, stamp, true)
			f.record(t, current, stamp, facts, false, true)
			f.exec(t, `UPDATE operation SET state='succeeded',finished_at=now() WHERE id=?`, f.id)
			f.record(t, current, stamp, deliverydiagnostic.Facts{}, false, true)
			f.record(t, current, stamp, deliverydiagnostic.Facts{}, false, false)
		})
	}
}

func TestOperationDiagnosticProviderSettlementSurvivesRiverPrune(t *testing.T) {
	t.Parallel()
	f := newOperationDiagnosticFixture(t)
	ctx := t.Context()
	provider, source := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO provider(id,code) VALUES(?,'musicbrainz')`, provider)
	f.exec(t, `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES(?,?,'diagnostic-test','https://musicbrainz.example/ws/2','test')`, source, provider)
	f.exec(t, `UPDATE operation SET kind='provider_artist_release_browse',provider_source_id=?,
		provider_configuration_identity='test',provider_cache_key='artist-discography:test' WHERE id=?`, source, f.id)
	f.exec(t, `UPDATE river_job SET kind='musicbrainz_ttl_fetch_v1',args=args || '{"discography":true}' WHERE id=?`, f.stamp.JobID)
	f.find(t, f.stamp, false)
	f.exec(t, `UPDATE operation SET input_snapshot='{"ttl_refresh":true}' WHERE id=?`, f.id)
	owner := f.find(t, f.stamp, true)
	repo := NewSetupManagerRepository(f.db)
	elapsedMS := 1502
	if err := f.db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
		op, err := repo.GetOperationForUpdate(ctx, tx, f.id)
		if err != nil {
			return err
		}
		var jobID int64
		if err := tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND attempt=? AND attempted_at=? AND state='running' FOR UPDATE NOWAIT`,
			f.stamp.JobID, f.stamp.Attempt, f.stamp.AttemptedAt).Scan(ctx, &jobID); err != nil {
			return err
		}
		op.State, op.ProviderExecutionEpoch = "failed", 1
		if _, err := tx.ExecContext(ctx, `UPDATE operation SET state='failed',finished_at=now(),safe_error='failed',
			provider_execution_epoch=1 WHERE id=?`, f.id); err != nil {
			return err
		}
		return writeProviderOperationDiagnosticTx(ctx, tx, op, f.stamp, deliverydiagnostic.Outcome{
			Reason: "http_deadline", Stage: deliverydiagnostic.StageHTTPRequest,
			DurationMS: &elapsedMS, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
		})
	}); err != nil {
		t.Fatal(err)
	}
	f.record(t, owner, f.stamp, deliverydiagnostic.Facts{Reason: "reason_unknown"}, true, false)
	f.record(t, owner, f.stamp, deliverydiagnostic.Facts{}, false, false)
	f.exec(t, `UPDATE river_job SET attempt=attempt+1,attempted_at=? WHERE id=?`,
		f.stamp.AttemptedAt.Add(time.Second), f.stamp.JobID)
	detail := DeliveryDiagnostic{
		Reference: f.stamp.Reference(), Stage: deliverydiagnostic.StageHTTPRequest,
		DurationMS: &elapsedMS, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
	}
	f.assertCurrent(t, "failed", "http_deadline", 0, time.Time{}, detail)
	f.exec(t, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, f.stamp.JobID)
	f.assertCurrent(t, "failed", "http_deadline", 0, time.Time{}, detail)
	f.exec(t, `DELETE FROM river_job WHERE id=?`, f.stamp.JobID)
	f.record(t, owner, f.stamp, deliverydiagnostic.Facts{Reason: "network_error"}, true, false)
	f.assertCurrent(t, "failed", "http_deadline", 0, time.Time{}, detail)
	f.exec(t, `UPDATE operation SET provider_execution_epoch=2 WHERE id=?`, f.id)
	f.assertCurrent(t, "failed", "", 0, time.Time{})
}

func TestOperationDiagnosticPrunedRetryIsNotTerminalFailureEvidence(t *testing.T) {
	t.Parallel()
	f := newOperationDiagnosticFixture(t)
	owner := f.find(t, f.stamp, true)
	f.record(t, owner, f.stamp, deliverydiagnostic.Facts{Reason: "network_error"}, false, true)

	// A later real execution can reuse the same counter after a snooze. If it
	// did not save facts, neither failure of the operation nor pruning River
	// may promote the old retry observation to a terminal diagnosis.
	f.exec(t, `UPDATE river_job SET attempted_at=? WHERE id=?`, f.stamp.AttemptedAt.Add(time.Minute), f.stamp.JobID)
	f.exec(t, `UPDATE operation SET state='failed',finished_at=now(),safe_error='failed' WHERE id=?`, f.id)
	f.exec(t, `DELETE FROM river_job WHERE id=?`, f.stamp.JobID)
	f.assertCurrent(t, "failed", "", 0, time.Time{})
}

func TestOperationDiagnosticConcurrentExecutionStampChange(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	for _, action := range []string{"save", "clear", "rebind-save", "rebind-clear"} {
		for _, commit := range []bool{true, false} {
			name := "rollback"
			if commit {
				name = "commit"
			}
			t.Run(action+"/"+name, func(t *testing.T) {
				f := seedOperationDiagnostic(t, db)
				owner := f.find(t, f.stamp, true)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				clearSlot := strings.HasSuffix(action, "clear")
				incoming := deliverydiagnostic.Facts{Reason: "network_error"}
				f.exec(t, `UPDATE river_job SET metadata='{"output":{"fixture":true}}' WHERE id=?`, f.stamp.JobID)
				if clearSlot {
					f.record(t, owner, f.stamp, incoming, false, true)
					f.record(t, owner, f.stamp, incoming, false, false)
					f.exec(t, `UPDATE operation SET state='succeeded',finished_at=now() WHERE id=?`, f.id)
					incoming = deliverydiagnostic.Facts{}
				}

				// Change the execution after FindOwner; let Record reach its
				// River write before deciding the outcome of that change.
				blocker, err := f.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = blocker.Rollback() }()
				var blockerPID int
				if err := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(action, "rebind") {
					_, err = blocker.ExecContext(ctx, `UPDATE operation SET river_job_id=? WHERE id=?`,
						f.insertJob(t, f.id, "genre_catalog_refresh_v1", MusicBrainzFetchQueue), f.id)
				} else {
					_, err = blocker.ExecContext(ctx, `UPDATE river_job SET attempted_at=? WHERE id=?`,
						f.stamp.AttemptedAt.Add(time.Minute), f.stamp.JobID)
				}
				if err != nil {
					t.Fatal(err)
				}
				type result struct {
					changed bool
					err     error
				}
				done := make(chan result, 1)
				go func() {
					changed, err := f.store.Record(ctx, owner, f.stamp, incoming, false)
					done <- result{changed, err}
				}()
				for {
					var waiting bool
					err := f.db.QueryRowContext(ctx, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid))
				)`, blockerPID).Scan(&waiting)
					if err != nil {
						t.Fatal(err)
					}
					if waiting {
						break
					}
					select {
					case got := <-done:
						t.Fatalf("Record returned before synchronization: %+v", got)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(10 * time.Millisecond):
					}
				}
				if commit {
					err = blocker.Commit()
				} else {
					err = blocker.Rollback()
				}
				if err != nil {
					t.Fatal(err)
				}
				got := <-done
				if got.err != nil || got.changed != !commit {
					t.Fatalf("Record: changed=%v err=%v; want changed=%v", got.changed, got.err, !commit)
				}
				var count int
				if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`, f.id).Scan(&count); err != nil {
					t.Fatal(err)
				}
				wantRevision := 0
				if clearSlot {
					wantRevision++
				}
				if !commit {
					wantRevision++
				}
				var exact bool
				if err := f.db.NewRaw(`SELECT delivery_diagnostic_revision=?
				AND COALESCE((metadata->>'melotrove_diagnostic_revision')::bigint,0)=?
				AND metadata->'output'='{"fixture":true}'::jsonb
				FROM operation op CROSS JOIN river_job j WHERE op.id=? AND j.id=?`,
					wantRevision, wantRevision, f.id, f.stamp.JobID).Scan(ctx, &exact); err != nil || !exact {
					t.Fatalf("expected paired revision %d with unchanged output: exact=%t err=%v", wantRevision, exact, err)
				}
				if clearSlot {
					if (commit && count != 1) || (!commit && count != 0) {
						t.Fatalf("clear after concurrent commit=%t left %d slots", commit, count)
					}
					return
				}
				if commit {
					if count != 0 {
						t.Fatalf("stale execution left %d diagnostics", count)
					}
					return
				}
				if count != 1 {
					t.Fatalf("rollback left %d diagnostics, want 1", count)
				}
				var jobID int64
				var attempt int
				var attemptedAt time.Time
				var facts string
				if err := f.db.QueryRowContext(ctx, `SELECT river_job_id, river_attempt, river_attempted_at, facts::text
				FROM operation_delivery_diagnostic WHERE operation_id=?`, f.id).Scan(&jobID, &attempt, &attemptedAt, &facts); err != nil {
					t.Fatal(err)
				}
				var parsed deliverydiagnostic.Facts
				if err := json.Unmarshal([]byte(facts), &parsed); err != nil {
					t.Fatal(err)
				}
				if jobID != f.stamp.JobID || attempt != f.stamp.Attempt || !attemptedAt.Equal(f.stamp.AttemptedAt) ||
					parsed.Reason != "network_error" {
					t.Fatalf("unexpected diagnostic: job=%d attempt=%d attempted_at=%v facts=%s", jobID, attempt, attemptedAt, facts)
				}
				f.record(t, owner, f.stamp, deliverydiagnostic.Facts{}, false, false) // no-work preserves the slot
				if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`, f.id).Scan(&count); err != nil || count != 1 {
					t.Fatalf("no-work acknowledgement: count=%d err=%v", count, err)
				}
			})
		}
	}
}
