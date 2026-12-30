//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

// Share the real operation, checkpoint and ACK transactions. The ordinary
// artwork worker tests cover normalization and the provider response writer.
func checkMediaProviderRecovery(t *testing.T, db *bun.DB, client *river.Client[*sql.Tx]) {
	t.Helper()
	ctx := t.Context()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	cache, source := seedMusicBrainzMergeSource(t, ctx, db)
	repo := NewSetupManagerRepository(db)
	repo.SetRiverInserter(client)
	f := seedReleaseArtworkContinuation(t, db, client)
	first := f.start(f.job()).JobID
	other, err := client.Insert(ctx, LibraryEditionArtworkArgs{ReleaseMBID: f.mbid, FrontOnly: true}, ReleaseArtworkInsertOpts(2))
	if err != nil {
		t.Fatal(err)
	}
	second := f.start(other.Job.ID).JobID
	// A third intent already exists but reaches attachment only after both
	// earlier consumers have released the version.
	late, err := client.Insert(ctx, LibraryEditionArtworkArgs{ReleaseMBID: f.mbid}, &river.InsertOpts{Queue: LibraryReleaseCoversQueue, Priority: 4})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO library_artwork_delivery(river_job_id,job_kind,job_args,priority)
		SELECT id,kind,args,priority FROM river_job WHERE id=?`, second)
	check, err := json.Marshal(mediaCheckpoint{Stage: "waiting", Outcome: "pending", CAA: "unvisited", Remaining: 4,
		Config: mediaDigest(source.ConfigurationIdentity), Policy: mediaDigest("policy"), Front: mediaDigest("front")})
	if err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	var attempt int
	attach := func(job int64) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			request, n, err := AttachMediaLookup(ctx, tx, client, source.ID, source.ConfigurationIdentity, "release", f.mbid, job, time.Now().Add(-time.Hour))
			if err != nil {
				return err
			}
			if id != uuid.Nil && (request != id || n != attempt) {
				return errors.New("incompatible second operation")
			}
			id, attempt = request, n
			if _, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery SET mb_operation_id=?,mb_attempt=?,mb_checkpoint=?::jsonb
				WHERE river_job_id=?`, id, attempt, string(check), job); err != nil {
				return err
			}
			return SettleAttachedMediaLookup(ctx, tx, client, id, attempt)
		})
	}
	if err := attach(first); err != nil {
		t.Fatal(err)
	}
	const link = "https://music.apple.com/us/album/123456"
	calls := 0
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: "https://example.test", ConfigurationIdentity: source.ConfigurationIdentity,
		HTTPClient: &http.Client{Transport: lyricsTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.Path != "/ws/2/release/"+f.mbid {
				t.Fatal("wrong media lookup")
			}
			body := `{"id":"` + f.mbid + `","title":"Album","media":[],"relations":[{"type":"streaming","url":{"resource":"` + link + `?token=private"}}]}`
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}})
	if err != nil {
		t.Fatal(err)
	}
	var previous int64
	var epoch int64
	var response musicbrainz.LookupResult
	for i := range 2 {
		op, err := repo.GetOperation(ctx, id)
		if err != nil || op.Attempt != attempt || op.RiverJobID == nil || *op.RiverJobID == previous {
			t.Fatalf("provider owner: %+v %v", op, err)
		}
		job := *op.RiverJobID
		f.start(job)
		row, err := client.JobGet(ctx, job)
		if err != nil || row.Priority != 4 || row.Queue != MusicBrainzFetchQueue {
			t.Fatalf("provider job: %v %v", row, err)
		}
		var won bool
		epoch, won, err = repo.ClaimProviderOperationDelivery(ctx, id, attempt, job)
		if err != nil || !won {
			t.Fatalf("claim: %v %v", won, err)
		}
		wire := WithMusicBrainzTickets(MusicBrainzDeliveryContext(ctx, db, client, row, mediaProviderArgs{OperationID: id, jobKind: row.Kind}))
		wire = musicbrainz.WithTicketReservation(wire, func(ctx context.Context) error {
			_, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+f.mbid, source.ConfigurationIdentity)
			return err
		})
		response, err = provider.LookupRelease(wire, f.mbid)
		if err != nil || calls != 1 {
			t.Fatalf("lookup phase %d: calls=%d err=%v", i, calls, err)
		}
		previous = job
		if i == 0 {
			exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, job)
			if _, err := db.DB.ExecContext(ctx, CompactMusicBrainzDeliverySQL, job, row.Attempt, *row.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			exec(`DELETE FROM river_job WHERE id=?`, job)
			for event := range 2 {
				changed, err := repo.RecoverTerminalMusicBrainzTTL(ctx, &job)
				if err != nil || len(changed) != 1-event {
					t.Fatalf("recovery event %d: %v %v", event, changed, err)
				}
			}
		}
	}
	// Inject the effective companion at the boundary with the graph writer.
	art := "release-url-lookup-v1:" + f.mbid
	exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at)
		VALUES (?,?,?,jsonb_build_object('relations',?::jsonb->'relations'),now())`, source.ID, source.ProviderID, art, string(response.Raw))
	exec(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, first)
	finish := func() (bool, error) {
		return repo.TransitionProviderOperationForDeliveryWithMatchingWake(ctx, id, attempt, previous, epoch, client, func(op *Operation) error {
			now := time.Now().UTC()
			op.State, op.Stage, op.StartedAt, op.FinishedAt = "succeeded", "provider_response_saved", &now, &now
			return nil
		})
	}
	exec(`CREATE FUNCTION refuse_media_wake() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'rollback media wake'; END $$`)
	exec(`CREATE TRIGGER refuse_media_wake BEFORE INSERT ON river_job FOR EACH ROW EXECUTE FUNCTION refuse_media_wake()`)
	if changed, err := finish(); changed || err == nil || !strings.Contains(err.Error(), "rollback media wake") {
		t.Fatalf("wake rollback: %v %v", changed, err)
	}
	exec(`DROP TRIGGER refuse_media_wake ON river_job`)
	key := mediaVersionKey(id, attempt)
	var rolledBack bool
	if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM provider_response_cache WHERE cache_key=?)
		AND EXISTS (SELECT FROM library_artwork_delivery WHERE river_job_id=? AND mb_checkpoint->>'stage'='waiting')`,
		key, first).Scan(ctx, &rolledBack); err != nil || !rolledBack {
		t.Fatalf("partial media commit: %v %v", rolledBack, err)
	}
	if changed, err := finish(); !changed || err != nil {
		t.Fatalf("provider finish: %v %v", changed, err)
	}
	// The second intent already existed when the provider finished.
	if err := attach(second); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_response_cache SET payload='{"relations":[]}' WHERE cache_key=?`, art)
	var resumed int64
	var version string
	if err := db.NewRaw(`SELECT a.river_job_id,b.mb_checkpoint->>'version' FROM library_artwork_delivery a
		JOIN library_artwork_delivery b USING(mb_operation_id,mb_attempt)
		WHERE a.mb_operation_id=? AND a.mb_checkpoint->>'stage'='resume' AND b.river_job_id=?
		AND b.mb_checkpoint->>'stage'='ready' AND a.mb_checkpoint->>'version'=b.mb_checkpoint->>'version'`,
		id, second).Scan(ctx, &resumed, &version); err != nil || resumed == first || len(version) != 64 {
		t.Fatalf("media owners: %d %q %v", resumed, version, err)
	}
	retire := func(job int64) {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return libraryMedia.retire(ctx, tx, job, id, attempt)
		}); err != nil {
			t.Fatal(err)
		}
	}
	retire(resumed)
	read := func() ([]byte, error) {
		return ReadMediaLookupVersion(ctx, db, id, attempt, version, source.ConfigurationIdentity, "release", f.mbid)
	}
	raw, err := read()
	if err != nil || !strings.Contains(string(raw), link) || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "title") {
		t.Fatalf("pinned media projection: %v", err)
	}
	if _, err := ReadMediaLookupVersion(ctx, db, id, attempt, version, source.ConfigurationIdentity, "release", uuid.NewString()); err == nil {
		t.Fatal("wrong edition accepted")
	}
	retire(second)
	if _, err := read(); !errors.Is(err, sql.ErrNoRows) || calls != 1 {
		t.Fatalf("last owner cleanup: calls=%d err=%v", calls, err)
	}
	third := f.start(late.Job.ID).JobID
	exec(`INSERT INTO library_artwork_delivery(river_job_id,job_kind,job_args,priority)
		SELECT id,kind,args,priority FROM river_job WHERE id=?`, third)
	if err := attach(third); err != nil {
		t.Fatal(err)
	}
	var refused bool
	if err := db.NewRaw(`SELECT mb_checkpoint->>'stage'='ready' AND mb_checkpoint->>'outcome'='failure'
		AND mb_checkpoint->>'version'='' AND NOT EXISTS (SELECT FROM provider_response_cache WHERE cache_key=?)
		AND (SELECT count(*) FROM river_job WHERE args->>'operation_id'=?::text)=1
		FROM library_artwork_delivery WHERE river_job_id=? AND mb_operation_id=? AND mb_attempt=?`,
		key, id, third, id, attempt).Scan(ctx, &refused); err != nil || !refused || calls != 1 {
		t.Fatalf("late attachment rebuilt a retired version: refused=%v calls=%d err=%v", refused, calls, err)
	}
	retire(third)
}
