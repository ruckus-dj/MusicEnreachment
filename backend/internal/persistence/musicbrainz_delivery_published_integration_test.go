//go:build integration

package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

// The transport is entered only after ReserveAttempt commits. Move the
// schedule clock here, before returning either a 200 or a 404. No other
// page may protect this job from the real concurrent scheduler.
func expirePublishedOnWire(t *testing.T, ctx context.Context, db *bun.DB, args PublishedSearchArgs, endpoint string) {
	t.Helper()
	d, ok := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	if !ok {
		t.Fatal("wire without delivery")
	}
	source := AutomaticFallbackProviderSource{ID: args.SourceID, Endpoint: endpoint, ConfigurationIdentity: args.ConfigurationIdentity}
	var fingerprint string
	if err := db.NewRaw(`UPDATE catalog_search_schedule s SET retry_after=clock_timestamp()-interval '1 second'
		FROM river_job j, provider_musicbrainz_delivery page, provider_source src
		WHERE s.delivery_id=? AND j.id=? AND src.id=s.source_id AND s.mb_river_job_id=j.id
		AND page.state='reserved' AND page.attempts=1 AND page.job_id=j.id
		AND page.river_attempt=j.attempt AND page.attempted_at=j.attempted_at
		AND page.obligation=j.metadata->>'mb_scope'
		AND NOT EXISTS (SELECT FROM provider_musicbrainz_delivery p WHERE p.obligation=page.obligation AND p.state IN ('complete','failed'))
		RETURNING page.fingerprint,src.provider_id`, args.DeliveryID, d.job.ID).Scan(ctx, &fingerprint, &source.ProviderID); err != nil {
		t.Fatalf("no isolated in-flight request: %v", err)
	}
	// A mismatched claim cannot use the real reservation or change its lease.
	stale, job := *d, *d.job
	job.Attempt++
	stale.job = &job
	err := stale.Fail(ctx, musicbrainz.DeliveryRequest{Fingerprint: fingerprint},
		musicbrainz.DeliveryOutcome{Attempt: 1, Status: 401, Reason: "http_status"})
	if !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		t.Fatalf("foreign settlement: %v", err)
	}
	if err := NewProviderCacheRepository(db).SchedulePublishedSearch(ctx, d.client, "musicbrainz", &source, time.Now()); err != nil {
		t.Fatal(err)
	}
	var kept bool
	if err := db.NewRaw(`SELECT retry_after<=clock_timestamp() AND last_success_at IS NULL
		FROM catalog_search_schedule WHERE delivery_id=? AND mb_river_job_id=?`,
		args.DeliveryID, d.job.ID).Scan(ctx, &kept); err != nil || !kept {
		t.Fatalf("scheduler replaced or renewed a live request: %v", err)
	}
}

// Exercise the real schedule reservation, successor transaction and late ACK.
// The surrounding CURRENT fixture otherwise uses a fixed business clock.
func checkPublishedDelivery(t *testing.T, db *bun.DB, client *river.Client[*sql.Tx], args PublishedSearchArgs, album PublishedAlbum, now time.Time, endpoint string) {
	t.Helper()
	ctx := t.Context()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	var firstSeen time.Time
	var first int64
	if err := db.NewRaw(`SELECT s.first_seen_at,j.id FROM catalog_search_schedule s JOIN river_job j
		ON j.args->>'delivery_id'=s.delivery_id::text WHERE s.delivery_id=? AND j.kind=? AND j.queue=?
		AND j.id=s.mb_river_job_id AND j.priority=4 AND j.state='available' AND s.last_success_at IS NULL`,
		args.DeliveryID, args.Kind(), MusicBrainzFetchQueue).Scan(ctx, &firstSeen, &first); err != nil {
		t.Fatal(err)
	}
	claim := func(id int64) *rivertype.JobRow {
		t.Helper()
		return claimPublishedJob(t, db, client, id)
	}
	bind := func(row *rivertype.JobRow, input PublishedAlbum) context.Context {
		t.Helper()
		delivery, err := WithPublishedSearchInputs(MusicBrainzDeliveryContext(ctx, db, client, row, &args), input)
		if err != nil {
			t.Fatal(err)
		}
		return delivery
	}
	missing := uuid.NewString()
	const page = `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Artist"}]}`
	calls, lookups, pages := 0, 0, 0
	transport := lyricsTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/ws/2/artist/" && req.URL.Query().Get("query") == "prefix" {
			pages++
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(page)), Request: req}, nil
		}
		if req.URL.Path == "/ws/2/release/"+missing {
			lookups++
			expirePublishedOnWire(t, req.Context(), db, args, endpoint)
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
		}
		calls++
		if req.URL.Path != "/ws/2/artist/" || req.URL.Query().Get("query") != "fixture" {
			t.Fatal("wrong published search request")
		}
		if calls == 1 {
			exec(`UPDATE catalog_search_schedule SET retry_after=clock_timestamp()-interval '1 second' WHERE delivery_id=?`, args.DeliveryID)
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader("private")), Request: req}, nil
	})
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: "https://fixture.invalid",
		ConfigurationIdentity: args.ConfigurationIdentity, HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	search := func(delivery context.Context) error {
		_, err := provider.SearchArtists(delivery, "fixture", 0, 1)
		return err
	}
	root := claim(first)
	cache := NewProviderCacheRepository(db)
	// Use the stored instant for equality. The host clock can still lag
	// PostgreSQL when the next statement starts, especially on Windows.
	var expiredAt time.Time
	var noJournal bool
	if err := db.NewRaw(`UPDATE catalog_search_schedule SET first_seen_at=clock_timestamp()-interval '10 years',
		retry_after=clock_timestamp() WHERE delivery_id=?
		RETURNING retry_after, NOT EXISTS (SELECT FROM provider_musicbrainz_delivery WHERE job_id=?)`,
		args.DeliveryID, first).Scan(ctx, &expiredAt, &noJournal); err != nil || !noJournal {
		t.Fatalf("expected initial owner without a journal: %v", err)
	}
	initial, stopInitial := context.WithTimeout(bind(root, album), 15*time.Minute)
	defer stopInitial()
	if _, err := cache.ReadPublishedSearch(initial, args, expiredAt); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("expired initial owner without a journal: %v", err)
	}
	if err := search(initial); !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
		t.Fatalf("expired reservation: %v calls=%d", err, calls)
	}
	exec(`UPDATE catalog_search_schedule SET retry_after=clock_timestamp()+interval '1 minute',mb_river_job_id=NULL WHERE delivery_id=?`, args.DeliveryID)
	if err := search(bind(root, album)); !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
		t.Fatalf("unowned reservation: %v calls=%d", err, calls)
	}
	exec(`UPDATE catalog_search_schedule SET mb_river_job_id=? WHERE delivery_id=?`, first, args.DeliveryID)
	var position, generation uuid.UUID
	for position, generation = range album.Generations {
		break
	}
	// Replay reads the reservation first. A blocked pre-wire guard must
	// preserve the original conflict without reserving or sending a request.
	for _, guard := range []struct{ target, query string }{
		{"local_release", `SELECT id FROM local_release WHERE id=? FOR UPDATE`},
		{"release_track", `SELECT id FROM release_track WHERE release_id=? FOR UPDATE`},
		{"provider_local_track", `SELECT provider_track_id FROM provider_local_track
			WHERE local_track_id IN (SELECT track_id FROM release_track WHERE release_id=?) FOR UPDATE`},
		{"variant", `SELECT source_sha256 FROM media_variant WHERE source_sha256 IN
			(SELECT p.source_sha256 FROM track_publication p JOIN release_track r ON r.id=p.position_id WHERE r.release_id=?) FOR UPDATE`},
	} {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, guard.query, args.ReleaseID); err != nil {
				return err
			}
			var logs bytes.Buffer
			probe := context.WithValue(bind(root, album), publishedLoggerKey{}, slog.New(slog.NewJSONHandler(&logs, nil)))
			var stamp deliverydiagnostic.ExecutionStamp
			if guard.target == "variant" {
				stamp = deliverydiagnostic.ExecutionStamp{JobID: root.ID, Attempt: root.Attempt, AttemptedAt: *root.AttemptedAt}
				probe = deliverydiagnostic.WithExecutionStamp(probe, stamp)
			}
			err := search(probe)
			assertTrackEditionSQLState(t, err, "55P03")
			if !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 || lookups != 0 {
				t.Fatal("provider admission changed the conflict or sent HTTP")
			}
			checkPublishedLog(t, &logs, stamp, map[string]any{"phase": "provider_admission", "lock_target": guard.target, "sqlstate": "55P03"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	mutated := false
	wire := musicbrainz.WithPreWireCheck(bind(root, album), func(context.Context) error {
		exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, uuid.New(), position)
		mutated = true
		return nil
	})
	if err := search(wire); !mutated || !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
		t.Fatalf("CURRENT changed while waiting: mutated=%v err=%v calls=%d", mutated, err, calls)
	}
	exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, generation, position)
	// Refuse the owner CAS after insertion. No successor, journal debit or
	// predecessor ACK may survive the rollback.
	exec(`CREATE FUNCTION refuse_search_transfer() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RETURN NULL; END $$`)
	exec(`CREATE TRIGGER refuse_search_transfer BEFORE UPDATE OF mb_river_job_id ON catalog_search_schedule
		FOR EACH ROW EXECUTE FUNCTION refuse_search_transfer()`)
	deferred := musicbrainz.WithRequestLimits(bind(root, album), 3, time.Time{}, time.Now().Add(time.Minute))
	if err := search(deferred); !errors.Is(err, ErrMusicBrainzDeliveryJournal) || calls != 0 {
		t.Fatalf("owner CAS failure: err=%v calls=%d", err, calls)
	}
	exec(`DROP TRIGGER refuse_search_transfer ON catalog_search_schedule`)
	var rollback bool
	if err := db.NewRaw(`SELECT j.state='running' AND NOT jsonb_exists(j.metadata,'mb_successor')
		AND NOT EXISTS (SELECT FROM provider_musicbrainz_delivery WHERE obligation=j.metadata->>'mb_scope')
		AND (SELECT count(*) FROM river_job WHERE args=j.args)=1
		FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id
		WHERE j.id=? AND s.delivery_id=?`, first, args.DeliveryID).Scan(ctx, &rollback); err != nil || !rollback {
		t.Fatalf("partial transfer: rollback=%v err=%v", rollback, err)
	}
	// Only consuming the release_id miss allows the next stage. Each new
	// execution must be able to do that from the journal without another GET.
	miss := func(delivery context.Context, handled bool) {
		t.Helper()
		lookup, accept := WithPublishedReleaseLookup(delivery)
		if _, err := provider.LookupRelease(lookup, missing); !errors.Is(err, musicbrainz.ErrEntityNotFound) || lookups != 1 {
			t.Fatalf("release miss: %v lookups=%d", err, lookups)
		}
		if handled {
			accept()
		}
	}
	// River records the claim before starting its worker timeout. Model
	// both boundaries crossing on the wire without a fifteen-minute sleep.
	ageClaim := func(row *rivertype.JobRow) {
		t.Helper()
		var started time.Time
		if err := db.NewRaw(`UPDATE river_job SET attempted_at=clock_timestamp()-interval '15 minutes 1 second'
			WHERE id=? AND state='running' AND attempt=? AND attempted_at=? RETURNING attempted_at`,
			row.ID, row.Attempt, row.AttemptedAt).Scan(ctx, &started); err != nil {
			t.Fatal(err)
		}
		row.AttemptedAt = &started
	}
	ageClaim(root)
	delivery := bind(root, album)
	miss(delivery, true)
	snapshot, err := cache.GetMusicBrainzMatchingSnapshot(ctx, endpoint, args.ConfigurationIdentity, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := MatchingLocalRecheckProviderRevision(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	empty := PublishedSearchResult{Evidence: []MatchingProviderLayoutEvidence{{
		SchemaVersion: MatchingProviderLayoutEvidenceVersion, ProviderID: snapshot.Source.ProviderID, ProviderSourceID: args.SourceID,
		Namespace: snapshot.Source.Namespace, ConfigurationIdentity: args.ConfigurationIdentity, Endpoint: endpoint,
		ReleaseLookupKey: "release-lookup:" + missing, AcceptedProjectionRevision: revision,
	}}}
	// A second connection cannot transfer the schedule or reclaim the River
	// row even at scorer entry, before AdmitEdition takes its own locks.
	stop := errors.New("rollback published owner probe")
	_, err = cache.ScorePublishedSearch(delivery, args, time.Now(), album, empty,
		func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error) {
			_, err := db.ExecContext(ctx, `SELECT 1 FROM catalog_search_schedule WHERE delivery_id=? FOR UPDATE NOWAIT`, args.DeliveryID)
			assertTrackEditionSQLState(t, err, "55P03")
			_, err = db.ExecContext(ctx, `SELECT 1 FROM river_job WHERE id=? FOR UPDATE NOWAIT`, first)
			assertTrackEditionSQLState(t, err, "55P03")
			return empty, stop
		})
	if !errors.Is(err, stop) {
		t.Fatalf("live published owner: %v", err)
	}
	// A valid empty result really can settle. Roll back the outer transaction
	// to keep the very same owner for the provider's actual handoff below.
	err = db.RunInTx(delivery, nil, func(ctx context.Context, tx bun.Tx) error {
		probe := ProviderCacheRepository{db: tx}
		if err := probe.CompletePublishedSearch(ctx, args, time.Now(), album, empty); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `SELECT 1 FROM river_job WHERE id=? FOR UPDATE NOWAIT`, first)
		assertTrackEditionSQLState(t, err, "55P03")
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("live empty completion: %v", err)
	}
	reject := func(old context.Context, busy bool) {
		t.Helper()
		_, scoreErr := cache.ScorePublishedSearch(old, args, time.Now(), album, empty,
			func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error) {
				t.Fatal("unowned execution entered scorer")
				return empty, nil
			})
		completeErr := cache.CompletePublishedSearch(old, args, time.Now(), album, empty)
		for _, err := range []error{scoreErr, completeErr} {
			if busy {
				assertTrackEditionSQLState(t, err, "55P03")
			}
			stale := errors.Is(err, ErrIncomingMatchConflict)
			if busy == stale || errors.Is(err, ErrEditionScoreBlocked) {
				t.Fatalf("published owner busy=%v: score=%v completion=%v", busy, scoreErr, completeErr)
			}
		}
	}
	// The schedule is checked before River. Even without an execution
	// stamp the failed NOWAIT must remain attributable to that guard.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM catalog_search_schedule WHERE delivery_id=? FOR UPDATE`, args.DeliveryID); err != nil {
			return err
		}
		var logs bytes.Buffer
		probe := context.WithValue(delivery, publishedLoggerKey{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		_, err := cache.ScorePublishedSearch(probe, args, time.Now(), album, empty,
			func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error) {
				t.Fatal("busy schedule entered scorer")
				return empty, nil
			})
		assertTrackEditionSQLState(t, err, "55P03")
		var event map[string]any
		if json.Unmarshal(logs.Bytes(), &event) != nil || event["level"] != "INFO" || event["diagnostic_ref"] != nil ||
			event["lock_target"] != "schedule_nowait" || event["phase"] != "score" || event["sqlstate"] != "55P03" ||
			event["owner_verified"] != false || event["admitted"] != false || event["replayed"] != false || event["score_outcome"] != "unknown" {
			t.Fatal("missing pre-score schedule conflict")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A concurrent claim has not committed. Keep the lock conflict distinct
	// from a stale owner and leave the journal available for replay.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM river_job WHERE id=? FOR UPDATE`, first); err != nil {
			return err
		}
		reject(delivery, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A real sweep must leave the accepted prefix intact both before the
	// first claim of a successor and between attempts of the same job.
	lateClaim := func(id int64, attempt int) *rivertype.JobRow {
		t.Helper()
		exec(`UPDATE river_job SET scheduled_at=clock_timestamp()-interval '16 minutes',
			state=CASE WHEN attempt=0 THEN state ELSE 'retryable' END WHERE id=?`, id)
		exec(`UPDATE catalog_search_schedule SET retry_after=clock_timestamp()-interval '1 minute'
			WHERE delivery_id=?`, args.DeliveryID)
		source := AutomaticFallbackProviderSource{ID: args.SourceID, ProviderID: snapshot.Source.ProviderID,
			Endpoint: endpoint, ConfigurationIdentity: args.ConfigurationIdentity}
		if calls == 1 {
			// Isolate the actual transport debit from the settled prefix.
			// Roll back the simulated claim before delivering the real retry.
			for _, terminal := range []bool{true, false} {
				err := db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `DELETE FROM provider_musicbrainz_delivery
						WHERE obligation=(SELECT metadata->>'mb_scope' FROM river_job WHERE id=?) AND state<>'pending'`, id); err != nil {
						return err
					}
					if terminal {
						if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=clock_timestamp() WHERE id=?`, id); err != nil {
							return err
						}
					}
					probe := ProviderCacheRepository{db: tx}
					if err := probe.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, time.Now()); err != nil {
						return err
					}
					var kept bool
					if err := tx.NewRaw(`SELECT delivery_id=? AND mb_river_job_id=? AND retry_after<=clock_timestamp()
						FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'`,
						args.DeliveryID, id, args.ReleaseID).Scan(ctx, &kept); err != nil || kept == terminal {
						t.Fatalf("pending debit terminal=%t kept=%t: %v", terminal, kept, err)
					}
					if terminal {
						return stop
					}
					if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp() WHERE id=?`, id); err != nil {
						return err
					}
					row, err := client.JobGetTx(ctx, tx.Tx, id)
					if err != nil {
						return err
					}
					// Bun passes the parent transaction's context to nested callbacks.
					// Give both read phases a parent bound to the simulated claim.
					bound := bind(row, album)
					if err := tx.RunInTx(bound, nil, func(_ context.Context, claimed bun.Tx) error {
						reader := ProviderCacheRepository{db: claimed}
						_, err := reader.ReadPublishedSearch(bound, args, time.Now())
						return err
					}); err != nil {
						t.Fatalf("recover pending debit: %v", err)
					}
					if err := tx.NewRaw(`SELECT s.retry_after=j.attempted_at+interval '15 minutes'
						AND d.attempts=1 AND d.state='pending' AND d.scheduled_at<=clock_timestamp()
						FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id
						JOIN provider_musicbrainz_delivery d ON d.obligation=j.metadata->>'mb_scope' AND d.job_id=j.id
						WHERE s.delivery_id=? AND j.id=?`, args.DeliveryID, id).Scan(ctx, &kept); err != nil || !kept {
						t.Fatalf("pending debit lost during recovery: %v", err)
					}
					return stop
				})
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
			}
		}
		if attempt == 0 && pages == 0 || calls == 2 {
			// Exercise the actual scheduler on both sides of the fence. Roll
			// back each replacement so the real successor can still run.
			changes := []string{
				`UPDATE river_job SET metadata=metadata || '{"cancel_attempted_at":"2020-01-01T00:00:00Z"}'::jsonb WHERE id=?`,
				`DELETE FROM provider_musicbrainz_delivery WHERE obligation=(SELECT metadata->>'mb_scope' FROM river_job WHERE id=?) AND state='failed'`,
			}
			if calls == 2 {
				// The final 401 must stand on its own without the earlier 404 or 200.
				changes = []string{`DELETE FROM provider_musicbrainz_delivery
					WHERE obligation=(SELECT metadata->>'mb_scope' FROM river_job WHERE id=?) AND status<>401`}
			}
			for _, change := range changes {
				err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, change, id); err != nil {
						return err
					}
					probe := ProviderCacheRepository{db: tx}
					if err := probe.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, time.Now()); err != nil {
						return err
					}
					var replaced bool
					if err := tx.NewRaw(`SELECT delivery_id<>? AND mb_river_job_id<>? FROM catalog_search_schedule
						WHERE release_id=? AND code='musicbrainz'`, args.DeliveryID, id, args.ReleaseID).Scan(ctx, &replaced); err != nil || replaced != (calls != 2) {
						t.Fatalf("isolated sweep calls=%d replaced=%v: %v", calls, replaced, err)
					}
					return stop
				})
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
			}
		}
		if err := cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, time.Now()); err != nil {
			t.Fatal(err)
		}
		var kept bool
		if err := db.NewRaw(`SELECT s.retry_after<=clock_timestamp() AND j.attempt=? AND s.last_success_at IS NULL
			FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id
			WHERE s.delivery_id=? AND j.id=?`, attempt, args.DeliveryID, id).Scan(ctx, &kept); err != nil || !kept {
			t.Fatalf("sweep replaced or renewed job %d: %v", id, err)
		}
		row := claim(id)
		if _, err := cache.ReadPublishedSearch(bind(row, album), args, time.Now()); err != nil {
			t.Fatalf("recover job %d attempt %d: %v", id, row.Attempt, err)
		}
		if err := db.NewRaw(`SELECT retry_after=?::timestamptz+interval '15 minutes'
			FROM catalog_search_schedule WHERE delivery_id=? AND mb_river_job_id=?`,
			row.AttemptedAt, args.DeliveryID, id).Scan(ctx, &kept); err != nil || !kept {
			t.Fatalf("recovered lease for job %d: %v", id, err)
		}
		return row
	}
	advance := func() {
		t.Helper()
		if err := db.NewRaw(`SELECT s.mb_river_job_id FROM catalog_search_schedule s JOIN river_job j
			ON s.mb_river_job_id=(j.metadata->>'mb_successor')::bigint
			WHERE j.id=? AND j.state='completed' AND s.delivery_id=?`, first, args.DeliveryID).Scan(ctx, &first); err != nil {
			t.Fatal(err)
		}
		root = lateClaim(first, 0)
		if pages == 1 {
			ageClaim(root) // Retry must still transfer the dispatched attempt.
		}
		reject(delivery, false)
		delivery = bind(root, album)
	}
	root = lateClaim(first, root.Attempt) // only the 404 survived NOWAIT
	reject(delivery, false)
	late, stopLate := context.WithTimeout(bind(root, album), 15*time.Minute)
	defer stopLate()
	delivery = late
	exec(`UPDATE catalog_search_schedule SET retry_after=clock_timestamp()-interval '1 second' WHERE delivery_id=?`, args.DeliveryID)
	miss(delivery, true)
	if _, err := provider.SearchArtists(delivery, "prefix", 0, 1); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || pages != 0 || calls != 0 {
		t.Fatalf("continuation after release miss: %v pages=%d calls=%d", err, pages, calls)
	}
	advance()
	miss(delivery, false)
	if err := search(delivery); !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
		t.Fatalf("unhandled release miss: %v calls=%d", err, calls)
	}
	delivery = bind(root, album)
	miss(delivery, true)
	for i := range 2 {
		if i != 0 {
			advance()
			miss(delivery, true)
		}
		got, err := provider.SearchArtists(delivery, "prefix", 0, 1)
		if err != nil || string(got.Raw) != page || pages != 1 {
			t.Fatalf("accepted prefix %d: %v pages=%d", i, err, pages)
		}
		if i == 0 {
			if err := search(delivery); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || calls != 0 {
				t.Fatalf("continuation after page: %v calls=%d", err, calls)
			}
		}
	}
	if err := search(delivery); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || calls != 1 {
		t.Fatalf("first dispatch: %v calls=%d", err, calls)
	}
	var next int64
	if err := db.NewRaw(`SELECT n.id FROM river_job p JOIN river_job n ON n.id=(p.metadata->>'mb_successor')::bigint
		JOIN provider_musicbrainz_delivery d ON d.job_id=n.id AND d.obligation=p.metadata->>'mb_scope'
		JOIN catalog_search_schedule s ON s.delivery_id::text=n.args->>'delivery_id'
		WHERE p.id=? AND p.state='completed' AND n.state='scheduled' AND n.priority=4 AND n.queue=p.queue
		AND n.kind=p.kind AND n.args=p.args AND n.attempt=0 AND d.state='pending' AND d.attempts=1
		AND s.mb_river_job_id=n.id AND s.retry_after=n.scheduled_at+interval '15 minutes' AND s.last_success_at IS NULL`, first).Scan(ctx, &next); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(ctx, CompactMusicBrainzDeliverySQL, first, root.Attempt, *root.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	if err := AdmitMusicBrainzDelivery(ctx, db, root); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		t.Fatalf("old delivery admitted: %v", err)
	}
	if err := search(bind(root, album)); !errors.Is(err, ErrIncomingMatchConflict) || calls != 1 {
		t.Fatalf("previous owner after transfer: %v calls=%d", err, calls)
	}
	exec(`UPDATE provider_musicbrainz_delivery SET scheduled_at=clock_timestamp() WHERE job_id=?`, next)
	successor := lateClaim(next, 0)
	reject(delivery, false)
	var retained bool
	if err := db.NewRaw(`SELECT s.last_success_at IS NULL AND j.state='running' AND NOT EXISTS (
			SELECT FROM provider_local_release WHERE local_release_id=s.release_id AND provider_id=?)
		FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id
		WHERE s.delivery_id=? AND j.id=? AND j.attempt=? AND j.attempted_at=?`,
		snapshot.Source.ProviderID, args.DeliveryID, next, successor.Attempt, successor.AttemptedAt).Scan(ctx, &retained); err != nil || !retained || calls != 1 || lookups != 1 {
		t.Fatalf("successor retained=%v calls=%d lookups=%d err=%v", retained, calls, lookups, err)
	}
	changed := album
	changed.editionInputs += "changed"
	if err := search(bind(successor, changed)); !errors.Is(err, ErrIncomingMatchConflict) || calls != 1 {
		t.Fatalf("changed CURRENT admitted: %v calls=%d", err, calls)
	}
	for i := range 2 {
		if i != 0 {
			successor = lateClaim(next, successor.Attempt) // lost ACK after the negative result
			reject(delivery, false)                        // same physical ID, superseded execution stamp
		}
		delivery = bind(successor, album)
		miss(delivery, true)
		err := search(delivery)
		if _, status, _ := musicbrainz.FailureDiagnostic(err); !musicbrainz.TerminalRequestFailure(err) || status != 401 || calls != 2 {
			t.Fatalf("negative result %d: %v status=%d calls=%d", i, err, status, calls)
		}
	}
	var attempts int
	if err := db.NewRaw(`SELECT attempts FROM provider_musicbrainz_delivery WHERE job_id=? AND status=401 AND state='failed'`, next).Scan(ctx, &attempts); err != nil || attempts != 2 {
		t.Fatalf("transport retry spent %d attempts: %v", attempts, err)
	}
	delivery = bind(successor, album)
	miss(delivery, true)
	if _, err := provider.SearchArtists(delivery, "another", 0, 1); !errors.Is(err, ErrIncomingMatchConflict) || calls != 2 {
		t.Fatalf("new fingerprint after lost ACK: %v calls=%d", err, calls)
	}
	exec(`UPDATE river_job SET state='cancelled',finalized_at=clock_timestamp() WHERE id=?`, next)
	if _, err := db.DB.ExecContext(ctx, CompactMusicBrainzDeliverySQL, next, successor.Attempt, *successor.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	var intact bool
	if err := db.NewRaw(`SELECT last_success_at IS NULL AND NOT EXISTS (
			SELECT FROM provider_musicbrainz_delivery d JOIN river_job j ON d.obligation=j.metadata->>'mb_scope' WHERE j.id=?)
		AND (SELECT count(*) FROM river_job WHERE args->>'delivery_id'=?::text)=4
		FROM catalog_search_schedule WHERE delivery_id=?`, next, args.DeliveryID, args.DeliveryID).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("terminal published delivery: intact=%v err=%v", intact, err)
	}
	duplicate, err := client.Insert(ctx, args, nil)
	if err != nil || duplicate.Job.ID == next {
		t.Fatalf("duplicate job: %v", err)
	}
	other := claim(duplicate.Job.ID)
	if err := search(bind(other, album)); !errors.Is(err, ErrIncomingMatchConflict) || calls != 2 {
		t.Fatalf("duplicate after compaction: %v calls=%d", err, calls)
	}
	exec(`UPDATE river_job SET state='cancelled',finalized_at=clock_timestamp() WHERE id=?`, other.ID)
	exec(`UPDATE catalog_search_schedule SET first_seen_at=?,retry_after=? WHERE delivery_id=?`, firstSeen, now.Add(15*time.Minute), args.DeliveryID)
}

func claimPublishedJob(t *testing.T, db *bun.DB, client *river.Client[*sql.Tx], id int64) *rivertype.JobRow {
	t.Helper()
	ctx := t.Context()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`UPDATE river_job SET state='running',attempt=attempt+1,attempted_at=clock_timestamp() WHERE id=?`, id)
	row, err := client.JobGet(ctx, id)
	if err == nil {
		err = AdmitMusicBrainzDelivery(ctx, db, row)
	}
	if err != nil {
		t.Fatalf("claim published search %d: %v", id, err)
	}
	return row
}

func publishedClaim(t *testing.T, db *bun.DB, client *river.Client[*sql.Tx], args PublishedSearchArgs, album PublishedAlbum, logs *bytes.Buffer) (context.Context, deliverydiagnostic.ExecutionStamp) {
	t.Helper()
	ctx := t.Context()
	var id int64
	if err := db.NewRaw(`SELECT mb_river_job_id FROM catalog_search_schedule WHERE delivery_id=?`, args.DeliveryID).Scan(ctx, &id); err != nil {
		t.Fatal(err)
	}
	row := claimPublishedJob(t, db, client, id)
	stamp := deliverydiagnostic.ExecutionStamp{JobID: id, Attempt: row.Attempt, AttemptedAt: *row.AttemptedAt}
	ctx = context.WithValue(ctx, publishedLoggerKey{}, slog.New(slog.NewJSONHandler(logs, nil)))
	ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	ctx, err := WithPublishedSearchInputs(MusicBrainzDeliveryContext(ctx, db, client, row, &args), album)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, stamp
}

func checkPublishedLog(t *testing.T, logs *bytes.Buffer, stamp deliverydiagnostic.ExecutionStamp, fields map[string]any) {
	t.Helper()
	if stamp.Valid() {
		fields["diagnostic_ref"] = stamp.Reference()
		fields["river_attempt"] = float64(stamp.Attempt)
	}
	var event map[string]any
	if json.Unmarshal(logs.Bytes(), &event) != nil || event["level"] != "INFO" || event["msg"] != "published search" ||
		event["time"] == nil || len(event) != len(fields)+3 {
		t.Fatal("unexpected published search log or execution")
	}
	for key, value := range fields {
		if event[key] != value {
			t.Fatalf("unexpected published search %s", key)
		}
	}
	logs.Reset()
}

// A real NOWAIT on another connection separates the committed journal page
// from the positive proposal, which only completion can apply.
func checkPublishedScoreRecovery(t *testing.T, f pendingGraphFixture, client *river.Client[*sql.Tx], args PublishedSearchArgs, album PublishedAlbum, now time.Time, proposal PublishedSearchResult,
	run func(context.Context, *ProviderCacheRepository, PublishedSearchArgs, time.Time, func(context.Context, PublishedAlbum) (PublishedSearchResult, error)) error,
) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	var firstSeen time.Time
	if err := db.NewRaw(`UPDATE catalog_search_schedule SET retry_after=GREATEST(retry_after,clock_timestamp()+interval '5 minutes')
		WHERE delivery_id=? RETURNING first_seen_at`, args.DeliveryID).Scan(ctx, &firstSeen); err != nil {
		t.Fatal(err)
	}
	// The outer fixture advances a business clock. Recovery also compares
	// the actual River start, so keep this worker's clock no later than it.
	if err := db.NewRaw(`UPDATE catalog_search_schedule SET first_seen_at=LEAST(first_seen_at,clock_timestamp()-interval '10 years')
		WHERE delivery_id=? RETURNING LEAST(?::timestamptz,clock_timestamp())`, args.DeliveryID, now).Scan(ctx, &now); err != nil {
		t.Fatal(err)
	}
	const page = `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Artist"}]}`
	var sends, scores int
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: "https://fixture.invalid",
		ConfigurationIdentity: args.ConfigurationIdentity, HTTPClient: &http.Client{Transport: lyricsTransport(func(req *http.Request) (*http.Response, error) {
			sends++
			expirePublishedOnWire(t, req.Context(), db, args, f.source.Endpoint)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(page)), Request: req}, nil
		})}})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	var previous deliverydiagnostic.ExecutionStamp
	var delivery context.Context
	var retained bool
	// Model the gap between River's claim clock and the worker deadline.
	// Cross both the service and database clocks without sleeping.
	expire := func() {
		t.Helper()
		exec(`UPDATE catalog_search_schedule SET retry_after=LEAST(?::timestamptz,clock_timestamp())-interval '1 second'
			WHERE delivery_id=?`, now, args.DeliveryID)
	}
	for i, target := range []string{"river_nowait", "local_release", ""} {
		if target == "" {
			// A foreground job can arrive before recovery or after the first
			// priority check, just before a new request would reach the wire.
			for _, prewire := range []bool{false, true} {
				var foreground int64
				enqueue := func() {
					t.Helper()
					if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,max_attempts,state,scheduled_at)
						VALUES ('provider_fetch_v1',?,'{}',1,'available',clock_timestamp()) RETURNING id`,
						MusicBrainzFetchQueue).Scan(ctx, &foreground); err != nil {
						t.Fatal(err)
					}
				}
				if !prewire {
					enqueue()
				}
				claim, stamp := publishedClaim(t, db, client, args, album, &logs)
				if prewire {
					// The job can also start just before the old reservation expires.
					exec(`UPDATE catalog_search_schedule SET retry_after=clock_timestamp()+interval '1 minute'
						WHERE delivery_id=?`, args.DeliveryID)
					exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, uuid.New(), f.position)
					if err := RetainPublishedSearch(claim, args, time.Minute); !errors.Is(err, ErrIncomingMatchConflict) {
						t.Fatalf("priority yield with changed CURRENT: %v", err)
					}
					exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, album.Generations[f.position], f.position)
				}
				var minimum time.Time
				if err := db.NewRaw(`SELECT GREATEST(retry_after,clock_timestamp()+interval '16 minutes')
					FROM catalog_search_schedule WHERE delivery_id=?`, args.DeliveryID).Scan(ctx, &minimum); err != nil {
					t.Fatal(err)
				}
				workerNow := now
				if !prewire {
					// At first read even the claim-based renewal has expired.
					// The actual worker timeout starts only after the claim.
					workerNow = stamp.AttemptedAt.Add(15 * time.Minute)
					expire()
				}
				err := run(claim, f.cache, args, workerNow, func(ctx context.Context, _ PublishedAlbum) (PublishedSearchResult, error) {
					if !prewire {
						t.Fatal("foreground work did not prevent evaluation")
					}
					if err := db.NewRaw(`SELECT retry_after=?::timestamptz+interval '15 minutes'
						FROM catalog_search_schedule WHERE delivery_id=?`, stamp.AttemptedAt, args.DeliveryID).Scan(ctx, &retained); err != nil || !retained {
						t.Fatalf("short reservation did not follow the execution start: %v", err)
					}
					expire()
					enqueue()
					_, err := provider.SearchArtists(ctx, "another page", 0, 1)
					return PublishedSearchResult{}, err
				})
				var wait *river.JobSnoozeError
				if !errors.As(err, &wait) || wait.Duration != time.Minute || musicbrainz.DeliveryDeferred(claim) ||
					stamp.JobID != previous.JobID || stamp.Attempt != previous.Attempt+1 || sends != 1 || scores != 2 || logs.Len() != 0 {
					t.Fatalf("priority yield prewire=%v sends=%d scores=%d err=%v", prewire, sends, scores, err)
				}
				if err := db.NewRaw(`SELECT s.retry_after>=? AND s.last_success_at IS NULL
					AND NOT jsonb_exists(j.metadata,'mb_successor') AND NOT jsonb_exists(j.metadata,'mb_terminal')
					AND (SELECT count(*)=1 AND bool_and(state='complete' AND attempts=1 AND status=200)
						FROM provider_musicbrainz_delivery WHERE obligation=j.metadata->>'mb_scope')
					FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id
					WHERE s.delivery_id=? AND j.id=? AND j.attempt=? AND j.attempted_at=? AND j.state='running'`,
					minimum, args.DeliveryID, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &retained); err != nil || !retained {
					t.Fatalf("priority yield lost the reservation or journal: %v", err)
				}
				// Model River's unspent attempt and advance directly to the next claim.
				exec(`UPDATE river_job SET state='scheduled',attempt=attempt-1,scheduled_at=clock_timestamp() WHERE id=?`, stamp.JobID)
				exec(`DELETE FROM river_job WHERE id=?`, foreground)
			}
		}
		claim, stamp := publishedClaim(t, db, client, args, album, &logs)
		if i > 0 && (stamp.JobID != previous.JobID || stamp.Attempt != previous.Attempt+1 || stamp.Reference() == previous.Reference()) {
			t.Fatal("unexpected recovery execution")
		}
		if i == 1 {
			// Neither the old stamp nor changed CURRENT may revive the lease.
			if _, err := f.cache.ReadPublishedSearch(delivery, args, now); !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("expired page under old execution: %v", err)
			}
			// Commit a configuration change after the RR snapshot, before
			// acquiring the shared gate. The source row deliberately survives.
			err := db.RunInTx(claim, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`); err != nil {
					return err
				}
				exec(`UPDATE app_setting SET setting_value='changed' WHERE setting_name='musicbrainz_config_identity'`)
				cache := ProviderCacheRepository{db: tx}
				_, err := cache.ReadPublishedSearch(ctx, args, now)
				return err
			})
			exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, args.ConfigurationIdentity)
			assertTrackEditionSQLState(t, err, "40001")
			err = db.RunInTx(claim, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `SELECT generation FROM track_publication WHERE position_id=?`, f.position); err != nil {
					return err
				}
				exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, uuid.New(), f.position)
				cache := ProviderCacheRepository{db: tx}
				_, err := cache.ReadPublishedSearch(ctx, args, now)
				return err
			})
			assertTrackEditionSQLState(t, err, "40001")
			if _, err := f.cache.ReadPublishedSearch(claim, args, now); !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("expired page with changed CURRENT: %v", err)
			}
			exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, album.Generations[f.position], f.position)
			// Even when every existing row still matches, the enclosing RR
			// snapshot cannot establish that no new FIRST was committed.
			err = db.RunInTx(claim, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
				cache := ProviderCacheRepository{db: tx}
				_, err := cache.ReadPublishedSearch(ctx, args, now)
				return err
			})
			if !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("renewal inside a pinned snapshot: %v", err)
			}
		}
		deliveryBeforeRetry := delivery
		previous, delivery = stamp, claim
		var competitor bun.Tx
		err := run(claim, f.cache, args, now, func(ctx context.Context, current PublishedAlbum) (PublishedSearchResult, error) {
			if target == "" {
				expire() // Replay, scoring and completion must all keep the same owner.
				stale, cancel := context.WithTimeout(deliveryBeforeRetry, 15*time.Minute)
				defer cancel()
				if err := RetainPublishedSearch(stale, args, time.Minute); !errors.Is(err, ErrIncomingMatchConflict) {
					t.Fatalf("superseded execution crossed expiry: %v", err)
				}
			}
			found, err := provider.SearchArtists(ctx, "fixture", 0, 1)
			if err != nil || string(found.Raw) != page || sends != 1 {
				t.Fatalf("accepted page: sends=%d err=%v", sends, err)
			}
			current.Snapshot = album.Snapshot
			got, err := f.cache.ScorePublishedSearch(ctx, args, now, current, PublishedSearchResult{Evidence: proposal.Evidence},
				func(_ context.Context, _ string, input PublishedAlbum) (PublishedSearchResult, error) {
					if err := input.AdmitEdition("positive"); err != nil {
						return PublishedSearchResult{}, err
					}
					scores++
					return proposal, nil
				})
			if err != nil || got.Target != proposal.Target || len(got.Pairs) != 1 {
				t.Fatalf("positive trial: %v", err)
			}
			if target == "" {
				if err := db.NewRaw(`SELECT retry_after<=clock_timestamp() FROM catalog_search_schedule
					WHERE delivery_id=?`, args.DeliveryID).Scan(ctx, &retained); err != nil || !retained {
					t.Fatalf("replay or score slid the lease: %v", err)
				}
			}
			checkPublishedLog(t, &logs, stamp, map[string]any{"phase": "score", "owner_verified": true, "admitted": true,
				"replayed": false, "score_outcome": "positive", "commit": "unconfirmed", "success": true})
			if target != "" {
				// Hold only the selected row across the service's completion transaction.
				competitor, err = db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = competitor.Rollback() })
				if target == "river_nowait" {
					_, err = competitor.ExecContext(ctx, `SELECT id FROM river_job WHERE id=? FOR UPDATE`, stamp.JobID)
				} else {
					_, err = competitor.ExecContext(ctx, `SELECT id FROM local_release WHERE id=? FOR UPDATE`, f.release)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			return got, nil
		})
		if scores != i+1 || sends != 1 {
			t.Fatalf("unexpected recovery effects: scores=%d sends=%d", scores, sends)
		}
		if target == "" {
			if err != nil {
				t.Fatal(err)
			}
			checkPublishedLog(t, &logs, stamp, map[string]any{"phase": "complete", "owner_verified": true, "commit": "completion", "success": true})
			break
		}
		assertTrackEditionSQLState(t, err, "55P03")
		if errors.Is(err, ErrIncomingMatchConflict) != (target == "local_release") {
			t.Fatalf("unexpected domain conflict for %s", target)
		}
		checkPublishedLog(t, &logs, stamp, map[string]any{"phase": "complete", "owner_verified": false, "sqlstate": "55P03",
			"lock_target": target, "commit": "unconfirmed", "success": false})
		if err := competitor.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT s.last_success_at IS NULL AND j.state='running' AND j.attempt=? AND j.attempted_at=?
			AND NOT jsonb_exists(s.edition_score_outcomes,'search') AND NOT jsonb_exists(s.edition_score_outcomes,'miss:search')
			AND NOT EXISTS (SELECT FROM provider_local_release WHERE local_release_id=s.release_id AND provider_id=?)
			AND (SELECT count(*) FROM provider_musicbrainz_delivery WHERE obligation=j.metadata->>'mb_scope'
				AND job_id=j.id AND state='complete' AND attempts=1 AND status=200)=1
			FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id WHERE s.delivery_id=? AND j.id=?`,
			stamp.Attempt, stamp.AttemptedAt, f.source.ProviderID, args.DeliveryID, stamp.JobID).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("owner, page or application changed: %v", err)
		}
		// Let the scheduler observe an expired reservation while River still
		// owes the retry. Model both clocks without a fifteen-minute sleep.
		exec(`UPDATE river_job SET state='retryable',scheduled_at=clock_timestamp() WHERE id=?`, stamp.JobID)
		exec(`UPDATE catalog_search_schedule SET retry_after=LEAST(?::timestamptz,clock_timestamp())-interval '1 second'
			WHERE delivery_id=?`, now, args.DeliveryID)
		source := AutomaticFallbackProviderSource{ID: f.source.ID, ProviderID: f.source.ProviderID,
			Endpoint: f.source.Endpoint, ConfigurationIdentity: f.source.ConfigurationIdentity}
		if err := f.cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, now); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT delivery_id=? AND mb_river_job_id=? AND retry_after<=? AND last_success_at IS NULL
			FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'`,
			args.DeliveryID, stamp.JobID, now, args.ReleaseID).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("scheduler replaced or renewed the retryable delivery: %v", err)
		}
	}
	if err := db.NewRaw(`SELECT delivery_id IS NULL AND mb_river_job_id IS NULL AND retry_after IS NULL AND last_success_at=?
		AND (SELECT count(*) FROM provider_local_release WHERE local_release_id=? AND provider_id=? AND method='automatic')=1
		AND (SELECT count(*) FROM river_job WHERE args->>'delivery_id'=?::text)=1
		FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'`,
		now, f.release, f.source.ProviderID, args.DeliveryID, f.release).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("unexpected binding or completion: %v", err)
	}
	exec(`UPDATE catalog_search_schedule SET first_seen_at=? WHERE release_id=? AND code='musicbrainz'`, firstSeen, f.release)
	var ack int64
	if err := db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=clock_timestamp()
		WHERE id=? AND state='running' AND attempt=? AND attempted_at=? RETURNING id`,
		previous.JobID, previous.Attempt, previous.AttemptedAt).Scan(ctx, &ack); err != nil || ack != previous.JobID {
		t.Fatalf("expected one ACK for the successful claim: %v", err)
	}
	if _, err := db.DB.ExecContext(ctx, CompactMusicBrainzDeliverySQL, ack, previous.Attempt, previous.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	err = run(delivery, f.cache, args, now, func(context.Context, PublishedAlbum) (PublishedSearchResult, error) {
		t.Fatal("stale worker entered evaluation after ACK")
		return PublishedSearchResult{}, nil
	})
	if err != nil || scores != 3 || sends != 1 || logs.Len() != 0 {
		t.Fatalf("stale delivery: scores=%d sends=%d err=%v", scores, sends, err)
	}
}

func checkPublishedSavedScore(t *testing.T, f pendingGraphFixture, client *river.Client[*sql.Tx], args PublishedSearchArgs, album PublishedAlbum, now time.Time, evidence PublishedSearchResult, outcome string, replay bool, calls *int) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`UPDATE catalog_search_schedule SET retry_after=GREATEST(retry_after,clock_timestamp()+interval '5 minutes') WHERE delivery_id=?`, args.DeliveryID)
	var logs bytes.Buffer
	delivery, stamp := publishedClaim(t, db, client, args, album, &logs)
	failure := errors.New("private score failure")
	result, err := f.cache.ScorePublishedSearch(delivery, args, now, album, evidence,
		func(_ context.Context, _ string, input PublishedAlbum) (PublishedSearchResult, error) {
			if err := input.AdmitEdition(outcome); err != nil {
				return evidence, err
			}
			*calls++
			if outcome == "failed" {
				return evidence, failure
			}
			return evidence, nil
		})
	if outcome == "failed" {
		if !errors.Is(err, ErrEditionScoreBlocked) || errors.Is(err, failure) == replay {
			t.Fatalf("unexpected failure replay=%v: %v", replay, err)
		}
	} else if err != nil || result.Target != uuid.Nil || len(result.Pairs) != 0 {
		t.Fatalf("unexpected negative replay=%v: %v", replay, err)
	}
	commit := outcome
	if replay {
		commit = "unconfirmed"
	}
	checkPublishedLog(t, &logs, stamp, map[string]any{"phase": "score", "owner_verified": true, "admitted": !replay,
		"replayed": replay, "score_outcome": outcome, "commit": commit, "success": outcome == "miss"})
	inputs, err := editionInputs(args, album, outcome)
	if err != nil {
		t.Fatal(err)
	}
	var saved bool
	if err := db.NewRaw(`SELECT CASE WHEN ? THEN delivery_id IS NULL AND mb_river_job_id IS NULL AND jsonb_exists(edition_score_outcomes,?::text)
		ELSE delivery_id=? AND mb_river_job_id=? AND edition_score_outcomes->'miss:search'->>'inputs'=? END
		FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'`,
		outcome == "failed", "failed:"+inputs, args.DeliveryID, stamp.JobID, inputs, args.ReleaseID).Scan(ctx, &saved); err != nil || !saved {
		t.Fatalf("missing committed %s: %v", outcome, err)
	}
	if outcome == "miss" {
		if err := f.cache.CompletePublishedSearch(delivery, args, now, album, result); err != nil {
			t.Fatal(err)
		}
		checkPublishedLog(t, &logs, stamp, map[string]any{"phase": "complete", "owner_verified": true, "commit": "completion", "success": true})
	}
	exec(`UPDATE river_job SET state='completed',finalized_at=clock_timestamp() WHERE id=?`, stamp.JobID)
}
