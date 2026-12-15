//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

// Release from another connection immediately before the operation UPDATE,
// after the cache marker has been written in the transaction.
type failureOptimisticHook struct {
	db       *bun.DB
	fence    persistence.ProviderDeliveryFence
	release  bool
	updates  int
	locking  []string
	released bool
	err      error
}

func (h *failureOptimisticHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	q := strings.ToUpper(strings.Join(strings.Fields(event.Query), " "))
	if isLockingOperationSelect(q) {
		h.locking = append(h.locking, event.Query)
	}
	if h.release && h.updates == 0 && strings.Contains(q, "UPDATE OPERATION SET PROVIDER_RESULT_REVISION=") {
		h.updates++
		writer, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		h.released, h.err = persistence.NewProviderCacheRepository(h.db).ReleaseMusicBrainzLookupDeliveryForRetry(writer, h.fence)
	}
	return ctx
}

func (*failureOptimisticHook) AfterQuery(context.Context, *bun.QueryEvent) {}

// Include nested observations and revision reads inside operation writes.
// query is upper-case SQL with whitespace collapsed.
func isLockingOperationSelect(query string) bool {
	selectsOperation := strings.Contains(query, " FROM OPERATION ") || strings.Contains(query, ` FROM "OPERATION" `) ||
		strings.Contains(query, " JOIN OPERATION ") || strings.Contains(query, ` JOIN "OPERATION" `)
	locksRows := strings.Contains(query, " FOR UPDATE") || strings.Contains(query, " FOR SHARE") ||
		strings.Contains(query, " FOR NO KEY UPDATE") || strings.Contains(query, " FOR KEY SHARE")
	return locksRows && (selectsOperation || strings.Contains(query, "UPDATE OPERATION ") ||
		strings.Contains(query, `UPDATE "OPERATION" `))
}

func TestLockingOperationSelect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{"raw locking read", `SELECT OPERATION.* FROM OPERATION WHERE ID=1 FOR NO KEY UPDATE`, true},
		{"quoted locking read", `SELECT "OPERATION"."ID" FROM "OPERATION" WHERE ID=1 FOR KEY SHARE`, true},
		{"unlocked observation", `SELECT OPERATION.* FROM OPERATION WHERE ID=1`, false},
		{"different relation", `SELECT * FROM OPERATION_TOOL_READ_HOLD WHERE OPERATION_ID=1 FOR UPDATE`, false},
		{"locking revision inside write", `WITH OPERATION_WRITE AS (UPDATE OPERATION SET STAGE='FAILED' RETURNING ID), ` +
			`REVISION_BUMP AS (UPDATE ARTIST_SEARCH_REVISION SET REVISION=REVISION+1 ` +
			`WHERE RUN_ID IN (SELECT RUN_ID FROM ARTIST_SEARCH_REVISION FOR UPDATE)) ` +
			`SELECT PG_NOTIFY('OPERATION_CHANGED', ID::TEXT) FROM OPERATION_WRITE`, true},
		{"write with wake", `WITH OPERATION_WRITE AS (UPDATE OPERATION SET STAGE='FAILED' RETURNING ID) ` +
			`SELECT PG_NOTIFY('OPERATION_CHANGED', ID::TEXT) FROM OPERATION_WRITE`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLockingOperationSelect(tc.query); got != tc.want {
				t.Fatalf("isLockingOperationSelect(%q) = %t, want %t", tc.query, got, tc.want)
			}
		})
	}
}

func failureDeliveryFixture(t *testing.T) (m014Fixture, persistence.ProviderRefreshTicket, persistence.ProviderDeliveryFence) {
	t.Helper()
	f := newM014Fixture(t)
	ticket := f.reserve(t)
	source, identity, key := f.source.ID, ticket.ConfigurationIdentity, ticket.CacheKey
	jobID := int64(918)
	op := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
		InputSnapshot:    json.RawMessage(`{"schema_version":1,"mbid":"10000000-0000-4000-8000-000000000001"}`),
		ProviderSourceID: &source, ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key, RiverJobID: &jobID,
	}
	repo := persistence.NewSetupManagerRepository(f.db)
	if err := repo.CreateOperation(t.Context(), op); err != nil {
		t.Fatal(err)
	}
	epoch, claimed, err := repo.ClaimProviderOperationDelivery(t.Context(), op.ID, 1, jobID)
	if err != nil || !claimed {
		t.Fatalf("claim: epoch=%d claimed=%t err=%v", epoch, claimed, err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE operation SET state='running' WHERE id=?`, op.ID); err != nil {
		t.Fatal(err)
	}
	return f, ticket, persistence.ProviderDeliveryFence{OperationID: op.ID, Attempt: 1, RiverJobID: jobID, ExecutionEpoch: epoch}
}

func assertFailureIssueState(t *testing.T, f m014Fixture, ticket persistence.ProviderRefreshTicket, present bool) {
	t.Helper()
	var issueCount int
	var marked bool
	if err := f.db.NewRaw(`SELECT count(*) FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?`,
		f.source.ID, m014Release).Scan(t.Context(), &issueCount); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT COALESCE(lookup_issue_generation=generation AND lookup_issue_status='not_found',false)
		FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, f.source.ID, ticket.CacheKey).
		Scan(t.Context(), &marked); err != nil {
		t.Fatal(err)
	}
	if (issueCount == 1) != present || marked != present {
		t.Fatalf("issue count=%d marker=%t, want present=%t", issueCount, marked, present)
	}
}

func TestProviderFailureOptimisticConcurrentRelease(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		name := "failure"
		if standalone {
			name = "standalone"
		}
		t.Run(name, func(t *testing.T) {
			f, ticket, fence := failureDeliveryFixture(t)
			hook := &failureOptimisticHook{db: f.db, fence: fence, release: true}
			db := f.db.WithQueryHook(hook)
			issue := persistence.MusicBrainzLookupIssue{Status: persistence.MusicBrainzLookupNotFound, ObservedAt: time.Now().UTC()}
			var err error
			var changed bool
			if standalone {
				err = persistence.NewProviderCacheRepository(db).RecordMusicBrainzLookupIssue(t.Context(), ticket, &fence, issue)
			} else {
				changed, err = persistence.NewSetupManagerRepository(db).FailProviderOperationWithMusicBrainzLookupIssue(
					t.Context(), fence, nil, ticket, issue, deliverydiagnostic.Outcome{}, func(op *persistence.Operation) error {
						message, now := "lookup failed", time.Now().UTC()
						op.State, op.SafeError, op.FinishedAt = "failed", &message, &now
						return nil
					})
			}
			if len(hook.locking) != 0 {
				t.Errorf("locking operation reads: %v", hook.locking)
			}
			if hook.updates != 1 || hook.err != nil || !hook.released {
				t.Errorf("independent release before update: updates=%d released=%t err=%v", hook.updates, hook.released, hook.err)
			}
			if err == nil && (standalone || changed) {
				t.Errorf("stale writer succeeded: changed=%t err=%v", changed, err)
			}
			assertFailureIssueState(t, f, ticket, false)
			var state string
			var epoch int64
			if err := f.db.NewRaw(`SELECT state, provider_execution_epoch FROM operation WHERE id=?`, fence.OperationID).Scan(t.Context(), &state, &epoch); err != nil {
				t.Fatal(err)
			}
			if state != "running" || (hook.released && epoch != fence.ExecutionEpoch+1) {
				t.Errorf("operation after release: state=%s epoch=%d", state, epoch)
			}
		})
	}
}

func TestProviderFailureOptimisticAtomicOutcome(t *testing.T) {
	for _, valid := range []bool{true, false} {
		name := "failure"
		if !valid {
			name = "invalid transition"
		}
		t.Run(name, func(t *testing.T) {
			f, ticket, fence := failureDeliveryFixture(t)
			hook := &failureOptimisticHook{}
			issue := persistence.MusicBrainzLookupIssue{Status: persistence.MusicBrainzLookupNotFound, ObservedAt: time.Now().UTC()}
			changed, err := persistence.NewSetupManagerRepository(f.db.WithQueryHook(hook)).FailProviderOperationWithMusicBrainzLookupIssue(
				t.Context(), fence, nil, ticket, issue, deliverydiagnostic.Outcome{}, func(op *persistence.Operation) error {
					if valid {
						message, now := "lookup failed", time.Now().UTC()
						op.State, op.SafeError, op.FinishedAt = "failed", &message, &now
					}
					return nil
				})
			if len(hook.locking) != 0 {
				t.Errorf("locking operation reads: %v", hook.locking)
			}
			if valid && (err != nil || !changed) {
				t.Errorf("failure: changed=%t err=%v", changed, err)
			}
			if !valid && (err == nil || changed) {
				t.Errorf("invalid transition: changed=%t err=%v", changed, err)
			}
			assertFailureIssueState(t, f, ticket, valid)
			var state string
			if err := f.db.NewRaw(`SELECT state FROM operation WHERE id=?`, fence.OperationID).Scan(t.Context(), &state); err != nil {
				t.Fatal(err)
			}
			want := "running"
			if valid {
				want = "failed"
			}
			if state != want {
				t.Errorf("state=%s want=%s", state, want)
			}
		})
	}
}

func TestProviderFailureSettlesPriorObservation(t *testing.T) {
	t.Parallel()
	f, ticket, fence := failureDeliveryFixture(t)
	ctx := t.Context()
	issue := persistence.MusicBrainzLookupIssue{Status: persistence.MusicBrainzLookupNotFound, ObservedAt: time.Now().UTC()}
	if err := persistence.NewProviderCacheRepository(f.db).RecordMusicBrainzLookupIssue(ctx, ticket, &fence, issue); err != nil {
		t.Fatal(err)
	}
	issue.ObservedAt = issue.ObservedAt.Add(time.Minute)
	changed, err := persistence.NewSetupManagerRepository(f.db).FailProviderOperationWithMusicBrainzLookupIssue(
		ctx, fence, nil, ticket, issue, deliverydiagnostic.Outcome{}, func(op *persistence.Operation) error {
			message, now := "lookup failed", time.Now().UTC()
			op.State, op.SafeError, op.FinishedAt = "failed", &message, &now
			return nil
		})
	if err != nil || !changed {
		t.Fatalf("settle prior observation: changed=%t err=%v", changed, err)
	}
	assertFailureIssueState(t, f, ticket, true)
	var matches bool
	if err := f.db.NewRaw(`SELECT state='failed' AND provider_result_kind='issue'
		AND provider_result_revision=1 AND provider_result_epoch=? AND provider_result_order=?
		FROM operation WHERE id=?`, fence.ExecutionEpoch, ticket.FetchOrder, fence.OperationID).Scan(ctx, &matches); err != nil || !matches {
		t.Fatalf("prior observation retained=%t err=%v", matches, err)
	}
}

func TestProviderFailureRetriesWakeDeadlockPostgreSQL(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withIssue    bool
		wantRevision int
	}{
		{name: "failure"},
		{name: "failure with lookup issue", withIssue: true, wantRevision: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, ticket, fence := failureDeliveryFixture(t)
			ctx := t.Context()
			parent := transitionDependencyFixture(t, f, ticket, fence)
			client := c07RiverClient(t, ctx, f.db)
			injectProviderWakeRollback(t, f.db)
			repo := persistence.NewSetupManagerRepository(f.db)
			now := time.Now().UTC()
			transition := func(op *persistence.Operation) error {
				message := "lookup failed"
				op.State, op.SafeError, op.FinishedAt = "failed", &message, &now
				return nil
			}
			var changed bool
			var err error
			if tc.withIssue {
				issue := persistence.MusicBrainzLookupIssue{Status: persistence.MusicBrainzLookupNotFound, ObservedAt: now}
				changed, err = repo.FailProviderOperationWithMusicBrainzLookupIssue(
					ctx, fence, client, ticket, issue, deliverydiagnostic.Outcome{}, transition)
			} else {
				changed, err = repo.FailProviderOperationForDelivery(ctx, fence, client, deliverydiagnostic.Outcome{}, transition)
			}
			if err != nil || !changed {
				t.Fatalf("settle failure after rollback: changed=%t err=%v", changed, err)
			}
			assertFailureIssueState(t, f, ticket, tc.withIssue)
			var settled bool
			err = f.db.NewRaw(`SELECT o.state='failed' AND o.provider_execution_epoch=? AND o.provider_result_revision=?
				AND o.provider_delivery_claimed_at IS NOT NULL AND d.terminal_outcome='failed' AND d.settled_at IS NOT NULL
				AND r.provider_wake_generation=1 AND (SELECT last_value=2 FROM provider_wake_attempts)
				AND (SELECT count(*)=1 FROM matching_delivery WHERE run_id=r.id)
				FROM operation o JOIN matching_provider_dependency d ON d.request_id=o.id
				JOIN matching_run r ON r.id=d.parent_run_id WHERE o.id=? AND r.id=?`,
				fence.ExecutionEpoch, tc.wantRevision, fence.OperationID, parent).Scan(ctx, &settled)
			if err != nil || !settled {
				t.Fatalf("expected one failure and wake with unchanged execution fence: settled=%t err=%v", settled, err)
			}
		})
	}
}
