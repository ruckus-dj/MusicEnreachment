//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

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
	bind := func(row *rivertype.JobRow, input PublishedAlbum) context.Context {
		t.Helper()
		delivery, err := WithPublishedSearchInputs(MusicBrainzDeliveryContext(ctx, db, client, row, &args), input)
		if err != nil {
			t.Fatal(err)
		}
		return delivery
	}
	missing := uuid.NewString()
	calls, lookups := 0, 0
	transport := lyricsTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/ws/2/release/"+missing {
			lookups++
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
		}
		calls++
		if req.URL.Path != "/ws/2/artist/" || req.URL.Query().Get("query") != "fixture" {
			t.Fatal("wrong published search request")
		}
		if calls == 1 {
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
	exec(`UPDATE catalog_search_schedule SET first_seen_at=clock_timestamp()-interval '10 years',
		retry_after=clock_timestamp() WHERE delivery_id=?`, args.DeliveryID)
	if err := search(bind(root, album)); !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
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
	delivery := bind(root, album)
	miss(delivery, true)
	cache := NewProviderCacheRepository(db)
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
	if err := search(delivery); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || calls != 0 {
		t.Fatalf("continuation after release miss: %v calls=%d", err, calls)
	}
	if err := db.NewRaw(`SELECT s.mb_river_job_id FROM catalog_search_schedule s JOIN river_job j
		ON s.mb_river_job_id=(j.metadata->>'mb_successor')::bigint
		WHERE j.id=? AND j.state='completed' AND s.delivery_id=?`, first, args.DeliveryID).Scan(ctx, &first); err != nil {
		t.Fatal(err)
	}
	root = claim(first)
	reject(delivery, false)
	delivery = bind(root, album)
	miss(delivery, false)
	if err := search(delivery); !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
		t.Fatalf("unhandled release miss: %v calls=%d", err, calls)
	}
	delivery = bind(root, album)
	miss(delivery, true)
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
	successor := claim(next)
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
			successor = claim(next) // lost ACK after the negative result
			reject(delivery, false) // same physical ID, superseded execution stamp
		}
		delivery = bind(successor, album)
		miss(delivery, true)
		err := search(delivery)
		if _, status, _ := musicbrainz.FailureDiagnostic(err); !musicbrainz.TerminalRequestFailure(err) || status != 401 || calls != 2 {
			t.Fatalf("negative result %d: %v status=%d calls=%d", i, err, status, calls)
		}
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
		AND (SELECT count(*) FROM river_job WHERE args->>'delivery_id'=?::text)=3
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
