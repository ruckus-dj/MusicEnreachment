//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func seedPublishedRecording(t *testing.T, f pendingGraphFixture) {
	t.Helper()
	exec := musicBrainzMergeTestExec(t, t.Context(), f.f.db)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at)
		SELECT provider_source_id,provider_id,'recording',fields#>>'{normalized_tracks,0,recording_provider_key}','Track',
		'{"title":"Track","artist-credit":[]}','{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}',3,2,true,1,now()
		FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, f.releaseKey)
}

// Exercise the schedule and pair write in the same CURRENT fixture as full search.
// Local fills behind a pin, MusicBrainz behind an admitted automatic choice.
func checkPublishedEditionPairs(t *testing.T, f pendingGraphFixture, source *AutomaticFallbackProviderSource, now time.Time,
	result PublishedSearchResult, latest func(string) PublishedSearchArgs, publication func() string, editLocal func(),
) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	code, provider := "local", localProviderID
	if source != nil {
		code, provider = "musicbrainz", source.ProviderID
		exec(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)
		exec(`UPDATE metadata_edition SET pinned=false,admitted=true WHERE release_id=? AND position_id IS NULL`, f.release)
	}
	track := result.Pairs[0].ProviderTrackID
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
	schedule := func(want bool) PublishedSearchArgs {
		t.Helper()
		inserter := new(libraryProviderRefreshInserter)
		if err := f.cache.SchedulePublishedSearch(ctx, inserter, code, source, now); err != nil {
			t.Fatal(err)
		}
		if (inserter.jobID != 0) != want {
			t.Fatalf("%s pair job = %d, want scheduled=%v", code, inserter.jobID, want)
		}
		if !want {
			return PublishedSearchArgs{}
		}
		args := latest(code)
		if args.EditionEvent == uuid.Nil || args.LocalChanges {
			t.Fatalf("expected edition reservation: %+v", args)
		}
		return args
	}
	score := func(_ context.Context, catalog string, album PublishedAlbum) (PublishedSearchResult, error) {
		if catalog != code || len(album.Snapshot.Releases) != 1 || album.Snapshot.Releases[0].ID != result.Target {
			t.Fatalf("unexpected %s pair candidate: %+v", catalog, album.Snapshot.Releases)
		}
		return result, nil
	}
	review := func(args PublishedSearchArgs) error {
		return f.cache.ReviewPublishedEditionPairs(ctx, args, now, score)
	}
	replacement := func(old PublishedSearchArgs) PublishedSearchArgs {
		t.Helper()
		fresh := schedule(true)
		if fresh.EditionEvent == old.EditionEvent || fresh.DeliveryID == old.DeliveryID {
			t.Fatalf("%s edit reused the reserved event or delivery", code)
		}
		return fresh
	}
	var job PublishedSearchArgs
	if source == nil {
		request := func() PublishedSearchArgs {
			t.Helper()
			editLocal()
			return schedule(true)
		}
		checkProtectedPublishedPairs(t, f, track, request, review, publication)
		// An edit with full coverage must retire the reservation even if the pair is later freed.
		covered := request()
		exec(testpostgres.BindingSQL("track", `SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`),
			provider, track, f.position)
		editLocal()
		exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
		if err := review(covered); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("Local reservation survived a fully covered edit: %v", err)
		}
		schedule(false)
		old := request()
		schedule(false)
		editLocal()
		job = replacement(old)
		stale := job
		stale.EditionEvent = old.EditionEvent
		if err := review(stale); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("old event with fresh delivery = %v", err)
		}
		stale = job
		stale.DeliveryID = old.DeliveryID
		if err := review(stale); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("fresh event with old delivery = %v", err)
		}
	} else {
		refreshBoundPublicationProvider(t, ctx, f, "Changed secondary edition")
		schedule(false)
		var event uuid.UUID
		if err := db.NewRaw(`SELECT edition_event FROM catalog_search_schedule
			WHERE release_id=? AND code='musicbrainz' AND edition_id=? AND NOT edition_reserved`,
			f.release, result.Target).Scan(ctx, &event); err != nil {
			t.Fatal(err)
		}
		seedPublishedRecording(t, f)
		job = schedule(true)
		if job.EditionEvent != event {
			t.Fatal("Recording readiness did not resume the pending Release event")
		}
	}
	before := publication()
	if source == nil {
		// Fail the final ACK after insertion. The same delivery must remain usable.
		exec(`ALTER TABLE catalog_search_schedule ADD CONSTRAINT reject_pair_ack
			CHECK (code <> 'local' OR release_id <> ? OR edition_event IS NOT NULL)`, f.release)
		if err := review(job); err == nil || !strings.Contains(err.Error(), "reject_pair_ack") {
			t.Fatalf("expected failed pair acknowledgement, got %v", err)
		}
		exec(`ALTER TABLE catalog_search_schedule DROP CONSTRAINT reject_pair_ack`)
		var partial bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_track WHERE provider_track_id=?)`,
			track).Scan(ctx, &partial); err != nil || partial {
			t.Fatalf("pair survived failed ACK = %v, %v", partial, err)
		}
	}
	apply := func(job PublishedSearchArgs, before string) {
		t.Helper()
		if err := review(job); err != nil {
			t.Fatal(err)
		}
		if err := review(job); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("%s pair replay = %v", code, err)
		}
		schedule(false)
		var linked bool
		if err := db.NewRaw(`SELECT b.method='automatic' AND t.method='automatic' AND t.provider_track_id=?
			AND s.edition_event IS NULL AND NOT s.edition_reserved AND s.delivery_id IS NULL AND s.retry_after IS NULL
			FROM release_track r JOIN provider_local_release b ON b.local_release_id=r.release_id
			JOIN provider_local_track t ON t.provider_id=b.provider_id AND t.binding_release_id=b.provider_release_id AND t.local_track_id=r.track_id
			JOIN catalog_search_schedule s ON s.release_id=r.release_id AND s.code=?
			WHERE r.id=? AND b.provider_id=? AND b.provider_release_id=?`, track, code, f.position, provider, result.Target).
			Scan(ctx, &linked); err != nil || !linked || publication() != before {
			t.Fatalf("%s pair, ACK and unchanged publication choice = %v, %v", code, linked, err)
		}
	}
	apply(job, before)
	if source != nil {
		// Start a separate gap after the delayed Recording has already completed the first event.
		exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
		refreshBoundPublicationProvider(t, ctx, f, "Reserved secondary edition")
		old := schedule(true)
		refreshBoundPublicationProvider(t, ctx, f, "Latest secondary edition")
		fresh := replacement(old)
		before = publication()
		if err := review(old); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("superseded MusicBrainz reservation = %v", err)
		}
		apply(fresh, before)
		exec(`UPDATE metadata_edition SET pinned=true,admitted=false WHERE release_id=? AND position_id IS NULL`, f.release)
		exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
			source.ID, pendingGraphAuthorityGraph(t).Recordings[0].ProviderKey)
	}
	exec(`UPDATE position_source_authority SET mode='manual' WHERE position_id=?`, f.position)
}

func checkProtectedPublishedPairs(t *testing.T, f pendingGraphFixture, track uuid.UUID,
	request func() PublishedSearchArgs, review func(PublishedSearchArgs) error, publication func() string,
) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	bindings := func() string {
		t.Helper()
		var rows string
		if err := db.NewRaw(`SELECT jsonb_build_array(r.metadata,
			(SELECT jsonb_agg(t ORDER BY provider_track_id) FROM provider_local_track t WHERE provider_id=?))::text
			FROM release_track r WHERE r.id=?`, localProviderID, f.position).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	protected := func(job PublishedSearchArgs, reason string) {
		t.Helper()
		before, pairs := publication(), bindings()
		if err := review(job); err != nil || publication() != before || bindings() != pairs {
			t.Fatalf("pair review failed or changed %s: %v", reason, err)
		}
	}
	protected(request(), "manual source authority")
	exec(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)

	exec(`UPDATE release_track SET metadata=metadata || '{"manual_matching_override":{"title_override":"Edited"}}'::jsonb WHERE id=?`, f.position)
	protected(request(), "manual title")
	exec(`UPDATE release_track SET metadata=metadata-'manual_matching_override' WHERE id=?`, f.position)

	// A competing decision may claim either side after reservation.
	job := request()
	owner := uuid.New()
	exec(`INSERT INTO local_track(id) VALUES (?)`, owner)
	exec(testpostgres.ManualBindingSQL("track", 1), localProviderID, track, owner)
	protected(job, "occupied provider track")
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND local_track_id=?`, localProviderID, owner)

	job = request()
	other := uuid.New()
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?,provider_id,release_id,recording_id,medium,position+1,'2' FROM provider_release_track WHERE id=?`, other, track)
	exec(testpostgres.BindingSQL("track", `SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`),
		localProviderID, other, f.position)
	protected(job, "occupied local track")
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, localProviderID, other)
	exec(`DELETE FROM provider_release_track WHERE id=?`, other)
}
