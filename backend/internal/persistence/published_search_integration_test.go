//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Exercise the CURRENT join, River reservation and rollback of a release
// binding when its track cannot be added in the same transaction.
func TestPublishedSearchPinnedAlbumPostgreSQL(t *testing.T) {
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
		if err := db.NewRaw(`SELECT jsonb_build_array(to_jsonb(p),to_jsonb(a),
			(SELECT jsonb_agg(q ORDER BY q.output_epoch,q.position_id) FROM publication_reconciliation_request q),
			(SELECT jsonb_agg(s ORDER BY s.id) FROM track_source s),
			(SELECT jsonb_agg(e ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=?))::text
			FROM track_publication p JOIN position_source_authority a USING (position_id)
			WHERE p.position_id=? AND p.epoch=?`, f.release, f.position, f.f.guard.Epoch).Scan(ctx, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	var initialJobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &initialJobs); err != nil {
		t.Fatal(err)
	}
	schedule := func(now time.Time, want int) {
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
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND binding_release_id=?`, localProviderID, local)
	exec(`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, localProviderID, local)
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
	other := addObservedReconciliationPositions(t, f.f, 1)[0]
	if err := f.cache.CompletePublishedSearch(ctx, current, now, album, result); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("shared track = %v", err)
	}
	if publication() != before {
		t.Fatal("conflict changed the edition, source authority or CURRENT")
	}
	var intact bool
	if err := db.NewRaw(`SELECT delivery_id=? AND last_success_at IS NULL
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
	if publication() != before {
		t.Fatal("additional binding changed CURRENT, publication request, saved choice or assignments")
	}
	var linked bool
	if err := db.NewRaw(`SELECT e.pinned AND e.provider_release_id=? AND p.generation=?
		AND b.provider_release_id=? AND t.provider_track_id=? AND b.method='automatic' AND t.method='automatic'
		AND s.delivery_id IS NULL AND s.retry_after IS NULL AND s.last_success_at=?
		FROM metadata_edition e JOIN release_track r ON r.release_id=e.release_id
		JOIN track_publication p ON p.position_id=r.id AND p.epoch=?
		JOIN provider_local_release b ON b.local_release_id=e.release_id AND b.provider_id=?
		JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.provider_id=b.provider_id
		JOIN catalog_search_schedule s ON s.release_id=e.release_id AND s.code='local'
		WHERE e.position_id IS NULL AND e.release_id=? AND r.id=?`,
		mb, f.f.guard.CandidateGeneration, local, track, now, f.f.guard.Epoch, localProviderID, f.release, f.position).
		Scan(ctx, &linked); err != nil || !linked {
		t.Fatalf("additional Local bindings with pinned MusicBrainz and original CURRENT = %v, %v", linked, err)
	}
	schedule(now.Add(720*time.Hour), 2) // Release binding alone suppresses another search.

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
	if err := f.cache.CompletePublishedSearch(ctx, job, now, album, proposal); err != nil {
		t.Fatal(err)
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
	now = now.Add(720 * time.Hour)
	if err := f.cache.SchedulePublishedSearch(ctx, client, "musicbrainz", &source, now); err != nil {
		t.Fatal(err)
	}
	job = latest("musicbrainz")
	album, err = f.cache.ReadPublishedSearch(ctx, job, now)
	if err != nil {
		t.Fatal(err)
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
	before = publication()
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
		WHERE t.provider_id=? AND t.provider_track_id=? AND b.provider_release_id=? AND r.id=?`,
		source.ProviderID, mbTrack, mb, f.position).Scan(ctx, &linked); err != nil || !linked || publication() != before {
		t.Fatalf("new MusicBrainz track binding with pinned Local = %v, %v", linked, err)
	}
}
