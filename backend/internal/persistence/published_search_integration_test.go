//go:build integration

package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Exercise the CURRENT join, River reservation and rollback of a release
// binding when its track cannot be added in the same transaction.
func CheckPublishedSearchPinnedAlbumPostgreSQL(t *testing.T, run func(context.Context, *ProviderCacheRepository, PublishedSearchArgs, time.Time, func(context.Context, PublishedAlbum) (PublishedSearchResult, error)) error) {
	t.Parallel()
	ctx := t.Context()
	base := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(base.db)
	if ok, err := repository.CommitPublicationResult(ctx, base.guard, publicationResultForFixture(base)); err != nil || !ok {
		t.Fatalf("establish CURRENT = %v, %v", ok, err)
	}
	seedLocalNoopAuthority(t, ctx, base.db, base.guard.Epoch, base.guard.ExpectedPositionID, base.guard.CandidateGeneration)
	f := prepareBoundPublicationProvider(t, base)
	db := f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var mb uuid.UUID
	if err := db.NewRaw(`SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? AND provider_id=?`, f.release, f.source.ProviderID).Scan(ctx, &mb); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.SetMetadataEdition(ctx, f.release, uuid.Nil, mb); err != nil {
		t.Fatal(err)
	}
	local := bindAlbumReviewLocalEdition(t, f)
	testpostgres.SeedCatalogRevisions(t, db)
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	exec(`UPDATE track_publication SET validated_at=? WHERE position_id=?`, start, f.position)
	exec(`INSERT INTO media_metadata_result(id,winning_result_id,source_sha256,observed_tags,provenance,observed_at)
		SELECT ?,?,source_sha256,'{"TITLE":["Local track"]}','{}',? FROM track_publication WHERE position_id=?`,
		uuid.New(), uuid.New(), start, f.position)

	// The same CURRENT must be readable by manual rematch without the
	// automatic search locks, including after the original source is gone.
	if err := CheckMusicBrainzBindingSQL(t, db).RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		album, err := readPublishedInputs(ctx, tx, f.release, false)
		if err != nil {
			return err
		}
		if len(album.Captures) != 1 || album.Generations[f.position] != base.guard.CandidateGeneration {
			t.Errorf("manual rematch did not read the original CURRENT analysis")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	publication := func() string {
		t.Helper()
		var snapshot string
		if err := db.NewRaw(`SELECT jsonb_build_array(
			jsonb_agg(jsonb_build_array(r,p,a) ORDER BY r.id),
			(SELECT jsonb_agg(q ORDER BY q.output_epoch,q.position_id) FROM publication_reconciliation_request q),
			(SELECT jsonb_agg(s ORDER BY s.id) FROM track_source s),
			(SELECT jsonb_agg(e ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=?),
			(SELECT jsonb_agg(m ORDER BY m.decision_id,m.position_id) FROM metadata_edition_track m WHERE m.release_id=?))::text
			FROM track_publication p JOIN position_source_authority a USING (position_id)
			JOIN release_track r ON r.id=p.position_id
			WHERE r.release_id=? AND p.epoch=?`, f.release, f.release, f.release, f.f.guard.Epoch).Scan(ctx, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	jobCount := func() int {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	initialJobs := jobCount()
	priorSearches := 0
	schedule := func(now time.Time, want int) {
		want += priorSearches
		t.Helper()
		if err := f.cache.SchedulePublishedSearch(ctx, client, "local", nil, now); err != nil {
			t.Fatal(err)
		}
		var total, searches int
		if err := db.NewRaw(`SELECT count(*),count(*) FILTER (WHERE kind=?) FROM river_job`,
			PublishedSearchArgs{}.Kind()).Scan(ctx, &total, &searches); err != nil {
			t.Fatal(err)
		}
		if total != initialJobs+want || searches != want {
			t.Fatalf("at %v added %d jobs including %d searches, want only %d searches", now, total-initialJobs, searches, want)
		}
	}
	latest := func(code string) PublishedSearchArgs {
		t.Helper()
		var raw string
		if err := db.NewRaw(`SELECT args::text FROM river_job WHERE kind=? ORDER BY id DESC LIMIT 1`,
			PublishedSearchArgs{}.Kind()).Scan(ctx, &raw); err != nil {
			t.Fatal(err)
		}
		var args PublishedSearchArgs
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		if args.ReleaseID != f.release || args.Code != code || args.DeliveryID == uuid.Nil {
			t.Fatalf("unexpected published search: %+v", args)
		}
		return args
	}

	due := start.Add(720 * time.Hour)
	unbindLocal := func() {
		t.Helper()
		exec(`DELETE FROM provider_local_track WHERE provider_id=? AND binding_release_id=?`, localProviderID, local)
		exec(`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, localProviderID, local)
	}
	unbindLocal()
	initialPublication := publication()
	checkInitialLocalArtists(t, f, local, start, schedule, latest)
	priorSearches = 5
	if publication() != initialPublication {
		t.Fatal("Local artist discovery changed the pinned edition, source or CURRENT")
	}
	schedule(due, 0) // The artist alone still supplies catalog discovery.
	exec(`DELETE FROM provider_local_artist WHERE provider_id=? AND local_artist_id IN
		(SELECT artist_id FROM release_artist WHERE release_id=?)`, localProviderID, f.release)
	schedule(due.Add(-time.Second), 0)
	// A rewrite of the last CURRENT position must not restart the first interval.
	exec(`UPDATE track_publication SET validated_at=? WHERE position_id=?`, due, f.position)
	if err := f.repo.SetCatalogPolicy(ctx, "local", 1, false); err != nil {
		t.Fatal(err)
	}
	schedule(due, 0)
	if err := f.repo.SetCatalogPolicy(ctx, "local", 1, true); err != nil {
		t.Fatal(err)
	}
	// Changing just the Local interval affects the next sweep, not the
	// original observation or the MusicBrainz clock.
	if err := repository.SetCatalogSearchInterval(ctx, "local", 720, 721); err != nil {
		t.Fatal(err)
	}
	schedule(due, 0)
	if err := repository.SetCatalogSearchInterval(ctx, "local", 721, 720); err != nil {
		t.Fatal(err)
	}
	schedule(due, 1)
	schedule(due, 1)
	before := publication()
	first := latest("local")
	album, err := f.cache.ReadPublishedSearch(ctx, first, due)
	if err != nil || album.Generations[f.position] != f.f.guard.CandidateGeneration {
		t.Fatalf("read CURRENT = %+v, %v", album.Generations, err)
	}
	ids := []uuid.UUID{local}
	selection, err := NewMatchingLocalCatalogRepository(db).ReadMatchingLocalSelection(ctx,
		func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) { return ids, nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.Layouts.Releases) != 1 || len(selection.Layouts.Releases[0].Tracks) != 1 {
		t.Fatal("expected a single Local edition with one track")
	}
	track := selection.Layouts.Releases[0].Tracks[0].ID
	result := PublishedSearchResult{
		Target: local,
		Pairs:  []MatchingLayoutDecisionAssignment{{FileMemberID: album.Positions[f.position], ProviderTrackID: track}},
		Local:  domain.LocalSelectionEvidence{HeaderDigest: selection.HeaderDigest, ReleaseIDs: ids, LayoutDigest: selection.Layouts.Digest},
	}
	t.Run("Local provider guard outside search", func(t *testing.T) {
		var logs bytes.Buffer
		ctx := context.WithValue(t.Context(), publishedLoggerKey{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SELECT id FROM provider WHERE id=? FOR UPDATE`, localProviderID); err != nil {
				return err
			}
			err := db.RunInTx(ctx, nil, func(ctx context.Context, probe bun.Tx) error {
				return lockMatchingLocalCatalogEvidenceTx(ctx, probe, ids, true)
			})
			assertTrackEditionSQLState(t, err, "55P03")
			var event map[string]any
			if !errors.Is(err, ErrMatchingLocalCatalogLocked) || json.Unmarshal(logs.Bytes(), &event) != nil ||
				event["level"] != "INFO" || event["phase"] != "unknown" || event["lock_target"] != "local provider" ||
				event["sqlstate"] != "55P03" || event["diagnostic_ref"] != nil {
				t.Fatal("missing unscoped Local guard conflict")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	// Keep provider discovery independent. Lose the first delivery after
	// scoring, then obtain the same trial under a different reservation.
	searchCalls := 0
	searchMiss := func(args PublishedSearchArgs, at time.Time, input PublishedAlbum) {
		t.Helper()
		input.Snapshot.Releases = selection.Layouts.Releases
		evidence := PublishedSearchResult{Local: result.Local}
		got, err := NewProviderCacheRepository(db).ScorePublishedSearch(ctx, args, at, input, evidence,
			func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
				if err := album.AdmitEdition("planned trial"); err != nil {
					return evidence, err
				}
				searchCalls++
				return evidence, nil
			})
		if err != nil || searchCalls != 1 || got.Target != uuid.Nil || got.Local.LayoutDigest != evidence.Local.LayoutDigest {
			t.Fatalf("planned miss: calls=%d, result=%+v, err=%v", searchCalls, got, err)
		}
	}
	searchMiss(first, due, album)
	now := due.Add(time.Hour)
	schedule(now, 2)
	current := latest("local")
	if current.DeliveryID == first.DeliveryID {
		t.Fatal("expired delivery was reused")
	}
	if _, err := f.cache.ReadPublishedSearch(ctx, first, now); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("read superseded delivery = %v", err)
	}
	if err := f.cache.CompletePublishedSearch(ctx, first, now, album, result); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("complete superseded delivery = %v", err)
	}
	album, err = f.cache.ReadPublishedSearch(ctx, current, now)
	if err != nil {
		t.Fatal(err)
	}
	searchMiss(current, now, album)
	checkSecondaryAttempts(t, f, PublishedSearchArgs{Code: "local"}, selection.Layouts.Releases[0])
	stale := album
	stale.Generations = map[uuid.UUID]uuid.UUID{f.position: uuid.New()}
	if err := f.cache.CompletePublishedSearch(ctx, current, now, stale, result); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("changed generation with identical SHA = %v", err)
	}
	staleResult := result
	staleResult.Local.LayoutDigest = "superseded"
	if err := f.cache.CompletePublishedSearch(ctx, current, now, album, staleResult); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("changed Local layout = %v", err)
	}
	// A second position sharing the local track conflicts after release insertion.
	other := uuid.New()
	exec(insertUnboundSiblingSQL, other, f.position)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := syncMetadataPositions(ctx, tx, []uuid.UUID{other}, nil); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, shareSiblingTrackSQL, f.position, other); err != nil {
			return err
		}
		return syncMetadataPositions(ctx, tx, nil, []uuid.UUID{other})
	}); err != nil {
		t.Fatal(err)
	}
	shared, err := f.cache.ReadPublishedSearch(ctx, current, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.cache.CompletePublishedSearch(ctx, current, now, shared, result); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("shared track = %v", err)
	}
	if publication() != before {
		t.Fatal("conflict changed the edition, source authority or CURRENT")
	}
	var intact bool
	if err := db.NewRaw(`SELECT delivery_id=? AND mb_river_job_id IS NULL AND last_success_at IS NULL
		AND NOT EXISTS (SELECT FROM provider_local_release WHERE provider_id=? AND local_release_id=?)
		AND NOT EXISTS (SELECT FROM provider_local_track WHERE provider_id=? AND provider_track_id=?)
		FROM catalog_search_schedule WHERE release_id=? AND code='local'`,
		current.DeliveryID, localProviderID, f.release, localProviderID, track, f.release).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("rollback retained delivery without partial bindings = %v, %v", intact, err)
	}
	exec(`DELETE FROM release_track WHERE id=?`, other)
	if err := f.cache.CompletePublishedSearch(ctx, current, now, album, result); err != nil {
		t.Fatal(err)
	}
	if err := f.cache.CompletePublishedSearch(ctx, current, now, album, result); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("replayed delivery = %v", err)
	}
	var linked bool
	checkLocal := func() {
		t.Helper()
		if publication() != before {
			t.Fatal("additional binding changed CURRENT, publication request, saved choice or assignments")
		}
		if err := db.NewRaw(`SELECT e.pinned AND e.provider_release_id=? AND p.generation=?
		AND b.provider_release_id=? AND t.provider_track_id=? AND b.method='automatic' AND t.method='automatic'
		AND s.delivery_id IS NULL AND s.retry_after IS NULL AND s.pending_local_editions='{}'
		AND s.first_seen_at=? AND s.last_success_at=?
		FROM metadata_edition e JOIN release_track r ON r.release_id=e.release_id
		JOIN track_publication p ON p.position_id=r.id AND p.epoch=?
		JOIN provider_local_release b ON b.local_release_id=e.release_id AND b.provider_id=?
		JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.provider_id=b.provider_id
		JOIN catalog_search_schedule s ON s.release_id=e.release_id AND s.code='local'
		WHERE e.position_id IS NULL AND e.release_id=? AND r.id=?`,
			mb, f.f.guard.CandidateGeneration, local, track, start, now, f.f.guard.Epoch, localProviderID, f.release, f.position).
			Scan(ctx, &linked); err != nil || !linked {
			t.Fatalf("additional Local bindings with pinned MusicBrainz and original CURRENT = %v, %v", linked, err)
		}
	}
	checkLocal()
	schedule(now.Add(720*time.Hour), 2) // Release binding alone suppresses another search.

	// With only the artist linked, Local edits survive disablement and bypass the full-search interval.
	unbindLocal()
	exec(testpostgres.BindingSQL("artist", `SELECT c.provider_id,c.artist_id,a.artist_id,'manual',NULL
		FROM provider_release_artist_credit c JOIN release_artist a ON a.release_id=? AND a.position=0
		WHERE c.release_id=? AND c.present`), f.release, local)
	second := uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Second edition')`,
		second, localProviderID, second.String())
	exec(`INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id)
		SELECT provider_id,?,position,artist_id FROM provider_release_artist_credit WHERE release_id=? AND present`, second, local)
	if err := f.repo.SetCatalogPolicy(ctx, "local", 1, false); err != nil {
		t.Fatal(err)
	}
	request := func(id uuid.UUID) map[uuid.UUID]uuid.UUID {
		t.Helper()
		var pending map[uuid.UUID]uuid.UUID
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := requestLocalEditionMatchingTx(ctx, tx, id, uuid.Nil); err != nil {
				return err
			}
			var raw string
			if err := tx.NewRaw(`SELECT pending_local_editions::text FROM catalog_search_schedule
				WHERE release_id=? AND code='local'`, f.release).Scan(ctx, &raw); err != nil {
				return err
			}
			return json.Unmarshal([]byte(raw), &pending)
		}); err != nil {
			t.Fatal(err)
		}
		return pending
	}
	firstRevision := request(local)[local]
	both := request(second)
	if firstRevision == uuid.Nil || len(both) != 2 || both[local] != firstRevision || both[second] == uuid.Nil {
		t.Fatalf("pending Local editions = %v, first revision %v", both, firstRevision)
	}
	reviewAt := now.Add(time.Hour)
	schedule(reviewAt, 2)
	if err := f.repo.SetCatalogPolicy(ctx, "local", 1, true); err != nil {
		t.Fatal(err)
	}
	schedule(reviewAt, 3)
	changes := latest("local")
	if !changes.LocalChanges || changes.DeliveryID == current.DeliveryID {
		t.Fatalf("expected a fresh Local changes delivery: %+v", changes)
	}
	// The reservation must pick up a newer revision and recheck artist credits at review time.
	edited := request(local)
	if len(edited) != 2 || edited[local] == uuid.Nil || edited[local] == firstRevision || edited[second] != both[second] {
		t.Fatalf("revised Local editions = %v, previously %v", edited, both)
	}
	calls := 0
	score := func(_ context.Context, code string, input PublishedAlbum) (PublishedSearchResult, error) {
		if err := input.AdmitEdition("local changes"); err != nil {
			return PublishedSearchResult{}, err
		}
		calls++
		releases := input.Snapshot.Releases
		if code != "local" || input.Snapshot.Source.ProviderID != localProviderID || len(releases) != 1 || releases[0].ID != local {
			t.Fatalf("expected only the still credited Local edition, got %s: %+v", code, releases)
		}
		if calls == 1 {
			return PublishedSearchResult{Target: second}, nil
		}
		return result, nil
	}
	// A failed secondary trial is also terminal on the Local change route.
	err = f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, func(_ context.Context, _ string, input PublishedAlbum) (PublishedSearchResult, error) {
		// The pending batch gained a credited but still empty edition since the failure.
		if !slices.ContainsFunc(input.Snapshot.Releases, func(row catalogdb.MatchingRelease) bool {
			return row.ID == second && len(row.Tracks) == 0
		}) {
			t.Fatal("empty Local edition missing from review evidence")
		}
		if err := input.AdmitEdition("A"); err != nil {
			return PublishedSearchResult{}, err
		}
		t.Fatal("same trial admitted under a different role")
		return PublishedSearchResult{}, nil
	})
	if !errors.Is(err, ErrEditionScoreBlocked) {
		t.Fatalf("cross-role failure: %v", err)
	}
	schedule(reviewAt, 3)
	if pending := request(local); pending[second] != both[second] {
		t.Fatalf("failure consumed unrelated pending revisions: %v", pending)
	}
	priorSearches++
	schedule(reviewAt, 3)
	changes = latest("local")
	exec(`UPDATE provider_release_artist_credit SET present=false WHERE release_id=?`, second)
	wrong := changes
	wrong.DeliveryID = current.DeliveryID
	if err := f.cache.ReviewPublishedLocalChanges(ctx, wrong, reviewAt, score); !errors.Is(err, ErrIncomingMatchConflict) || calls != 0 {
		t.Fatalf("stale Local token = %v, score calls = %d", err, calls)
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, score); !errors.Is(err, ErrIncomingMatchConflict) || calls != 1 {
		t.Fatalf("stale Local target = %v, score calls = %d", err, calls)
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, score); err != nil {
		t.Fatal(err)
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, score); !errors.Is(err, ErrIncomingMatchConflict) || calls != 2 {
		t.Fatalf("Local replay = %v, score calls = %d", err, calls)
	}
	checkLocal()

	// A new Local edition must reach comparison even with all pairs occupied.
	secondTrack := uuid.New()
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?,provider_id,?,recording_id,medium,position,displayed_number FROM provider_release_track WHERE id=?`,
		secondTrack, second, track)
	testpostgres.SeedCatalogRevisions(t, db)
	exec(`UPDATE provider_release_artist_credit SET present=true WHERE release_id=?`, second)
	request(second)
	schedule(reviewAt, 4)
	changes = latest("local")
	// The missing track fails inside insertPublishedBindings, after both
	// previous edges were removed. The same delivery must still be usable.
	destination := uuid.New()
	replace := func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := album.AdmitEdition("local replacement"); err != nil {
			return PublishedSearchResult{}, err
		}
		rows := album.Snapshot.Releases
		if len(rows) != 2 || !slices.ContainsFunc(rows, func(row catalogdb.MatchingRelease) bool {
			return row.ID == local && row.ProviderKey == album.CurrentKey
		}) || !slices.ContainsFunc(rows, func(row catalogdb.MatchingRelease) bool {
			return row.ID == second && len(row.Tracks) > 0 && row.Tracks[0].ID == secondTrack
		}) {
			t.Fatalf("Local secondary comparison = %+v", rows)
		}
		return PublishedSearchResult{Target: second, Pairs: []MatchingLayoutDecisionAssignment{{
			FileMemberID: album.Positions[f.position], ProviderTrackID: destination,
		}}}, nil
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, replace); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("missing replacement track = %v", err)
	}
	if err := db.NewRaw(`SELECT b.provider_release_id=? AND t.provider_track_id=? AND s.delivery_id=?
		AND jsonb_exists(s.pending_local_editions,?::text)
		FROM catalog_search_schedule s JOIN provider_local_release b ON b.local_release_id=s.release_id
		JOIN provider_local_track t ON t.provider_id=b.provider_id AND t.binding_release_id=b.provider_release_id
		WHERE s.release_id=? AND s.code='local' AND b.provider_id=?`,
		local, track, changes.DeliveryID, second, f.release, localProviderID).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("failed replacement lost old bindings or delivery: %v", err)
	}
	destination = secondTrack
	// A pin on the incumbent blocks automatic replacement. A manual
	// track binding is independently protected after removing that pin.
	if err := f.repo.SetMetadataEdition(ctx, f.release, f.position, local); err != nil {
		t.Fatal(err)
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, replace); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT e.pinned AND e.provider_release_id=? AND m.provider_track_id=?
		FROM metadata_edition e JOIN metadata_edition_track m USING(decision_id,position_id) WHERE e.position_id=?`,
		local, track, f.position).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("replacement lost position pin: %v", err)
	}
	if err := f.repo.SetMetadataEdition(ctx, f.release, f.position, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	checkLocal()
	request(second)
	schedule(reviewAt, 5)
	exec(`UPDATE provider_local_track SET method='manual',decision_origin=NULL WHERE provider_track_id=?`, track)
	if err := f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), reviewAt, replace); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT method='manual' FROM provider_local_track WHERE provider_track_id=?`, track).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("replacement lost manual track: %v", err)
	}
	exec(`UPDATE provider_local_track SET method='automatic',decision_origin='matching' WHERE provider_track_id=?`, track)
	checkLocal()
	request(second)
	schedule(reviewAt, 6)
	// A foreign pair on an unselected track owns part of the target
	// even without a release binding. It must not be absorbed.
	extra, foreign := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?,provider_id,release_id,recording_id,medium,position+1,'2' FROM provider_release_track WHERE id=?`, extra, secondTrack)
	exec(`INSERT INTO local_track(id) VALUES (?)`, foreign)
	testpostgres.SeedCatalogRevisions(t, db)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := bindingidentity.ProvisionEntity(ctx, tx, "track", localProviderID, extra); err != nil {
			return err
		}
		_, err := writeCatalogBinding(ctx, tx, "track", bindingidentity.InsertProvisionedSQL("track",
			"VALUES (?,?,?,'automatic','matching')", ""), localProviderID, extra, foreign)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), reviewAt, replace); err != nil {
		t.Fatal(err)
	}
	checkLocal()
	if err := writeCatalogEdgesForTest(ctx, db, bindingEdgeMutation("track"),
		`DELETE FROM provider_local_track WHERE provider_track_id=? AND local_track_id=?`, extra, foreign); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM provider_release_track WHERE id=?`, extra)
	request(second)
	schedule(reviewAt, 7)
	changes = latest("local")
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, replace); err != nil {
		t.Fatal(err)
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, replace); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("replacement replay = %v", err)
	}
	preferred, preferredTrack := local, track
	exec(`UPDATE provider_release_artist_credit SET present=false WHERE release_id=?`, local)
	local, track = second, secondTrack
	result.Target, result.Pairs[0].ProviderTrackID = local, track
	checkLocal()
	schedule(reviewAt, 7)

	checkPublishedEditionPairs(t, f, nil, reviewAt, result, latest, publication, func() { request(local) })

	// The original Local edition returns to the artist's list with a better
	// album title. Local has priority 1, but MB is still the admitted choice.
	exec(`UPDATE metadata_edition SET pinned=false,admitted=true WHERE release_id=? AND position_id IS NULL`, f.release)
	exec(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)
	exec(`UPDATE provider_release_artist_credit SET present=true WHERE release_id=?`, preferred)
	exec(`UPDATE media_metadata_result SET observed_tags='{"ALBUM":["Local album"],"TITLE":["Local track"]}'
		WHERE source_sha256=(SELECT source_sha256 FROM track_publication WHERE position_id=?)`, f.position)
	request(preferred)
	if err := f.cache.SchedulePublishedSearch(ctx, client, "local", nil, reviewAt); err != nil {
		t.Fatal(err)
	}
	promotion := latest("local")
	var previous int64
	if err := db.NewRaw(`SELECT COALESCE(q.requested_generation,0)
		FROM metadata_edition e JOIN release_track r ON r.release_id=e.release_id
		JOIN provider_local_release b ON b.local_release_id=e.release_id AND b.provider_id=?
		JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.binding_release_id=b.provider_release_id
		LEFT JOIN publication_reconciliation_request q ON q.position_id=r.id AND q.output_epoch=?
		WHERE r.id=? AND e.position_id IS NULL AND e.admitted AND NOT e.pinned AND e.provider_release_id=?
		AND b.provider_release_id=? AND t.provider_track_id=? AND b.method='automatic' AND t.method='automatic'`,
		localProviderID, base.guard.Epoch, f.position, mb, second, secondTrack).Scan(ctx, &previous); err != nil {
		t.Fatalf("expected admitted MB with occupied automatic Local bindings: %v", err)
	}
	comparisons := 0
	promote := func(ctx context.Context, _ string, input PublishedAlbum) (PublishedSearchResult, error) {
		if err := input.AdmitEdition("local promotion"); err != nil {
			return PublishedSearchResult{}, err
		}
		comparisons++
		if len(input.Positions) != 1 || len(input.Captures) != 1 || len(input.Snapshot.Releases) != 2 {
			t.Fatal("expected one CURRENT and two Local editions")
		}
		file := input.Positions[f.position]
		src := matching.TrialSource{ID: file.String()}
		if err := json.Unmarshal(input.Captures[0].Tags, &src.File.Tags); err != nil {
			t.Fatal(err)
		}
		var incumbent, challenger matching.TrialResult
		for _, row := range input.Snapshot.Releases {
			if len(row.Tracks) != 1 {
				t.Fatalf("expected one Local track on %s", row.ProviderKey)
			}
			trial, err := matching.PreviewTrial(ctx, []matching.TrialSource{src}, matching.TrialRelease{
				ID: row.ProviderKey, Album: matching.ExperimentAlbum{Title: row.Name},
				Positions: []matching.TrialPosition{{Track: matching.ExperimentTrack{Title: row.Tracks[0].RecordingTitle}}},
			}, input.Threshold, 1_000_000, nil)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case row.ID == second && row.ProviderKey == input.CurrentKey:
				incumbent = trial
			case row.ID == preferred && row.Tracks[0].ID == preferredTrack:
				challenger = trial
			}
		}
		if incumbent.ID == "" || challenger.Score.Value <= incumbent.Score.Value ||
			challenger.Score.Value < input.Threshold || challenger.PairScores[src.ID] < input.Threshold || len(challenger.Selected) != 1 {
			t.Fatalf("expected a strictly better complete Local edition: %+v vs %+v", challenger, incumbent)
		}
		return PublishedSearchResult{Target: preferred, Pairs: []MatchingLayoutDecisionAssignment{{
			FileMemberID: file, ProviderTrackID: preferredTrack,
		}}}, nil
	}
	if err := f.cache.ReviewPublishedLocalChanges(ctx, promotion, reviewAt, promote); err != nil {
		t.Fatal(err)
	}
	promoted, jobsBeforeReplay := publication(), jobCount()
	if err := f.cache.ReviewPublishedLocalChanges(ctx, promotion, reviewAt, promote); !errors.Is(err, ErrIncomingMatchConflict) ||
		comparisons != 1 || publication() != promoted || jobCount() != jobsBeforeReplay {
		t.Fatalf("promotion replay repeated scoring or publication: %v", err)
	}
	if err := db.NewRaw(`SELECT e.admitted AND NOT e.pinned AND e.provider_release_id=? AND b.method='automatic'
		AND t.method='automatic' AND t.provider_track_id=? AND p.generation=?
		AND d.generation=q.requested_generation AND d.generation>? AND q.requested_generation>q.reconciled_generation
		AND s.delivery_id IS NULL AND s.pending_local_editions='{}'
		AND NOT EXISTS (SELECT FROM provider_local_track WHERE binding_release_id=?)
		FROM metadata_edition e JOIN provider_local_release b ON b.local_release_id=e.release_id AND b.provider_release_id=e.provider_release_id
		JOIN release_track r ON r.release_id=e.release_id JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.binding_release_id=b.provider_release_id
		JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=r.id AND m.provider_track_id=t.provider_track_id
		JOIN track_publication p ON p.position_id=r.id JOIN publication_reconciliation_request q ON q.position_id=p.position_id AND q.output_epoch=p.epoch
		JOIN publication_reconciliation_dirty_scope d ON d.position_id=q.position_id AND d.output_epoch=q.output_epoch AND d.scope=?
		JOIN catalog_search_schedule s ON s.release_id=e.release_id AND s.code='local'
		WHERE e.release_id=? AND e.position_id IS NULL AND r.id=? AND p.epoch=?`,
		preferred, preferredTrack, base.guard.CandidateGeneration, previous, second, localReviewScope, f.release, f.position, base.guard.Epoch).
		Scan(ctx, &linked); err != nil || !linked {
		t.Fatalf("Local replacement did not promote and queue CURRENT: %v", err)
	}
	local = preferred
	exec(`UPDATE position_source_authority SET mode='manual' WHERE position_id=?`, f.position)

	// Reverse the catalogs, retaining the existing manual track correspondence.
	if err := f.repo.SetMetadataEdition(ctx, f.release, uuid.Nil, local); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM provider_local_release WHERE local_release_id=? AND provider_id=?`, f.release, f.source.ProviderID)
	source := AutomaticFallbackProviderSource{ID: f.source.ID, ProviderID: f.source.ProviderID, Endpoint: f.source.Endpoint, ConfigurationIdentity: f.source.ConfigurationIdentity}
	now = now.Add(720 * time.Hour)
	if err := f.cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, now); err != nil {
		t.Fatal(err)
	}
	job := latest("musicbrainz")
	album, err = f.cache.ReadPublishedSearch(ctx, job, now)
	if err != nil {
		t.Fatal(err)
	}
	checkPublishedDelivery(t, db, client, job, album, now, source.Endpoint)
	now = now.Add(15 * time.Minute)
	if err := f.cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, now); err != nil {
		t.Fatal(err)
	}
	failedDelivery := job.DeliveryID
	job = latest("musicbrainz")
	album, err = f.cache.ReadPublishedSearch(ctx, job, now)
	if err != nil || job.DeliveryID == failedDelivery {
		t.Fatalf("independent search after failed reservation: %v", err)
	}
	keys := []string{f.releaseKey}
	lookups := []string{"release-lookup:" + f.releaseKey}
	snapshot, err := f.cache.GetMusicBrainzMatchingSnapshot(ctx, source.Endpoint, source.ConfigurationIdentity, keys, lookups)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := MatchingLocalRecheckProviderRevision(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	stage := MatchingProviderLayoutEvidence{
		SchemaVersion: MatchingProviderLayoutEvidenceVersion, ProviderID: source.ProviderID, ProviderSourceID: source.ID,
		Namespace: f.source.Namespace, ConfigurationIdentity: source.ConfigurationIdentity, Endpoint: source.Endpoint,
		ReleaseKeys: keys, HydrationKeys: lookups, AcceptedProjectionRevision: revision,
	}
	if len(snapshot.Releases) != 1 || len(snapshot.Releases[0].Tracks) != 1 {
		t.Fatal("expected a complete MusicBrainz edition with one accepted track")
	}
	mbTrack := snapshot.Releases[0].Tracks[0].ID
	proposal := PublishedSearchResult{
		Target: mb, Evidence: []MatchingProviderLayoutEvidence{stage},
		Pairs: []MatchingLayoutDecisionAssignment{{FileMemberID: album.Positions[f.position], ProviderTrackID: mbTrack}},
	}
	before = publication()
	exec(`UPDATE app_setting SET setting_value='changed' WHERE setting_name='musicbrainz_config_identity'`)
	if err := f.cache.CompletePublishedSearch(ctx, job, now, album, proposal); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("changed MusicBrainz source = %v", err)
	}
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, source.ConfigurationIdentity)
	proposal.Evidence[0].AcceptedProjectionRevision = "0000000000000000000000000000000000000000000000000000000000000000"
	if err := f.cache.CompletePublishedSearch(ctx, job, now, album, proposal); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("changed MusicBrainz projection = %v", err)
	}
	proposal.Evidence[0] = stage
	completed := false
	if !t.Run("post-score River NOWAIT and recovery", func(t *testing.T) {
		input := album
		input.Snapshot = snapshot
		checkPublishedScoreRecovery(t, f, client, job, input, now, proposal, run)
		completed = true
	}) {
		return
	}
	if !completed { // Another subtest was selected by name.
		if err := f.cache.CompletePublishedSearch(ctx, job, now, album, proposal); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.NewRaw(`SELECT t.method='manual' AND b.method='automatic' FROM provider_local_track t
		JOIN provider_local_release b ON b.provider_id=t.provider_id AND b.provider_release_id=t.binding_release_id
		WHERE t.provider_track_id=? AND b.local_release_id=?`, mbTrack, f.release).Scan(ctx, &linked); err != nil || !linked || publication() != before {
		t.Fatalf("retained manual track and pinned Local = %v, %v", linked, err)
	}

	// Next interval, neither correspondence exists. The same accepted
	// projection must not authorize insertion with stale canonical evidence.
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, source.ProviderID, mbTrack)
	exec(`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, source.ProviderID, mb)
	// Only the first CURRENT has a match. The SQL write must leave the
	// other position unbound and preserve both manual source choices.
	unmatched, localTrack, generation := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO local_track(id,title) VALUES (?,'Unmatched')`, localTrack)
	testpostgres.SeedCatalogRevisions(t, db)
	if err := writeReleasePositionForTest(ctx, db, `INSERT INTO release_track(id,release_id,track_id,medium,position)
		SELECT ?,release_id,?,medium,position+1 FROM release_track WHERE id=?`, unmatched, localTrack, f.position); err != nil {
		t.Fatal(err)
	}
	const unmatchedFresh = `SELECT EXISTS (SELECT FROM metadata_edition_fresh WHERE position_id=?)`
	var fresh bool
	if err := db.NewRaw(unmatchedFresh, unmatched).Scan(ctx, &fresh); err != nil || !fresh {
		t.Fatalf("unmatched position fresh before FIRST = %v, %v", fresh, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := admitMetadataEdition(ctx, tx, f.release, unmatched, local, uuid.Nil); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,
			position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
			SELECT source_sha256,id,?,?,?,'unmatched.flac','{}','{}','{}','{}',1,? FROM fixture_probe`,
			unmatched, base.guard.Epoch, generation, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(unmatchedFresh, unmatched).Scan(ctx, &fresh); err != nil || fresh {
		t.Fatalf("unmatched position fresh after FIRST = %v, %v", fresh, err)
	}
	exec(`INSERT INTO media_metadata_result(id,winning_result_id,source_sha256,observed_tags,provenance,observed_at)
		SELECT ?,?,source_sha256,'{"TITLE":["Unmatched"]}','{}',? FROM track_publication WHERE position_id=?`,
		uuid.New(), uuid.New(), now, unmatched)
	seedLocalNoopAuthority(t, ctx, db, base.guard.Epoch, unmatched, generation)
	now = now.Add(720 * time.Hour)
	if err := f.cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, now); err != nil {
		t.Fatal(err)
	}
	job = latest("musicbrainz")
	album, err = f.cache.ReadPublishedSearch(ctx, job, now)
	if err != nil || len(album.Positions) != 2 || album.Generations[unmatched] != generation ||
		album.Positions[f.position] != proposal.Pairs[0].FileMemberID {
		t.Fatalf("partial search CURRENT = %v, %v", album.Generations, err)
	}
	canonical, err := f.cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, source.ConfigurationIdentity, keys, lookups)
	if err != nil {
		t.Fatal(err)
	}
	stage.AcceptedProjectionRevision, err = MatchingLocalRecheckProviderRevision(canonical)
	if err != nil {
		t.Fatal(err)
	}
	deps := canonical.CanonicalDependencies
	if deps == nil {
		t.Fatal("missing canonical dependencies")
	}
	var releaseRef *MatchingCanonicalEntityRef
	for i := range deps.Entities {
		if deps.Entities[i].Kind == "release" && deps.Entities[i].MBID == f.releaseKey {
			releaseRef = &deps.Entities[i]
		}
	}
	if releaseRef == nil || releaseRef.ContentRevision <= 0 {
		t.Fatal("missing canonical release revision")
	}
	stage.CanonicalScoringDependencies = deps
	proposal.Evidence[0] = stage
	var searchFailure string
	if !t.Run("committed miss and failed score survive new reservations", func(t *testing.T) {
		// Each trial crosses a real schedule commit. A failed trial retires
		// its reservation, so only a new interval can exercise its guard.
		input := album
		input.Snapshot = canonical
		evidence := PublishedSearchResult{Evidence: proposal.Evidence}
		for _, outcome := range []string{"miss", "failed"} {
			calls := 0
			for i := range 2 {
				checkPublishedSavedScore(t, f, client, job, input, now, evidence, outcome, i != 0, &calls)
				if calls != 1 {
					t.Fatalf("%s scored %d times", outcome, calls)
				}
				if outcome == "failed" {
					inputs, err := editionInputs(job, input, outcome)
					if err != nil {
						t.Fatal(err)
					}
					failure := "failed:" + inputs
					if i != 0 && searchFailure != failure {
						t.Fatal("failure replay changed the score key")
					}
					searchFailure = failure
				}
				previous := job.DeliveryID
				now = now.Add(720 * time.Hour)
				if err := f.cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, now); err != nil {
					t.Fatal(err)
				}
				job = latest("musicbrainz")
				if job.DeliveryID == previous {
					t.Fatal("expected a fresh reservation")
				}
			}
		}
	}) {
		return
	}
	before = publication()
	jobs := jobCount()
	releaseRef.ContentRevision++
	if err := f.cache.CompletePublishedSearch(ctx, job, now, album, proposal); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("stale canonical dependency = %v", err)
	}
	releaseRef.ContentRevision--
	if err := f.cache.CompletePublishedSearch(ctx, job, now, album, proposal); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT t.method='automatic' AND b.method='automatic' FROM provider_local_track t
		JOIN provider_local_release b ON b.provider_id=t.provider_id AND b.provider_release_id=t.binding_release_id
		JOIN release_track r ON r.release_id=b.local_release_id AND r.track_id=t.local_track_id
		WHERE t.provider_id=? AND t.provider_track_id=? AND b.provider_release_id=? AND r.id=?
		AND NOT EXISTS (SELECT FROM provider_local_track WHERE local_track_id=?)
		AND EXISTS (SELECT FROM metadata_edition WHERE release_id=r.release_id AND position_id IS NULL
			AND pinned AND provider_release_id=?)`,
		source.ProviderID, mbTrack, mb, f.position, localTrack, local).Scan(ctx, &linked); err != nil || !linked {
		t.Fatalf("expected only the matched MusicBrainz track binding with pinned Local = %v, %v", linked, err)
	}
	if publication() != before || jobCount() != jobs {
		t.Fatal("partial binding changed CURRENT, pinned Local, source choices or publication work")
	}
	checkPublishedEditionPairs(t, f, &source, now, proposal, latest, publication, nil)
	checkPublishedArtistLists(t, f, source, now, proposal, publication, searchFailure)
}

// Reuse the accepted projection and pinned Local from the interval test.
// No new provider request, search job or publication is required here.
func checkPublishedArtistLists(t *testing.T, f pendingGraphFixture, source AutomaticFallbackProviderSource, now time.Time, proposal PublishedSearchResult, publication func() string, searchFailure string) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND binding_release_id=?`, source.ProviderID, proposal.Target)
	exec(`DELETE FROM provider_local_release WHERE local_release_id=? AND provider_id=?`, f.release, source.ProviderID)
	graph := pendingGraphAuthorityGraph(t)
	artist := graph.Artists[0]
	exec(testpostgres.BindingSQL("artist", `SELECT ?,?,artist_id,'manual',NULL FROM release_artist WHERE release_id=? AND position=0`),
		source.ProviderID, artist.ID, f.release)
	before := publication()
	needs := func(want bool) {
		t.Helper()
		got, err := f.cache.NeedsInitialDiscography(ctx, source.ID, source.ConfigurationIdentity, artist.ProviderKey, now)
		if err != nil || got != want {
			t.Fatalf("initial discography needed = %v, %v, want %v", got, err, want)
		}
	}
	needs(true)
	due, err := f.repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, 24*time.Hour, now, 32)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, item := range due {
		if item.Kind == "artist_discography" && item.MBID == artist.ProviderKey {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("missing list admitted %d times", found)
	}
	cacheKey := "artist-discography:" + artist.ProviderKey
	op := &Operation{ID: uuid.New(), Kind: "provider_artist_release_browse", State: "queued", Stage: "queued",
		ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &cacheKey,
		InputSnapshot: json.RawMessage(`{"schema_version":1,"ttl_refresh":true,"discography":true,"limit":100,"mbid":"` + artist.ProviderKey + `"}`)}
	enqueue := new(libraryProviderRefreshInserter)
	for _, want := range []string{MusicBrainzTTLAdmitted, MusicBrainzTTLReused} {
		admission, err := f.repo.AdmitMusicBrainzTTL(ctx, op, enqueue, libraryProviderRefreshArgs{OperationID: op.ID}, 24*time.Hour, now, 4)
		if err != nil || admission.Status != want || admission.Operation == nil || admission.Operation.ID != op.ID {
			t.Fatalf("initial list admission = %+v, %v, want %s", admission, err, want)
		}
	}
	seedList := func(key, release string) {
		t.Helper()
		exec(`INSERT INTO provider_artist_discography
			(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
			VALUES (?,?,?,?,1,?,jsonb_build_array(?::text),jsonb_build_array(jsonb_build_object('release_id',?::text)),1,?)`,
			source.ID, source.ProviderID, source.ConfigurationIdentity, key, now, release, release, now)
	}
	seedList(artist.ProviderKey, f.releaseKey)
	needs(false)
	// Synthetic scorer uses captures and threshold. Production trial projection
	// and both admission callbacks are covered in TestComparePublishedEditions.
	admit := func(album PublishedAlbum) error {
		capture, err := matchingLocalRecheckCaptureDigest(album.Captures)
		if err != nil {
			return err
		}
		return album.AdmitEdition(capture + strconv.FormatFloat(album.Threshold, 'g', -1, 64))
	}
	calls := 0
	score := func(_ context.Context, code string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := admit(album); err != nil {
			return PublishedSearchResult{}, err
		}
		calls++
		if code != "musicbrainz" || album.CurrentKey != "" || album.Snapshot.CanonicalDependencies == nil ||
			len(album.Snapshot.Releases) != 1 || album.Snapshot.Releases[0].ID != proposal.Target {
			t.Fatal("expected only the accepted MusicBrainz candidate")
		}
		if calls == 1 {
			return PublishedSearchResult{}, nil
		}
		return proposal, nil
	}
	initial := func(wantCalls, wantArtists int) {
		t.Helper()
		if err := f.cache.ReviewInitialArtist(ctx, source, now, score); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.NewRaw(`SELECT cardinality(reviewed_artist_keys) FROM catalog_search_schedule
			WHERE release_id=? AND code='musicbrainz'`, f.release).Scan(ctx, &n); err != nil || n != wantArtists || calls != wantCalls {
			t.Fatalf("artists=%d, calls=%d, err=%v", n, calls, err)
		}
	}
	initial(0, 0) // Release alone cannot substitute for the Recording.
	seedPublishedRecording(t, f)
	var accepted ProviderMatchingSnapshot
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		accepted, err = readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{f.releaseKey}, nil, true, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	checkSecondaryAttempts(t, f, PublishedSearchArgs{Code: "musicbrainz", SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}, accepted.Releases[0])
	// Expire the transaction's caller inside the admitted scorer, then
	// repeat discovery through a new repository over the same database.
	timeout, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	err = f.cache.ReviewInitialArtist(timeout, source, now, func(ctx context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := admit(album); err != nil {
			return PublishedSearchResult{}, err
		}
		<-ctx.Done()
		return PublishedSearchResult{}, ctx.Err()
	})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrEditionScoreBlocked) {
		t.Fatalf("persist timed out review: %v", err)
	}
	if err := NewProviderCacheRepository(db).ReviewInitialArtist(ctx, source, now.Add(time.Hour), score); err != nil {
		t.Fatal(err)
	}
	initial(0, 0)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.78')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=excluded.setting_value`)
	initial(1, 1)
	initial(1, 1)

	bindGuest := func(key string, position int) {
		t.Helper()
		guest, local := uuid.New(), uuid.New()
		exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Guest')`, guest, source.ProviderID, key)
		exec(`INSERT INTO local_artist(id,name) VALUES (?,'Guest')`, local)
		exec(`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,?,?)`, f.release, position, local)
		exec(testpostgres.ManualBindingSQL("artist", 1), source.ProviderID, guest, local)
	}
	addEdition := func(key, release string) {
		t.Helper()
		exec(`UPDATE provider_artist_discography SET release_count=release_count+1,
			release_hints=release_hints || jsonb_build_array(jsonb_build_object('release_id',?::text)),
			release_mbids=release_mbids || jsonb_build_array(?::text),
			pending_release_mbids=jsonb_build_array(?::text),content_revision=content_revision+1
			WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`,
			release, release, release, source.ID, source.ConfigurationIdentity, key)
	}

	// A second artist joins after its empty list has already been accepted.
	key := uuid.NewString()
	exec(`INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,0,?,'[]','[]',1,?)`, source.ID, source.ProviderID, source.ConfigurationIdentity, key, now, now)
	bindGuest(key, 1)
	initial(1, 2)

	// Share the accepted Recording across editions with distinct release tracks.
	edition := func() ProviderRelease {
		t.Helper()
		g := publicationProviderGraphForKeys(uuid.NewString(), artist.ProviderKey, graph.Tracks[0].RecordingProviderKey, uuid.NewString())
		g.Artists[0] = ProviderArtist{ID: artist.ID, ProviderKey: artist.ProviderKey}
		g.Entities = g.Entities[:1]
		e := &g.Entities[0]
		fields, _ := matchingRawObject(e.Fields)
		raw, _ := matchingRawObject(e.RawSource)
		fields["id"], fields["media"] = raw["id"], raw["media"]
		ticket, err := f.cache.BeginRefresh(ctx, source.ID, "release-lookup:"+e.ProviderKey, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		e.Fields, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		e.FieldEvidence["media"], e.FieldEvidence["normalized_artist_credits"] = e.FieldEvidence["normalized_tracks"], e.FieldEvidence["artist-credit"]
		if err := f.cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: now, Payload: e.RawSource, Graph: g}); err != nil {
			t.Fatal(err)
		}
		return g.Releases[0]
	}

	// The binding arrives with B already pending. A wins the full comparison
	// without covering the album. Comparing B alone would create a binding.
	late, a := uuid.NewString(), edition()
	// While the guest is detached the list advances and is acknowledged.
	// Recreating the same binding must restore just its initial review.
	var guest, localGuest uuid.UUID
	if err := db.NewRaw(`SELECT provider_artist_id,local_artist_id FROM provider_local_artist
		WHERE provider_id=? AND binding_provider_key=?`, source.ProviderID, key).Scan(ctx, &guest, &localGuest); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, source.ProviderID, guest)
	addEdition(key, a.ProviderKey)
	detached, err := f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || detached == nil || detached.ListMBID != key {
		t.Fatalf("detached list = %+v, %v", detached, err)
	}
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *detached, score); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertMatchingBinding(ctx, tx, "artist", source.ProviderID, guest, localGuest, "manual", nil)
	}); err != nil {
		t.Fatal(err)
	}
	rebound := 0
	for range 2 {
		if err := f.cache.ReviewInitialArtist(ctx, source, now, func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
			if err := admit(album); err != nil {
				return PublishedSearchResult{}, err
			}
			rebound++
			if rows := album.Snapshot.Releases; len(rows) != 1 || rows[0].ID != a.ID {
				t.Fatalf("rebound guest candidates = %+v", rows)
			}
			return PublishedSearchResult{}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if rebound != 1 {
		t.Fatalf("rebound comparisons = %d", rebound)
	}
	seedList(late, a.ProviderKey)
	addEdition(late, f.releaseKey)
	bindGuest(late, 2)
	initial(1, 2)
	full, single := 0, 0
	var c ProviderRelease
	compare := func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := admit(album); err != nil {
			return PublishedSearchResult{}, err
		}
		r := album.Snapshot.Releases
		switch {
		case len(r) == 2 && ((r[0].ID == a.ID && r[1].ID == proposal.Target) || (r[1].ID == a.ID && r[0].ID == proposal.Target)):
			full++
			return PublishedSearchResult{Target: a.ID}, nil
		case len(r) == 1 && r[0].ID == proposal.Target:
			t.Error("scored B separately from A")
			return proposal, nil
		case len(r) == 1 && r[0].ID == c.ID:
			single++
			return PublishedSearchResult{Target: c.ID, Pairs: []MatchingLayoutDecisionAssignment{{
				FileMemberID: album.Positions[f.position], ProviderTrackID: r[0].Tracks[0].ID,
			}}}, nil
		default:
			t.Fatalf("unexpected late artist candidates: %+v", r)
			return PublishedSearchResult{}, nil
		}
	}
	ack := func(revision int64, pending string) error {
		t.Helper()
		delta, err := f.cache.ReadyEditionDelta(ctx, source, now)
		if err != nil || delta == nil || delta.ListMBID != late || delta.Revision != revision || len(delta.Keys) != 1 || delta.Keys[0] != pending {
			t.Fatalf("late artist delta = %+v, %v", delta, err)
		}
		return f.cache.AcknowledgeEditionDelta(ctx, source, *delta, compare)
	}
	checkLate := func(reviewed bool, wantFull, wantSingle int) {
		t.Helper()
		var ok bool
		err := db.NewRaw(`SELECT (?::text=ANY(s.reviewed_artist_keys))=?
			AND d.pending_release_mbids=CASE WHEN ? THEN '[]'::jsonb ELSE jsonb_build_array(?::text) END
			AND NOT EXISTS (SELECT FROM provider_local_release WHERE local_release_id=s.release_id AND provider_id=d.provider_id)
			FROM provider_artist_discography d JOIN catalog_search_schedule s ON s.source_id=d.provider_source_id
				AND s.configuration_identity=d.configuration_identity
			WHERE d.provider_source_id=? AND d.configuration_identity=? AND d.artist_mbid=? AND s.release_id=? AND s.code='musicbrainz'`,
			late, reviewed, reviewed, f.releaseKey, source.ID, source.ConfigurationIdentity, late, f.release).Scan(ctx, &ok)
		if err != nil || !ok || full != wantFull || single != wantSingle || publication() != before {
			t.Fatalf("late artist reviewed=%v: state=%v full=%d single=%d err=%v", reviewed, ok, full, single, err)
		}
	}
	// Fail the final write after rememberArtist, so its mark must roll back too.
	exec(`ALTER TABLE provider_artist_discography ADD CONSTRAINT block_ack CHECK (artist_mbid<>? OR pending_release_mbids<>'[]')`, late)
	assertTrackEditionSQLState(t, ack(2, f.releaseKey), "23514")
	exec(`ALTER TABLE provider_artist_discography DROP CONSTRAINT block_ack`)
	checkLate(false, 1, 0)
	if err := ack(2, f.releaseKey); err != nil {
		t.Fatal(err)
	}
	checkLate(true, 1, 0)
	initial(1, 3)
	c = edition()
	// A proven owner is a settled exclusion, not a transient lock conflict.
	owner := uuid.New()
	claim := bindingidentity.InsertProvisionedSQL("release", "VALUES (?,?,?,'manual',NULL)", "")
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := insertLocalCatalogOwner(ctx, tx, "local_release", owner, `INSERT INTO local_release(id,title) VALUES (?,'Other album')`, owner); err != nil {
			return err
		}
		if err := bindingidentity.ProvisionEntity(ctx, tx, "release", source.ProviderID, c.ID); err != nil {
			return err
		}
		_, err := writeCatalogBinding(ctx, tx, "release", claim, source.ProviderID, c.ID, owner)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	addEdition(late, c.ProviderKey)
	occupiedDelta, err := f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || occupiedDelta == nil || occupiedDelta.ListMBID != late {
		t.Fatalf("occupied edition delta = %+v, %v", occupiedDelta, err)
	}
	misses, err := f.cache.reviewArtistDelta(ctx, source, *occupiedDelta, compare)
	if err != nil || len(misses) != 1 {
		t.Fatalf("occupied edition misses = %+v, %v", misses, err)
	}
	if err := writeCatalogEdgesForTest(ctx, db, bindingEdgeMutation("release"),
		`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, source.ProviderID, c.ID); err != nil {
		t.Fatal(err)
	}
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return misses.confirm(ctx, tx, source, *occupiedDelta)
	})
	if !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("accepted expired ownership: %v", err)
	}
	if err := writeCatalogEdgesForTest(ctx, db, bindingEdgeMutation("release"), claim, source.ProviderID, c.ID, owner); err != nil {
		t.Fatal(err)
	}
	if err := ack(3, c.ProviderKey); err != nil {
		t.Fatal(err)
	}
	checkLate(true, 1, 1)

	addEdition(key, f.releaseKey)
	initial(1, 3)
	delta, err := f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || delta.ListMBID != key || len(delta.incumbentInputs) != 0 {
		t.Fatalf("artist delta = %+v, %v", delta, err)
	}
	exec(`UPDATE provider_artist_discography SET content_revision=4
		WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`, source.ID, source.ConfigurationIdentity, key)
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); err != nil || calls != 1 {
		t.Fatalf("obsolete artist revision = %v, calls=%d", err, calls)
	}
	delta, err = f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || delta.Revision != 4 {
		t.Fatalf("lost current artist delta = %+v, %v", delta, err)
	}
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := db.NewRaw(`SELECT pending_release_mbids='[]' AND EXISTS (SELECT FROM provider_local_release
		WHERE provider_release_id=? AND local_release_id=?) FROM provider_artist_discography
		WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`,
		proposal.Target, f.release, source.ID, source.ConfigurationIdentity, key).Scan(ctx, &linked); err != nil || !linked || calls != 2 || publication() != before {
		t.Fatalf("artist addition changed CURRENT or missed ACK: linked=%v calls=%d err=%v", linked, calls, err)
	}

	// A ready list alone is not proof of comparison for an occupied catalog.
	addEdition(key, c.ProviderKey)
	checkCandidates := func(album PublishedAlbum, incumbent, candidate string) {
		t.Helper()
		r := album.Snapshot.Releases
		if _, ok := album.Positions[f.position]; !ok || album.CurrentKey != incumbent || len(r) != 2 ||
			!((r[0].ProviderKey == incumbent && r[1].ProviderKey == candidate) || (r[1].ProviderKey == incumbent && r[0].ProviderKey == candidate)) {
			t.Fatalf("expected only %s and %s for %s, got %+v", incumbent, candidate, f.release, album)
		}
	}
	pendingGuest := uuid.NewString()
	// The optional search subtest commits one independent failure on this
	// schedule. Preserve it and the exact five other markers across artist ACK.
	readFailures := func(afterACK bool) []string {
		t.Helper()
		var raw string
		var retired bool
		if err := db.NewRaw(`SELECT (SELECT jsonb_agg(k ORDER BY k) FROM jsonb_object_keys(edition_score_outcomes) k
			WHERE starts_with(k,'failed:'))::text, NOT jsonb_exists(edition_score_outcomes,?)
			FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'`,
			"artist:"+key, f.release).Scan(ctx, &raw, &retired); err != nil {
			t.Fatal(err)
		}
		if afterACK && !retired {
			t.Fatal("ACK did not retire the pending artist winner")
		}
		var keys []string
		if err := json.Unmarshal([]byte(raw), &keys); err != nil {
			t.Fatal(err)
		}
		if searchFailure != "" {
			index := slices.Index(keys, searchFailure)
			if index < 0 {
				t.Fatal("missing saved search failure")
			}
			keys = slices.Delete(keys, index, index+1)
		}
		if len(keys) != 5 {
			t.Fatalf("artist and secondary failure markers = %d, want 5", len(keys))
		}
		return keys
	}
	var beforeACK []string
	compareSecondary := func(list string) {
		t.Helper()
		delta, err := f.cache.ReadyEditionDelta(ctx, source, now)
		if err != nil || delta == nil || delta.ListMBID != list || !slices.Equal(delta.Keys, []string{c.ProviderKey}) ||
			len(delta.incumbentInputs) != 1 || delta.incumbentInputs[0].ReleaseID != f.release {
			t.Fatalf("secondary delta = %+v, %v", delta, err)
		}
		if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("unscored secondary edition acknowledged: %v", err)
		}
		if list == key {
			// Force both writer-first orders after the serializable snapshot
			// exists. Neither a live writer nor a newer committed row can
			// let this delivery enter the scorer.
			const touch = `UPDATE catalog_search_schedule SET retry_after=retry_after WHERE release_id=? AND code=?`
			apply := NewSetupManagerRepository(db).ApplyPublishedEditions
			for _, state := range []string{"55P03", "40001"} {
				err = apply(ctx, source.ID, source.ConfigurationIdentity, delta,
					func(ctx context.Context, album PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error) {
						blocked := func() error {
							err := admit(album)
							assertTrackEditionSQLState(t, err, state)
							return err
						}
						if state == "40001" {
							exec(touch, f.release, "musicbrainz")
							return uuid.Nil, nil, blocked()
						}
						err := db.RunInTx(ctx, nil, func(ctx context.Context, writer bun.Tx) error {
							if _, err := writer.ExecContext(ctx, touch, f.release, "musicbrainz"); err != nil {
								return err
							}
							return blocked()
						})
						return uuid.Nil, nil, err
					})
				assertTrackEditionSQLState(t, err, state)
			}
			interrupted, interrupt := context.WithCancel(ctx)
			defer interrupt()
			err = apply(interrupted, source.ID, source.ConfigurationIdentity, delta,
				func(_ context.Context, album PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error) {
					if err := admit(album); err != nil {
						return uuid.Nil, nil, err
					}
					interrupt()
					return uuid.Nil, nil, ErrEditionInterrupted
				})
			if !errors.Is(err, ErrEditionInterrupted) || errors.Is(err, ErrEditionScoreBlocked) {
				t.Fatalf("interrupted comparison = %v", err)
			}

			failed := 0
			for i := range 2 {
				retry, err := NewProviderCacheRepository(db).ReadyEditionDelta(ctx, source, now)
				if err != nil || retry == nil || retry.ListMBID != key {
					t.Fatalf("failed comparison lost pending list: %+v, %v", retry, err)
				}
				scoring, stop := context.WithCancel(ctx)
				err = NewSetupManagerRepository(db).ApplyPublishedEditions(scoring, source.ID, source.ConfigurationIdentity, retry,
					func(_ context.Context, album PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error) {
						if err := admit(album); err != nil {
							return uuid.Nil, nil, err
						}
						failed++
						// Scorer first. A different row stays writable, but the
						// same row cannot advance between admission and failure.
						writerErr := db.RunInTx(ctx, nil, func(ctx context.Context, writer bun.Tx) error {
							return withMetadataCAS(ctx, writer, func() error {
								if err := writeCurrentMatchingRow(ctx, writer, "independent schedule", touch, f.release, "local"); err != nil {
									t.Fatalf("unrelated writer blocked: %v", err)
								}
								_, err := writer.ExecContext(ctx, touch, f.release, "musicbrainz")
								return err
							})
						})
						assertTrackEditionSQLState(t, writerErr, "55P03")
						stop()
						return uuid.Nil, nil, sql.ErrConnDone
					})
				stop()
				if !errors.Is(err, ErrEditionScoreBlocked) || failed != 1 || errors.Is(err, sql.ErrConnDone) != (i == 0) {
					t.Fatalf("secondary attempts=%d, err=%v", failed, err)
				}
			}
			// A different candidate set can fail independently. Neither
			// failure may evict the earlier timeout for this album.
			seedList(pendingGuest, a.ProviderKey)
			bindGuest(pendingGuest, 3)
			coincident, cancelParent := context.WithCancel(ctx)
			err = f.cache.ReviewInitialArtist(coincident, source, now, func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
				if err := admit(album); err != nil {
					return PublishedSearchResult{}, err
				}
				failed++
				cancelParent()
				return PublishedSearchResult{}, context.Canceled
			})
			cancelParent()
			if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrEditionScoreBlocked) || failed != 2 {
				t.Fatalf("independent artist attempts=%d, err=%v", failed, err)
			}
			beforeACK = readFailures(false)
			exec(`UPDATE app_setting SET setting_value='0.79' WHERE setting_name='matching_pair_threshold'`)
		}
		compare := func() {
			t.Helper()
			compared := false
			err := NewSetupManagerRepository(db).ApplyPublishedEditions(ctx, source.ID, source.ConfigurationIdentity, delta,
				func(_ context.Context, album PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error) {
					if err := admit(album); err != nil {
						return uuid.Nil, nil, err
					}
					if list == pendingGuest {
						var ids []uuid.UUID
						for _, row := range album.Snapshot.Releases {
							ids = append(ids, row.ID)
						}
						if album.CurrentKey != f.releaseKey || len(ids) != 3 || !slices.Contains(ids, proposal.Target) ||
							!slices.Contains(ids, a.ID) || !slices.Contains(ids, c.ID) {
							t.Fatalf("first secondary comparison missed the full list: %v", ids)
						}
					} else {
						checkCandidates(album, f.releaseKey, c.ProviderKey)
					}
					if compared {
						t.Fatal("duplicate secondary comparison")
					}
					compared = true
					return c.ID, nil, nil
				})
			if err != nil || !compared {
				t.Fatalf("secondary compared=%v, err=%v", compared, err)
			}
		}
		compare()
		if saved := delta.secondary[f.release]; len(saved.Snapshot.Releases) != 0 || saved.Snapshot.CanonicalDependencies == nil {
			t.Fatal("secondary ACK must retain dependencies without release graphs")
		}
		// Neither change alters the CURRENT generation or list revision.
		if delta.Kind == "artist" {
			exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.81')
				ON CONFLICT (setting_name) DO UPDATE SET setting_value=CASE WHEN app_setting.setting_value='0.81'
					THEN '0.82' ELSE excluded.setting_value END`)
		} else {
			exec(`UPDATE media_metadata_result SET observed_tags='{"TITLE":["New analysis"]}'
				WHERE source_sha256=(SELECT source_sha256 FROM track_publication WHERE position_id=?)`, f.position)
		}
		if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("%s ACK accepted stale scoring inputs: %v", delta.Kind, err)
		}
		compare()
		if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); err != nil || publication() != before {
			t.Fatalf("secondary ACK changed CURRENT or failed: %v", err)
		}
	}
	compareSecondary(key)
	if !slices.Equal(beforeACK, readFailures(true)) {
		t.Fatal("artist ACK changed the saved failure keys")
	}
	addEdition(pendingGuest, c.ProviderKey)
	compareSecondary(pendingGuest)
	initial(2, 4)

	// ACK of the incumbent alone must leave the older cached edition for
	// the initial review. Manual ownership defers that review without a mark.
	cachedGuest := uuid.NewString()
	seedList(cachedGuest, a.ProviderKey)
	addEdition(cachedGuest, f.releaseKey)
	bindGuest(cachedGuest, 4)
	delta, err = f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || delta.ListMBID != cachedGuest || len(delta.incumbentInputs) != 0 {
		t.Fatalf("incumbent-only delta = %+v, %v", delta, err)
	}
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_local_release SET method='manual',decision_origin=NULL WHERE provider_release_id=?`, proposal.Target)
	initial(2, 4)
	exec(`UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_release_id=?`, proposal.Target)
	compared := false
	if err := f.cache.ReviewInitialArtist(ctx, source, now, func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := admit(album); err != nil {
			return PublishedSearchResult{}, err
		}
		checkCandidates(album, f.releaseKey, a.ProviderKey)
		compared = true
		return PublishedSearchResult{Target: a.ID}, nil
	}); err != nil || !compared {
		t.Fatalf("cached secondary compared=%v, err=%v", compared, err)
	}
	initial(2, 5)

	// A successful first insertion must not trigger a second review as secondary.
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND binding_release_id=?`, source.ProviderID, proposal.Target)
	exec(`DELETE FROM provider_local_release WHERE local_release_id=? AND provider_id=?`, f.release, source.ProviderID)
	firstGuest := uuid.NewString()
	seedList(firstGuest, f.releaseKey)
	bindGuest(firstGuest, 5)
	initial(3, 6)
	initial(3, 6)

	compilation := func(release string) string {
		t.Helper()
		group := uuid.NewString()
		exec(`UPDATE provider_source_entity SET fields=fields || jsonb_build_object('release-group',
			jsonb_build_object('id',?::text,'secondary-types',jsonb_build_array('Compilation'))),
			field_evidence=field_evidence || '{"release-group":{}}',content_revision=content_revision+1
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, group, source.ID, release)
		return group
	}
	group := compilation(f.releaseKey)
	client := new(libraryProviderRefreshInserter)
	if err := f.cache.EnqueueDueGroups(ctx, client, source.ID, source.ConfigurationIdentity, now, now.Add(-24*time.Hour)); err != nil || client.jobID == 0 {
		t.Fatalf("compilation admission = %d, %v", client.jobID, err)
	}
	args := MusicBrainzGroupArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, GroupMBID: group}
	saveGroup := func(keys ...string) {
		t.Helper()
		previous, due, err := f.cache.GroupDue(ctx, args, now.Add(-24*time.Hour))
		if err != nil || !due || (len(keys) > 1 && !previous.Equal(now.Add(-24*time.Hour))) {
			t.Fatalf("compilation due = %v, last accepted = %v, %v", due, previous, err)
		}
		slices.Sort(keys)
		if err := f.cache.SaveGroupList(ctx, args, previous, now, keys); err != nil {
			t.Fatal(err)
		}
		now = now.Add(24 * time.Hour)
	}
	// C already belongs to another album. It must arrive after the initial list.
	saveGroup(f.releaseKey)
	exec(`UPDATE river_job SET state='completed',finalized_at=? WHERE id=?`, now, client.jobID)
	// A second published compilation must stay outside the comparison.
	unrelated, otherAlbum, otherPosition := edition(), uuid.New(), uuid.New()
	compilation(unrelated.ProviderKey)
	exec(`INSERT INTO local_release(id,title) VALUES (?,'Other compilation')`, otherAlbum)
	exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,1)`, otherAlbum)
	exec(testpostgres.ManualBindingSQL("release", 1), source.ProviderID, unrelated.ID, otherAlbum)
	exec(`WITH track AS (INSERT INTO local_track(id) VALUES (gen_random_uuid()) RETURNING id)
		INSERT INTO release_track(id,release_id,track_id,medium,position) SELECT ?,?,id,1,1 FROM track`, otherPosition, otherAlbum)
	seedBindingReconciliationCurrent(t, f.repo, f.f.guard.Epoch, otherPosition, uuid.New())
	if err := f.repo.SetMetadataEdition(ctx, otherAlbum, uuid.Nil, unrelated.ID, source.ProviderID); err != nil {
		t.Fatal(err)
	}
	saveGroup(f.releaseKey, c.ProviderKey)
	compareSecondary(group)
	saveGroup(f.releaseKey, c.ProviderKey)
	if next, err := f.cache.ReadyEditionDelta(ctx, source, now); err != nil || next != nil {
		t.Fatalf("unchanged compilation produced another delta: %+v, %v", next, err)
	}

	// Reuse both CURRENT rows for a synthetic shared list. Only the
	// per-album transaction boundary and durable replay require PostgreSQL.
	sharedList := MusicBrainzEditionDelta{Kind: "artist", ListMBID: uuid.NewString(), Keys: []string{f.releaseKey}}
	missCalls, failureCalls := 0, 0
	for pass, order := range [][]uuid.UUID{{f.release, otherAlbum}, {otherAlbum, f.release}} {
		var visited []uuid.UUID
		err := processPublishedAlbums(ctx, order, func(id uuid.UUID) error {
			return runEditionTx(ctx, db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
				position := f.position
				if id == otherAlbum {
					position = otherPosition
				}
				album := PublishedAlbum{Snapshot: accepted, Positions: map[uuid.UUID]domain.MediaVariantID{position: {1}}}
				args := PublishedSearchArgs{ReleaseID: id, Code: "musicbrainz", SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
				_, err := attempt.score(ctx, tx, args, sharedList, album, func(_ context.Context, _ string, input PublishedAlbum) (PublishedSearchResult, error) {
					visited = append(visited, id)
					if err := input.AdmitEdition("shared artist trial"); err != nil {
						return PublishedSearchResult{}, err
					}
					if id == otherAlbum {
						failureCalls++
						return PublishedSearchResult{}, sql.ErrConnDone
					}
					missCalls++
					return PublishedSearchResult{}, nil
				})
				return err
			})
		})
		if !errors.Is(err, ErrEditionScoreBlocked) || errors.Is(err, sql.ErrConnDone) != (pass == 0) ||
			!slices.Equal(visited, order) || missCalls != 1 || failureCalls != 1 {
			t.Fatalf("shared list pass %d: visited=%v misses=%d failures=%d err=%v", pass, visited, missCalls, failureCalls, err)
		}
	}

	// One CURRENT remains. The replacement now covers it and the new
	// binding is itself the only pending ID. ACK must use the new witness.
	exec(`DELETE FROM track_publication WHERE position_id IN
		(SELECT id FROM release_track WHERE release_id=? AND id<>?)`, f.release, f.position)
	if err := writeCatalogEdgesForTest(ctx, db, bindingEdgeMutation("release"),
		`DELETE FROM provider_local_release WHERE local_release_id=? AND provider_release_id=?`, owner, c.ID); err != nil {
		t.Fatal(err)
	}
	winnerCalls := 0
	applyWinner := func(delta *MusicBrainzEditionDelta, incumbent string, winner ProviderRelease) error {
		t.Helper()
		return NewSetupManagerRepository(db).ApplyPublishedEditions(ctx, source.ID, source.ConfigurationIdentity, delta,
			func(_ context.Context, album PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error) {
				if err := admit(album); err != nil {
					return uuid.Nil, nil, err
				}
				winnerCalls++
				checkCandidates(album, incumbent, winner.ProviderKey)
				for _, row := range album.Snapshot.Releases {
					if row.ID == winner.ID {
						return winner.ID, []MatchingLayoutDecisionAssignment{{
							FileMemberID: album.Positions[f.position], ProviderTrackID: row.Tracks[0].ID,
						}}, nil
					}
				}
				return uuid.Nil, nil, ErrIncomingMatchConflict
			})
	}
	// The last bound compilation card is replaced by A, which carries
	// no group information. Lose the entire delivery before ACK.
	saveGroup(f.releaseKey, c.ProviderKey, a.ProviderKey)
	before = publication()
	delta, err = f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || delta.ListMBID != group || !slices.Equal(delta.Keys, []string{a.ProviderKey}) ||
		len(delta.incumbentInputs) != 1 || delta.incumbentInputs[0].ReleaseID != f.release {
		t.Fatalf("group replacement delta = %+v, %v", delta, err)
	}
	if err := applyWinner(delta, f.releaseKey, a); err != nil || delta.secondary[f.release].CurrentKey != a.ProviderKey {
		t.Fatalf("group replacement failed: %v", err)
	}
	delta, err = f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || delta.ListMBID != group || !slices.Equal(delta.Keys, []string{a.ProviderKey}) || len(delta.incumbentInputs) != 0 {
		t.Fatalf("lost or repeated group replacement: %+v, %v", delta, err)
	}
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); err != nil || publication() != before {
		t.Fatalf("group replay changed CURRENT or failed: %v", err)
	}
	exec(`DELETE FROM track_publication WHERE position_id=?`, otherPosition)

	addEdition(artist.ProviderKey, c.ProviderKey)
	delta, err = f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || delta.ListMBID != artist.ProviderKey {
		t.Fatalf("replacement delta = %+v, %v", delta, err)
	}
	setReleaseID := func(key string) {
		t.Helper()
		exec(`UPDATE local_release SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
			metadata_revision=metadata_revision+1 WHERE id=?`,
			`{"version":1,"scope":"release","desired":{"release_mbid":{"state":"value","value":"`+key+`","authority":"manual","provenance":{"kind":"manual"}}}}`, f.release)
	}
	setReleaseID(a.ProviderKey)
	if err := applyWinner(delta, a.ProviderKey, c); err != nil || delta.secondary[f.release].CurrentKey != a.ProviderKey {
		t.Fatalf("ignored manual release MBID: %v", err)
	}
	setReleaseID(c.ProviderKey)
	exec(`UPDATE release_track SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
		metadata_revision=metadata_revision+1 WHERE id=?`,
		`{"version":1,"scope":"position","desired":{"release_track_mbid":{"state":"value","value":"`+uuid.NewString()+`","authority":"manual","provenance":{"kind":"manual"}}}}`, f.position)
	if err := applyWinner(delta, a.ProviderKey, c); err != nil || delta.secondary[f.release].CurrentKey != a.ProviderKey {
		t.Fatalf("ignored manual position MBID: %v", err)
	}
	exec(`UPDATE release_track SET metadata=metadata-'local_metadata',metadata_revision=metadata_revision+1 WHERE id=?`, f.position)
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("ACK accepted removed manual conflict: %v", err)
	}
	before = publication()
	err = applyWinner(delta, a.ProviderKey, c)
	if winnerCalls != 2 {
		t.Fatalf("manual permissions alone repeated the comparison: %d", winnerCalls)
	}
	if err != nil || len(delta.incumbentInputs) != 1 || delta.secondary[f.release].CurrentKey != c.ProviderKey {
		t.Fatalf("missing post-replacement evidence: %v", err)
	}
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); err != nil || publication() != before {
		t.Fatalf("replacement ACK changed pinned Local or failed: %v", err)
	}
	if err := db.NewRaw(`SELECT pending_release_mbids='[]' AND EXISTS (
		SELECT FROM provider_local_release b JOIN provider_local_track t ON t.binding_release_id=b.provider_release_id
		WHERE b.local_release_id=? AND b.provider_release_id=?)
		AND NOT EXISTS (SELECT FROM provider_local_track WHERE binding_release_id IN (?,?))
		FROM provider_artist_discography WHERE provider_source_id=? AND artist_mbid=?`,
		f.release, c.ID, proposal.Target, a.ID, source.ID, artist.ProviderKey).Scan(ctx, &linked); err != nil || !linked {
		t.Fatalf("replacement bindings or pending IDs after ACK: %v", err)
	}

	// An incumbent can change without leaving the same artist list.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMetadataSelection(ctx, tx, f.release); err != nil {
			return err
		}
		_, err := writeMetadataEdition(ctx, tx, `UPDATE metadata_edition SET decision_id=gen_random_uuid(),
			provider_id=?,provider_release_id=?,pinned=false,admitted=true WHERE release_id=? AND position_id IS NULL`,
			source.ProviderID, c.ID, f.release)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	addEdition(artist.ProviderKey, a.ProviderKey)
	delta, err = f.cache.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil || len(delta.incumbentInputs) != 1 {
		t.Fatalf("expected one incumbent: %+v, %v", delta, err)
	}
	exec(`UPDATE metadata_edition SET pinned=true WHERE release_id=? AND position_id IS NULL`, f.release)
	if err := f.cache.AcknowledgeEditionDelta(ctx, source, *delta, score); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("ACK accepted changed incumbent: %v", err)
	}
	if next, err := f.cache.ReadyEditionDelta(ctx, source, now); err != nil || next == nil || next.ListMBID != artist.ProviderKey {
		t.Fatalf("incumbent change lost pending list: %+v, %v", next, err)
	}

	// Manual rematches move the binding in place. Returning to the original
	// MBID must invalidate its old review without touching the guest.
	var localArtist uuid.UUID
	if err := db.NewRaw(`SELECT b.local_artist_id FROM provider_local_artist b
		JOIN catalog_search_schedule s ON s.release_id=? AND s.code='musicbrainz'
		WHERE b.provider_id=? AND b.provider_artist_id=? AND b.binding_provider_key=ANY(s.reviewed_artist_keys)`,
		f.release, source.ProviderID, artist.ID).Scan(ctx, &localArtist); err != nil {
		t.Fatal(err)
	}
	other := uuid.NewString()
	raw := json.RawMessage(`{"id":"` + other + `","name":"Other","sort-name":"Other"}`)
	ticket, err := f.cache.BeginRefresh(ctx, source.ID, "artist-lookup:"+other, source.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	entity := graph.Entities[1]
	entity.Name, entity.ProviderKey, entity.RawSource, entity.Fields = "Other", other, raw, raw
	if err := f.cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: now, Payload: raw,
		Graph: ProviderGraph{Artists: []ProviderArtist{{ID: uuid.New(), ProviderKey: other, Name: "Other", RawSource: raw}},
			Entities: []ProviderSourceEntity{entity}}}); err != nil {
		t.Fatal(err)
	}
	library := NewLibraryRepository(CheckMusicBrainzBindingSQL(t, db))
	move := func(from, to string) {
		t.Helper()
		exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
			VALUES (?,?,'artist',?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, from)
		intent := LibraryMusicBrainzRematchIntent{Kind: "artist", Source: source, LocalID: localArtist,
			OldMBID: uuid.MustParse(from), TargetMBID: uuid.MustParse(to), FreshAfter: time.Unix(1, 0)}
		candidate, err := library.ReadLibraryMusicBrainzRematchCandidate(ctx, intent)
		if err != nil {
			t.Fatal(err)
		}
		if err := library.ConfirmLibraryMusicBrainzRematch(ctx, intent, candidate.PreviewDigest); err != nil {
			t.Fatal(err)
		}
	}
	move(artist.ProviderKey, other)
	exec(`DELETE FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='artist' AND mbid=?`, source.ID, artist.ProviderKey)
	move(other, artist.ProviderKey)
	var reset bool
	if err := db.NewRaw(`SELECT NOT (?::text=ANY(reviewed_artist_keys)) AND ?::text=ANY(reviewed_artist_keys)
		FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'`, artist.ProviderKey, key, f.release).Scan(ctx, &reset); err != nil || !reset {
		t.Fatalf("manual round trip review reset = %v, %v", reset, err)
	}
}

// Real transactions exercise the missing schedule row, a save between
// selection and ACK, and a binding removed and recreated between sweeps.
func checkInitialLocalArtists(t *testing.T, f pendingGraphFixture, edition uuid.UUID, now time.Time,
	schedule func(time.Time, int), latest func(string) PublishedSearchArgs,
) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var artist, recording uuid.UUID
	must(db.NewRaw(`SELECT artist_id FROM provider_release_artist_credit WHERE release_id=? AND position=0`, edition).Scan(ctx, &artist))
	must(db.NewRaw(`SELECT recording_id FROM provider_release_track WHERE release_id=? AND present`, edition).Scan(ctx, &recording))
	native := NewLocalProviderRepository(db, localcatalog.NewRepository(db))
	guest, libraryGuest := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Guest')`, guest, localProviderID, guest.String())
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'Guest')`, libraryGuest)
	exec(`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,7,?)`, f.release, libraryGuest)
	var added, hidden, empty uuid.UUID
	calls, trials := 0, 0
	score := func(_ context.Context, code string, album PublishedAlbum) (PublishedSearchResult, error) {
		calls++
		rows := album.Snapshot.Releases
		var ids []uuid.UUID
		var current uuid.UUID
		for _, row := range rows {
			if (row.ID == empty) != (len(row.Tracks) == 0) {
				t.Fatalf("Local comparison %d: unexpected track count %d for %s", calls, len(row.Tracks), row.ID)
			}
			ids = append(ids, row.ID)
			if row.ProviderKey == album.CurrentKey {
				current = row.ID
			}
		}
		if code != "local" || (calls == 1 && !slices.Equal(ids, []uuid.UUID{edition})) ||
			(calls == 2 && (len(ids) != 2 || !slices.Contains(ids, edition) || !slices.Contains(ids, added))) ||
			(calls == 3 && !slices.Equal(ids, []uuid.UUID{added})) ||
			(calls >= 4 && calls <= 6 && (!slices.Contains(ids, hidden) || !slices.Contains(ids, added))) ||
			(calls == 4 && len(ids) != 2) ||
			(calls == 5 && (len(ids) != 3 || !slices.Contains(ids, empty))) ||
			(calls == 6 && (len(ids) != 3 || current != edition)) ||
			(calls == 7 && (len(ids) != 2 || current != edition || !slices.Contains(ids, added))) {
			t.Fatalf("Local comparison %d received %v", calls, ids)
		}
		if calls == 1 {
			// A concurrent Save can append a revision during preparation.
			// Admission must reject the obsolete batch before the trial.
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			err := native.RunInTx(writeCtx, func(ctx context.Context, tx bun.Tx) error {
				var err error
				added, err = native.Save(ctx, tx, LocalProviderItem{Kind: "release", Title: "Joint",
					Tracks:  []LocalProviderTrack{{ID: uuid.New(), RecordingID: recording}},
					Credits: []catalogdb.Credit{{ArtistID: artist, Name: "Local artist"}, {ArtistID: guest, Name: "Guest"}}}, true)
				return err
			})
			if err != nil {
				return PublishedSearchResult{}, err
			}
		}
		err := album.AdmitEdition("local artist")
		switch calls {
		case 1:
			if !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("obsolete Local admission: %v", err)
			}
		case 2, 3, 4, 6, 7:
			if err != nil {
				t.Fatalf("Local trial %d was not admitted: %v", calls, err)
			}
		case 5:
			if err != errEditionReplay {
				t.Fatalf("empty Local edition did not replay the saved miss: %v", err)
			}
		}
		if err != nil {
			return PublishedSearchResult{}, err
		}
		trials++
		return PublishedSearchResult{}, nil
	}
	state := func(n int, pending bool) {
		t.Helper()
		var ok bool
		must(db.NewRaw(`SELECT cardinality(reviewed_artist_keys)=? AND
			(?=0 OR ?::text=ANY(reviewed_artist_keys)) AND (?=2)=(?::text=ANY(reviewed_artist_keys))
			AND jsonb_exists(pending_local_editions,?::text)=?
			AND jsonb_exists(pending_local_editions,?::text)=? AND last_success_at IS NULL AND first_seen_at=?
			FROM catalog_search_schedule WHERE release_id=? AND code='local'`,
			n, n, artist, n, guest, added, pending, empty, empty != uuid.Nil && calls == 4, now, f.release).Scan(ctx, &ok))
		if !ok {
			t.Fatalf("unexpected Local review state: artists=%d pending=%v", n, pending)
		}
	}
	schedule(now, 1)
	first := latest("local")
	if err := f.cache.ReviewPublishedLocalChanges(ctx, first, now, score); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("concurrent Local save was lost: %v", err)
	}
	state(0, true)
	must(f.cache.ReviewPublishedLocalChanges(ctx, first, now, score))
	state(1, false)
	schedule(now, 1)

	bind := func(remove bool, after error) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if remove {
				if _, err := tx.ExecContext(ctx, `DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`,
					localProviderID, guest); err != nil {
					return err
				}
			}
			if err := insertMatchingBinding(ctx, tx, "artist", localProviderID, guest, libraryGuest, "manual", nil); err != nil {
				return err
			}
			return after
		})
	}
	// This Save has already found no linked target. Its new release is
	// invisible to the worker until the outer transaction commits.
	writerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	must(native.RunInTx(writerCtx, func(ctx context.Context, tx bun.Tx) error {
		var err error
		hidden, err = native.Save(ctx, tx, LocalProviderItem{Kind: "release", Title: "Late guest",
			Tracks:  []LocalProviderTrack{{ID: uuid.New(), RecordingID: recording}},
			Credits: []catalogdb.Credit{{ArtistID: guest, Name: "Guest"}}}, true)
		if err != nil {
			return err
		}
		if err := bind(false, nil); err != nil {
			return err
		}
		schedule(now, 2)
		if err := f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), now, score); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("marked artist before the invisible Save committed: %v", err)
		}
		state(1, false)
		return nil
	}))
	must(f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), now, score))
	state(2, false)
	if err := bind(false, nil); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("duplicate binding = %v", err)
	}
	rollback := errors.New("rollback artist rebind")
	if err := bind(true, rollback); !errors.Is(err, rollback) {
		t.Fatalf("rollback = %v", err)
	}
	state(2, false)
	schedule(now, 2)
	must(bind(true, nil))
	state(1, false)
	schedule(now, 3)
	// The rebind already reserved the review. A new empty edition must be
	// acknowledged with this batch without repeating the fourth trial.
	must(native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		var err error
		empty, err = native.Save(ctx, tx, LocalProviderItem{Kind: "release", Title: "Guest draft",
			Credits: []catalogdb.Credit{{ArtistID: guest, Name: "Guest"}}}, true)
		return err
	}))
	state(1, false)
	must(f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), now, score))
	state(2, false)
	schedule(now.Add(time.Hour), 3)
	if calls != 5 || trials != 3 {
		t.Fatalf("Local preparation=%d, trials=%d", calls, trials)
	}
	exec(`UPDATE provider_release_artist_credit SET present=false WHERE release_id=?`, empty)
	// A secondary binding may already exist before the first schedule row.
	exec(testpostgres.BindingSQL("release", `VALUES (?,?,?,'automatic','matching')`), localProviderID, edition, f.release)
	exec(`DELETE FROM catalog_search_schedule WHERE release_id=? AND code='local'`, f.release)
	must(bind(true, nil))
	schedule(now, 4)
	must(f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), now, score))
	state(2, false)
	schedule(now.Add(time.Hour), 4)
	if calls != 6 || trials != 4 {
		t.Fatalf("Local secondary preparation=%d, trials=%d", calls, trials)
	}
	// A manual incumbent still receives pending changes, but a reattached
	// guest must neither widen that batch nor be marked reviewed by it.
	exec(`UPDATE provider_local_release SET method='manual',decision_origin=NULL WHERE provider_release_id=?`, edition)
	must(bind(true, nil))
	state(1, false)
	schedule(now, 4)
	must(db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublishedLocalChanges(ctx, tx, added)
	}))
	state(1, true)
	schedule(now, 5)
	must(f.cache.ReviewPublishedLocalChanges(ctx, latest("local"), now, score))
	if calls != 7 || trials != 5 {
		t.Fatalf("manual Local pending preparation=%d, trials=%d", calls, trials)
	}
	state(1, false)
	schedule(now, 5)
	exec(`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, localProviderID, edition)
	exec(`UPDATE provider_release_artist_credit SET present=false WHERE release_id=?`, added)
	exec(`DELETE FROM release_artist WHERE release_id=? AND artist_id=?`, f.release, libraryGuest)
}

// Two distinct generation rows can target one CURRENT album. Exercise the
// transaction boundary with real row locks, nested rollback and cancellation.
func checkSecondaryAttempts(t *testing.T, f pendingGraphFixture, args PublishedSearchArgs, row catalogdb.MatchingRelease) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	member := domain.MediaVariantID{9}
	winner, provider := "musicbrainz", localProviderID
	if args.Code == "musicbrainz" {
		winner, provider = "local", f.source.ProviderID
	}
	var incumbent uuid.UUID
	if err := db.NewRaw(`SELECT provider_release_id FROM metadata_edition WHERE release_id=? AND position_id IS NULL`, f.release).Scan(ctx, &incumbent); err != nil {
		t.Fatal(err)
	}
	receipt := catalogApplyReceipt{Generation: 1, Digest: "secondary", Code: winner, OperationID: uuid.New(), ProviderReleaseID: incumbent, LocalReleaseID: f.release,
		Positions: map[domain.MediaVariantID]catalogPosition{member: {f.position, uuid.New()}}}
	groups := []uuid.UUID{uuid.New(), uuid.New()}
	for _, group := range groups {
		exec(`INSERT INTO incoming_group(id,revision) VALUES (?,?)`, group, group.String())
		if winner == "local" {
			// Resolve can materialize the receipt after the outer savepoint.
			var key string
			if err := db.NewRaw(`SELECT provider_key FROM provider_release WHERE id=?`, incumbent).Scan(ctx, &key); err != nil {
				t.Fatal(err)
			}
			raw := mustJSON(map[string]any{"generation": 1, "evidence": map[string]any{"evaluation_decision": map[string]any{
				"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique",
				"selected_release": map[string]any{"provider_release_id": incumbent, "provider_release_key": key},
				"assignments":      []FrozenMatchingAssignment{{FileMemberID: member, ProviderTrackID: uuid.New(), Medium: 1, Position: 1}},
			}}})
			exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation,local_catalog_result) VALUES (?,1,?::jsonb)`, group, string(raw))
		} else {
			exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation,catalog_apply_receipt) VALUES (?,1,?::jsonb)`,
				group, string(mustJSON(receipt)))
		}
	}
	defer exec(`DELETE FROM incoming_group WHERE id IN (?)`, bun.List(groups))
	calls := 0
	run := func(group uuid.UUID, digest string) error {
		scoring, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		return runEditionTx(scoring, db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
			if err := AcquireOutputAdmissionGate(scoring, tx); err != nil {
				return err
			}
			input, err := attempt.beginSecondary(scoring, tx, group, args.Code)
			if err != nil {
				return err
			}
			if winner == "local" {
				if err := markCatalogApplied(input, tx, group, receipt); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(input, `UPDATE incoming_matching_generation SET reconciled_generation=1 WHERE group_id=?`, group); err != nil {
				return err
			}
			if _, err := tx.ExecContext(input, `UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_release_id=?`, incumbent); err != nil {
				return err
			}
			result := LocalCatalogResult{ReleaseIDs: []uuid.UUID{row.ID}, Evidence: mustJSON(map[string]any{"evaluation_decision": map[string]any{
				"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique",
				"selected_release": map[string]any{"provider_release_id": row.ID, "provider_release_key": row.ProviderKey},
				"assignments":      []FrozenMatchingAssignment{{FileMemberID: member, ProviderTrackID: row.Tracks[0].ID, Medium: row.Tracks[0].Medium + 1, Position: row.Tracks[0].Position + 1}},
			}})}
			score := func(trial context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
				want, _ := scoring.Deadline()
				if deadline, ok := trial.Deadline(); !ok || !deadline.Equal(want) || trial.Done() != scoring.Done() {
					t.Fatal("secondary savepoint lost the caller's deadline or cancellation")
				}
				if err := album.AdmitEdition(digest); err != nil {
					return PublishedSearchResult{}, err
				}
				calls++
				err := db.RunInTx(ctx, nil, func(ctx context.Context, other bun.Tx) error {
					var competitor editionAttempt
					otherGroup := groups[1]
					if group == otherGroup {
						otherGroup = groups[0]
					}
					_, err := competitor.beginSecondary(ctx, other, otherGroup, args.Code)
					return err
				})
				if !errors.Is(err, ErrSecondaryCatalogBusy) {
					t.Fatalf("concurrent group during scoring: %v", err)
				}
				stop()
				if trial.Err() != context.Canceled {
					t.Fatal("secondary scorer did not observe caller cancellation")
				}
				return PublishedSearchResult{}, ErrIncomingMatchConflict
			}
			if args.Code == "local" {
				return receipt.linkLocal(input, tx, group, result, score)
			}
			decision, err := decodePersistedMatchingDecision(result.Evidence)
			if err != nil {
				return err
			}
			edition := secondaryEdition{args: args, provider: provider, decision: decision}
			edition.snapshot.Releases = []catalogdb.MatchingRelease{row}
			return edition.link(input, tx, receipt, score)
		})
	}
	err := db.RunInTx(ctx, nil, func(ctx context.Context, other bun.Tx) error {
		if _, err := other.ExecContext(ctx, `SELECT release_id FROM catalog_search_schedule WHERE release_id=? AND code=? FOR UPDATE`, f.release, args.Code); err != nil {
			return err
		}
		return run(groups[0], "A")
	})
	if !errors.Is(err, ErrSecondaryCatalogBusy) || calls != 0 {
		t.Fatalf("writer first: %v, calls=%d", err, calls)
	}
	for i, digest := range []string{"A", "B", "A"} {
		if err := run(groups[i/2], digest); !errors.Is(err, ErrEditionScoreBlocked) || calls != min(i+1, 2) {
			t.Fatalf("secondary %s: %v, calls=%d", digest, err, calls)
		}
	}
	var clean bool
	if err := db.NewRaw(`SELECT bool_and(reconciled_generation=0 AND (catalog_apply_receipt IS NULL)=?) FROM incoming_matching_generation WHERE group_id IN (?)`,
		winner == "local", bun.List(groups)).Scan(ctx, &clean); err != nil || !clean {
		t.Fatalf("failed secondary committed publisher changes: %v, %v", clean, err)
	}
}
