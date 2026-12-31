//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCurrentMatchingRouteLocksRunBeforeRevisionPostgreSQL(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transition bool
		displace   bool
		routeBumps int64
	}{
		{name: "claim commits", routeBumps: 2},
		{name: "claim loses cursor", displace: true},
		{name: "transition commits", transition: true, routeBumps: 3},
		{name: "transition loses cursor", transition: true, displace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedFallbackSQLRun(t, true)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			// The fallback fixture supplies an ordinary provider dependency
			// and exercises the shared route. Give it the revision row that
			// normally exists on mandatory artist-search runs.
			exec(`INSERT INTO artist_search_revision(run_id) VALUES (?)`, f.runID)
			exec(`INSERT INTO app_setting(setting_name,setting_value)
				VALUES ('musicbrainz_mode','self_hosted'),('musicbrainz_base_url','https://musicbrainz.example')
				ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
			jobID := currentFallbackRunningJob(t, f)
			client := openScanEnqueueRiver(t, f.db)
			var route func() (bool, error)
			if tc.transition {
				handled, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, jobID, 1)
				if err != nil || !handled || claim == nil {
					t.Fatalf("seed transition claim: handled=%v claim=%+v err=%v", handled, claim, err)
				}
				start, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
				var missing persistence.CurrentFallbackInputMissing
				if !errors.As(err, &missing) || !missing.Search {
					t.Fatalf("seed pending search: %v", err)
				}
				route = func() (bool, error) {
					return f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, start, missing, nil)
				}
			} else {
				route = func() (bool, error) {
					_, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, jobID, 1)
					return claim != nil, err
				}
			}
			child, err := f.repository.GetOperation(ctx, f.requestID)
			if err != nil || child == nil || child.RiverJobID == nil {
				t.Fatalf("read provider delivery: %+v, %v", child, err)
			}
			epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, child.ID, child.Attempt, *child.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim provider delivery: %v, %v", claimed, err)
			}
			listener, err := pgx.Connect(ctx, testpostgres.URL(t, f.db))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close(t.Context()) }()
			if _, err := listener.Exec(ctx, "LISTEN "+persistence.OperationChangeChannel); err != nil {
				t.Fatal(err)
			}
			snapshot := func() (string, int64, int64) {
				t.Helper()
				var state string
				var revision, wake int64
				if err := f.db.NewRaw(`SELECT jsonb_build_array(to_jsonb(o),to_jsonb(r)-'provider_wake_generation',
					to_jsonb(d),j.metadata)::text, v.revision,r.provider_wake_generation
					FROM matching_run r JOIN operation o ON o.id=r.id JOIN artist_search_revision v ON v.run_id=r.id
					JOIN matching_delivery d ON d.run_id=r.id AND d.river_job_id=?
					JOIN river_job j ON j.id=d.river_job_id WHERE r.id=?`, jobID, f.runID).Scan(ctx, &state, &revision, &wake); err != nil {
					t.Fatal(err)
				}
				return state, revision, wake
			}
			before, revision, wake := snapshot()
			barrier, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = barrier.Rollback() }()
			var barrierPID int
			if err := barrier.NewRaw(`SELECT pg_backend_pid() FROM artist_search_revision WHERE run_id=? FOR UPDATE`, f.runID).
				Scan(ctx, &barrierPID); err != nil {
				t.Fatal(err)
			}
			type outcome struct {
				changed bool
				err     error
			}
			start := func(run func() (bool, error)) <-chan outcome {
				done := make(chan outcome, 1)
				go func() {
					defer close(done)
					changed, err := run()
					done <- outcome{changed, err}
				}()
				t.Cleanup(func() {
					cancel()
					// Drain only on early failure, before the fixture closes its DB.
					for range done {
					}
				})
				return done
			}
			providerDone := start(func() (bool, error) {
				return f.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
					ctx, child.ID, child.Attempt, *child.RiverJobID, epoch, client, func(op *persistence.Operation) error {
						now := time.Now().UTC()
						op.State, op.Stage, op.FinishedAt = "succeeded", "provider_response_saved", &now
						return nil
					})
			})
			providerPID := waitForCurrentMatchingRevisionWaiter(t, ctx, f.db, barrierPID, "UPDATE matching_run SET provider_wake_generation=")

			// Provider holds the run and waits for revision. A route must
			// finish its River and operation CASes and wait on the provider's
			// run lock, not on the barrier's revision lock.
			routeDone := start(route)
			waitForCurrentMatchingRevisionWaiter(t, ctx, f.db, providerPID, "UPDATE matching_run SET state=")
			if tc.displace {
				// Invalidate the observed cursor while the route waits. The
				// later registration CAS must roll back even the run bump.
				if _, err := barrier.ExecContext(ctx, `WITH advanced AS (
					UPDATE matching_acquisition SET revision=revision+1 WHERE run_id=? RETURNING run_id,revision
				)
				INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
				SELECT a.run_id,a.revision,p.phase,p.input,p.output,p.response_provenance
				FROM advanced a JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision-1`, f.runID); err != nil {
					t.Fatal(err)
				}
			}
			if err := barrier.Commit(); err != nil {
				t.Fatal(err)
			}
			if got := <-providerDone; got.err != nil || !got.changed {
				t.Fatalf("provider settlement: %+v", got)
			}
			if got := <-routeDone; got.err != nil || got.changed == tc.displace {
				t.Fatalf("route outcome: %+v, displaced=%v", got, tc.displace)
			}
			after, newRevision, newWake := snapshot()
			// Provider bumps once each for generation, dependency and
			// expedited registration. A losing route leaves no trace.
			if newWake != wake+1 || newRevision != revision+3+tc.routeBumps || (after == before) != tc.displace {
				t.Fatalf("wake=%d→%d revision=%d→%d route changed=%v", wake, newWake, revision, newRevision, after != before)
			}
			const marker = "route-revision-barrier"
			exec(`SELECT pg_notify(?, ?)`, persistence.OperationChangeChannel, marker)
			wakes := map[string]int{}
			for {
				n, err := listener.WaitForNotification(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if n.Payload == marker {
					break
				}
				wakes[n.Payload]++
			}
			routeWakes := 0
			if !tc.displace {
				routeWakes = 1
			}
			if wakes[child.ID.String()] != 1 || wakes[f.runID.String()] != routeWakes || len(wakes) != 1+routeWakes {
				t.Fatalf("unexpected operation wakes: %v", wakes)
			}
		})
	}
}

func waitForCurrentMatchingRevisionWaiter(t *testing.T, ctx context.Context, db *bun.DB, blocker int, statement string) int {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	// Activity text and live lock state can straddle a statement boundary.
	// Confirm the entire observation in a fresh statement before judging it.
	type sample struct {
		pid      int
		query    string
		blockers string
		expected bool
	}
	var previous sample
	for {
		var current sample
		err := db.NewRaw(`WITH waiting AS MATERIALIZED (
			SELECT pid, query, pg_blocking_pids(pid) AS blockers FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>? AND wait_event_type='Lock'
		)
		SELECT pid, query, blockers::text, blockers=ARRAY[?]::int[] FROM waiting
		WHERE cardinality(blockers)>0 ORDER BY pid LIMIT 1`, blocker, blocker).
			Scan(ctx, &current.pid, &current.query, &current.blockers, &current.expected)
		if err == nil && current == previous {
			if !current.expected || !strings.Contains(current.query, statement) {
				t.Fatalf("pid %d blocked by %s on %q, want blocker %d on %q", current.pid, current.blockers, current.query, blocker, statement)
			}
			return current.pid
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		previous = current
		select {
		case <-ctx.Done():
			t.Fatalf("wait for current matching writer blocked by %d: %v", blocker, ctx.Err())
		case <-ticker.C:
		}
	}
}
