//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Add a second track to the incumbent before it has a second CURRENT.
// Its old recording is unrelated. The challenger matches both original files.
func preparePublishedEditionCards(t *testing.T, ctx context.Context, f analysisDispatchFixture, key persistence.ArtistDiscographyKey, current, firstRecording string) ([2]publishedEditionPosition, string, int64) {
	cache := persistence.NewProviderCacheRepository(f.database)
	cache.SetPublicationMatchingScorer(service.ScorePublicationMatchingCapture)
	accept := func(kind, id, body string) persistence.ProviderGraph {
		ticket, err := cache.BeginRefresh(ctx, key.ProviderSourceID, kind+"-lookup:"+id, key.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		raw := json.RawMessage(body)
		result := musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: id, Raw: raw}, Raw: raw}
		normalize := service.NormalizeMusicBrainzRecordingLookup
		if kind == "release" {
			normalize = service.NormalizeMusicBrainzReleaseLookup
		}
		graph, err := normalize(result)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: raw, Graph: graph}); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	credits := fmt.Sprintf(`[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}]`, key.ArtistMBID)
	edition := func(id, firstTrack, title string) persistence.ProviderGraph {
		recording := uuid.NewString()
		accept("recording", recording, fmt.Sprintf(`{"id":%q,"title":%q,"artist-credit":%s,"releases":[]}`, recording, title, credits))
		return accept("release", id, fmt.Sprintf(`{"id":%q,"title":"Fixture Album","artist-credit":%s,
    "media":[{"position":1,"track-count":2,"track-offset":0,"tracks":[
      {"id":%q,"number":"1","position":1,"title":"Fixture Track","recording":{"id":%q,"title":"Fixture Track","artist-credit":%s}},
      {"id":%q,"number":"2","position":2,"title":%q,"recording":{"id":%q,"title":%q,"artist-credit":%s}}]}]}`,
			id, credits, firstTrack, firstRecording, credits, uuid.NewString(), title, recording, title, credits))
	}
	old := edition(current, "55555555-5555-4555-8555-555555555555", "Unrelated")
	candidate := uuid.NewString()
	winner := edition(candidate, uuid.NewString(), secondPublishedTitle)
	positions := prepareSecondPublishedTrack(t, ctx, f)
	for i := range positions {
		positions[i].Target = winner.Tracks[i].ID
	}
	second := positions[1]
	var provider uuid.UUID
	var revision int64
	if err := f.database.NewRaw(`UPDATE provider_artist_discography SET release_count=release_count+1,
   release_mbids=release_mbids || jsonb_build_array(?::text),
   release_hints=release_hints || jsonb_build_array(jsonb_build_object('release_id',?::text,'title','Fixture Album')),
   pending_release_mbids=jsonb_build_array(?::text),content_revision=content_revision+1
   WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND jsonb_exists(release_mbids,?)
   RETURNING provider_id,content_revision`, candidate, candidate, candidate, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, current).Scan(ctx, &provider, &revision); err != nil {
		t.Fatal(err)
	}
	testpostgres.SeedCatalogRevisions(t, f.database)
	// The first assignment consumes freshness and extends the incumbent snapshot.
	if err := f.database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := persistence.SyncMetadataPositionsForTest(ctx, tx, []uuid.UUID{second.PositionID}, nil); err != nil {
			return err
		}
		for _, binding := range []struct {
			kind          string
			remote, local uuid.UUID
		}{
			{"recording", old.Tracks[1].RecordingID, second.RecordingID},
			{"track", old.Tracks[1].ID, second.TrackID},
		} {
			if err := bindingidentity.ProvisionEntity(ctx, tx, binding.kind, provider, binding.remote); err != nil {
				return err
			}
			query := bindingidentity.InsertProvisionedSQL(binding.kind, `VALUES (?,?,?,'automatic','matching')`, "")
			if _, err := persistence.WriteCatalogBindingForTest(ctx, tx, binding.kind, query, provider, binding.remote, binding.local); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return positions, candidate, revision
}

// Stop at the durable boundary between two physical installs. No notification
// or in-memory plan from the first process reaches the second one.
func checkPublishedEditionRestart(t *testing.T, ctx context.Context, f analysisDispatchFixture, client persistence.RiverInserter, key persistence.ArtistDiscographyKey, current, recording string) {
	defer func() {
		if !t.Failed() {
			return
		}
		var rows []struct {
			Position   uuid.UUID
			Generation uuid.UUID
			Relative   string
			Receipts   int
			Attempt    string
			Job        string
			Dirty      int
			Authority  bool
		}
		err := f.database.NewRaw(`SELECT p.position_id AS position,p.generation,p.relative_path AS relative,
			(SELECT count(*) FROM publication_result_receipt r WHERE r.position_id=p.position_id) AS receipts,
			coalesce(a.intent_kind,'') AS attempt,coalesce(j.kind,'') AS job,
			(SELECT count(*) FROM publication_reconciliation_dirty_scope d WHERE d.position_id=p.position_id) AS dirty,
			EXISTS (SELECT FROM position_source_authority s WHERE s.position_id=p.position_id AND s.publication_generation=p.generation) AS authority
			FROM track_publication p LEFT JOIN track_publication_attempt a ON a.position_id=p.position_id
			LEFT JOIN operation o ON o.id=a.operation_id LEFT JOIN river_job j ON j.id=o.river_job_id`).Scan(ctx, &rows)
		t.Logf("restart state: %+v err=%v", rows, err)
		root, _, _ := f.registry.GetOutputDirectory(ctx)
		for _, row := range rows {
			data, err := os.ReadFile(filepath.Join(root, row.Relative))
			t.Logf("file %s hash=%x err=%v", row.Position, sha256.Sum256(data), err)
		}
	}()
	positions, candidate, revision := preparePublishedEditionCards(t, ctx, f, key, current, recording)
	first, second := positions[0], positions[1]
	if first.SHA256 == second.SHA256 || first.ProbeID == second.ProbeID {
		t.Fatal("independent audio sources required")
	}
	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}
	root, ok, err := f.registry.GetOutputDirectory(ctx)
	must(err)
	if !ok {
		t.Fatal("missing output directory")
	}
	var epoch uuid.UUID
	must(f.database.NewRaw("SELECT output_epoch FROM publication_namespace_state WHERE singleton").Scan(ctx, &epoch))
	platform := tools.Platform{GOOS: f.platform.Platform.GOOS, GOARCH: f.platform.Platform.GOARCH}
	var repo *persistence.SetupManagerRepository
	var planner *service.LibraryPublications
	var executor *service.PublicationExecutor
	restart := func() {
		repo = persistence.NewSetupManagerRepository(f.database)
		repo.SetRiverInserter(client)
		repo.SetPublicationMatchingScorer(service.ScorePublicationMatchingCapture)
		coordinator := publication.NewCoordinator()
		planner = service.NewLibraryPublications(repo, f.registry, client, platform).WithPublicationCoordinator(coordinator).WithPublicationCommands(matchingRecheckHashCommands{})
		f.setup = repo
		executor = service.NewPublicationExecutor(repo, f.registry, platform, coordinator, uuid.New(), independentPublicationCommands{}).WithPreparedCandidateInserter(client)
	}
	cache := persistence.NewProviderCacheRepository(f.database)
	source := persistence.AutomaticFallbackProviderSource{ID: key.ProviderSourceID, ConfigurationIdentity: key.ConfigurationIdentity}
	must(f.database.NewRaw("SELECT provider_id,endpoint FROM provider_source WHERE id=?", source.ID).Scan(ctx, &source.ProviderID, &source.Endpoint))
	delta := persistence.MusicBrainzEditionDelta{Kind: "artist", ListMBID: key.ArtistMBID, Revision: revision, Keys: []string{candidate}}
	ack := func() error { return cache.AcknowledgeEditionDelta(ctx, source, delta, nil) }
	assertPending := func(want bool) {
		t.Helper()
		var pending bool
		must(f.database.NewRaw(`SELECT pending_release_mbids=jsonb_build_array(?::text) FROM provider_artist_discography
			WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND content_revision=?`,
			candidate, source.ID, source.ConfigurationIdentity, key.ArtistMBID, revision).Scan(ctx, &pending))
		if pending != want {
			t.Fatalf("unexpected pending after edition ACK: %v", pending)
		}
	}
	recheck := func() {
		checker := service.PublishedEditionRechecker{Repository: repo}
		must(checker.RecheckPublishedEditions(ctx, "musicbrainz", key.ProviderSourceID, key.ConfigurationIdentity, &delta))
	}
	install := func(position uuid.UUID) {
		var op uuid.UUID
		var assets, job int64
		must(f.database.NewRaw(`SELECT a.operation_id,o.river_job_id FROM track_publication_attempt a JOIN operation o ON o.id=a.operation_id
   JOIN river_job j ON j.id=o.river_job_id WHERE a.position_id=? AND j.kind=? AND a.intent_kind='rewrite'`, position, (publication.AssetsArgs{}).Kind()).Scan(ctx, &op, &assets))
		setMatchingRiverJobRunning(t, ctx, f.database, assets)
		preparer := service.NewPublicationAssetPreparer(repo, client, service.NewPublicationLyricsResolver(f.registry, matchingRecheckNoLyrics{}), f.registry, platform, matchingRecheckHashCommands{})
		must(preparer.PreparePublicationAssets(ctx, op, assets, 1))
		must(f.database.NewRaw(`SELECT j.id FROM operation o JOIN river_job j ON j.id=o.river_job_id WHERE o.id=? AND j.kind=? AND j.queue=?`, op, (publication.TrackArgs{}).Kind(), publication.PreparationQueue).Scan(ctx, &job))
		deliverIndependentPublication(t, ctx, f, executor, op, job)
	}
	type output struct {
		generation uuid.UUID
		hash       string
		origin     string
		receipts   int
		last       int64
	}
	read := func(p publishedEditionPosition, installed bool) output {
		var o output
		var relative string
		must(f.database.NewRaw(`SELECT p.generation,p.relative_path,p.ownership->'identity'->>'sha256',
     jsonb_build_array(p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id)::text,
     (SELECT count(*) FROM publication_result_receipt r WHERE r.position_id=p.position_id AND r.output_epoch=p.epoch),
     COALESCE((SELECT receipt_order FROM publication_result_receipt r WHERE r.position_id=p.position_id AND r.output_epoch=p.epoch AND r.generation=p.generation),0)
     FROM track_publication p JOIN position_source_authority a ON a.position_id=p.position_id
       AND a.publication_epoch=p.epoch AND a.publication_generation=p.generation AND a.media_variant_id=p.source_sha256
     WHERE p.position_id=? AND p.epoch=? AND p.source_sha256=decode(?,'hex') AND p.source_probe_result_id=?
       AND a.mode='automatic' AND a.source_location_id=?`,
			p.PositionID, epoch, p.SHA256, p.ProbeID, p.LocationID).Scan(ctx, &o.generation, &relative, &o.hash, &o.origin, &o.receipts, &o.last))
		path := filepath.Join(root, filepath.FromSlash(relative))
		data, err := os.ReadFile(path)
		must(err)
		if fmt.Sprintf("%x", sha256.Sum256(data)) != o.hash {
			t.Fatalf("CURRENT digest mismatch at %s", relative)
		}
		art, err := metadata.ReadArtworkSnapshot(ctx, path)
		must(err)
		if inventory := art.ArtworkInventory(); len(inventory) != 1 || inventory[0].MIME != "image/png" {
			t.Fatalf("%s does not match the single PNG probe: %+v", relative, inventory)
		}
		if installed {
			capture, err := (metadata.Reader{}).Read(ctx, path, metadata.ReadRequest{CoverInspection: true})
			must(err)
			title, state, genre := "Fixture Track", "value", []string{"Manual"}
			if p.PositionID == second.PositionID {
				title, state, genre = secondPublishedTitle, "explicit_empty", nil
			}
			var linked bool
			must(f.database.NewRaw(`SELECT EXISTS (SELECT FROM release_track r
				JOIN local_release l ON l.id=r.release_id
				JOIN provider_local_release a ON a.local_release_id=l.id
				JOIN provider_local_track b ON b.local_track_id=r.track_id AND b.provider_id=a.provider_id AND b.binding_release_id=a.provider_release_id
				WHERE r.id=? AND r.track_id=? AND r.release_id=? AND a.binding_provider_key=? AND b.provider_track_id=?
				AND a.method='automatic' AND b.method='automatic'
				AND r.metadata#>>'{local_metadata,desired,genre,authority}'='manual'
				AND r.metadata#>>'{local_metadata,desired,genre,state}'=?
				AND l.metadata#>>'{local_metadata,desired,release_mbid,authority}'='manual'
				AND l.metadata#>>'{local_metadata,desired,release_mbid,state}'='explicit_empty')`,
				p.PositionID, p.TrackID, p.ReleaseID, candidate, p.Target, state).Scan(ctx, &linked))
			track := capture.Tags["MUSICBRAINZ_RELEASETRACKID"]
			_, hasAlbumID := capture.Tags["MUSICBRAINZ_ALBUMID"]
			if o.generation == p.Generation || o.last == 0 || !linked || hasAlbumID ||
				len(track) != 1 || musicbrainz.ReleaseTrackID(candidate, track[0]) != p.Target || !slices.Equal(capture.Tags["GENRE"], genre) ||
				!slices.Equal(capture.Tags["TITLE"], []string{title}) || capture.CoverInspection == nil || capture.CoverInspection.Cover == nil {
				t.Fatalf("incomplete replacement of %s: %+v tags=%v", relative, o, capture.Tags)
			}
		} else if o.generation != p.Generation || path != p.Path {
			t.Fatalf("premature replacement of %s", relative)
		}
		return o
	}
	restart()
	before := read(first, false)
	untouched := read(second, false)
	recheck()
	var changed int
	must(f.database.NewRaw(`SELECT count(*) FROM release_track r
   JOIN metadata_edition e ON e.release_id=r.release_id AND e.position_id IS NULL AND e.admitted AND NOT e.pinned
   JOIN provider_local_track b ON b.local_track_id=r.track_id AND b.provider_id=e.provider_id AND b.binding_release_id=e.provider_release_id
   JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=r.id AND m.provider_track_id=b.provider_track_id
   JOIN publication_reconciliation_dirty_scope d ON d.position_id=r.id AND d.output_epoch=?
   WHERE r.release_id=? AND d.provider_delta->>'release_key'=? AND b.method='automatic'`, epoch, first.ReleaseID, candidate).Scan(ctx, &changed))
	if changed != 2 || read(first, false) != before || read(second, false) != untouched {
		t.Fatalf("expected two registered replacements and intact CURRENT, got %d", changed)
	}
	// ACK must recognize the move committed by this delivery. Restore the
	// pre-ACK list to exercise the original crash and redelivery scenario.
	must(ack())
	assertPending(false)
	_, err = f.database.ExecContext(ctx, `UPDATE provider_artist_discography SET pending_release_mbids=jsonb_build_array(?::text)
		WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND content_revision=?`,
		candidate, source.ID, source.ConfigurationIdentity, key.ArtistMBID, revision)
	must(err)
	assertPending(true)
	must(planner.ApplyPendingPublicationChanges(ctx, epoch, first.PositionID))
	install(first.PositionID)
	done := read(first, true)
	if done.receipts != before.receipts+1 || done.hash == before.hash || read(second, false) != untouched {
		t.Fatal("wrong partial install")
	}
	restart()
	must(planner.DrainPendingPublicationChanges(ctx))
	install(second.PositionID)
	other := read(second, true)
	if other.receipts != untouched.receipts+1 || other.hash == untouched.hash || read(first, true) != done {
		t.Fatal("recovery did not install only the second file")
	}
	t.Logf("first %s -> %s (%s -> %s), second %s -> %s (%s -> %s)", before.generation, done.generation, before.hash, done.hash, untouched.generation, other.generation, untouched.hash, other.hash)
	// A second drain could silently settle a redundant request as a no-op.
	// Compare both request generations immediately around redelivery before ACK.
	requests := func() string {
		t.Helper()
		var generations string
		must(f.database.NewRaw(`SELECT COALESCE(jsonb_object_agg(position_id::text,requested_generation),'{}'::jsonb)::text
			FROM publication_reconciliation_request WHERE output_epoch=? AND position_id IN (?,?)`,
			epoch, first.PositionID, second.PositionID).Scan(ctx, &generations))
		return generations
	}
	if err := ack(); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("ACK accepted independently changed CURRENT: %v", err)
	}
	assertPending(true)
	settled := requests()
	recheck()
	if replay := requests(); replay != settled {
		t.Fatalf("redelivery registered work before drain: %s -> %s", settled, replay)
	}
	must(ack())
	assertPending(false)
	must(planner.DrainPendingPublicationChanges(ctx))
	pending, err := repo.ListPendingPublicationUpdates(ctx)
	must(err)
	var attempts int
	must(f.database.NewRaw("SELECT count(*) FROM track_publication_attempt").Scan(ctx, &attempts))
	if attempts != 0 || len(pending) != 0 || read(first, true) != done || read(second, true) != other {
		t.Fatalf("replay left attempts=%d pending=%v or changed installed output", attempts, pending)
	}
}

type publishedEditionPosition struct {
	ReleaseID, PositionID, TrackID, RecordingID, Target uuid.UUID
	LocationID, WorkID, ProbeID, Generation             uuid.UUID
	SHA256, Path                                        string // Original SHA-256 in hex and absolute CURRENT path.
}

const secondPublishedTitle = "Fixture Track Two"

// Call after the single-publication replay and review assertions.
func prepareSecondPublishedTrack(t *testing.T, ctx context.Context, fixture analysisDispatchFixture) [2]publishedEditionPosition {
	db := fixture.database
	first := publishedEditionPosition{LocationID: fixture.track.ID, WorkID: fixture.work.ID}
	var association uuid.UUID
	var relative string
	if err := db.NewRaw(`SELECT r.release_id,r.id,r.track_id,r.recording_id,p.generation,p.relative_path,
		encode(p.source_sha256,'hex'),p.source_probe_result_id,s.id
		FROM track_publication p JOIN release_track r ON r.id=p.position_id
		JOIN track_source s ON s.track_id=r.track_id AND s.media_variant_id=p.source_sha256
		JOIN source_analysis_step step ON step.success_probe_result_id=p.source_probe_result_id
		WHERE step.work_id=? AND step.step='probe' AND s.decision_method='automatic'`, first.WorkID).
		Scan(ctx, &first.ReleaseID, &first.PositionID, &first.TrackID, &first.RecordingID, &first.Generation,
			&relative, &first.SHA256, &first.ProbeID, &association); err != nil {
		t.Fatal(err)
	}
	root, ok, err := fixture.registry.GetOutputDirectory(ctx)
	if err != nil || !ok {
		t.Fatalf("M18 output directory: %v", err)
	}
	first.Path = filepath.Join(root, filepath.FromSlash(relative))
	// Retain the release_mbid clear from the cover scenario. The binding
	// must follow the winning edition even though its tag stays absent.
	authority, err := fixture.setup.ReadPositionSourceAuthority(ctx, first.PositionID)
	if err != nil {
		t.Fatal(err)
	}
	if authority == nil {
		grantMatchingMovePredecessorSource(t, ctx, fixture, association, first.PositionID)
	} else if authority.Mode != "automatic" || authority.SourceLocationID != first.LocationID || authority.MediaVariantID.String() != first.SHA256 {
		t.Fatalf("unexpected first CURRENT authority: %+v", authority)
	}

	tags := map[string][]string{
		"TITLE": {secondPublishedTitle}, "ARTIST": {"Fixture Artist"}, "ALBUM": {"Fixture Album"},
		"DISCNUMBER": {"1"}, "TRACKNUMBER": {"2"},
	}
	other := analyzeSecondPublishedTrack(t, ctx, fixture, tags)
	second := publishedEditionPosition{
		ReleaseID: first.ReleaseID, PositionID: uuid.New(), TrackID: uuid.New(), RecordingID: uuid.New(),
		LocationID: other.track.ID, WorkID: other.work.ID, SHA256: other.requireLinkedVariant(t, ctx).String(),
	}
	if second.SHA256 == first.SHA256 {
		t.Fatal("M18 sources share a digest")
	}
	if err := db.NewRaw(`WITH recording AS (
		INSERT INTO local_recording(id,title) VALUES (?,?) RETURNING id
	), track AS (
		INSERT INTO local_track(id,title) VALUES (?,?) RETURNING id
	), credits AS (
		INSERT INTO recording_artist(recording_id,artist_id,position,name,name_join_phrase)
		SELECT recording.id,a.artist_id,a.position,a.name,a.name_join_phrase
		FROM recording,recording_artist a WHERE a.recording_id=?
	), added AS (
		INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position,displayed_number)
		SELECT ?,r.release_id,track.id,recording.id,r.medium,r.position+1,'2'
		FROM release_track r,track,recording WHERE r.id=? RETURNING track_id
	)
	INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin,source_metadata_result_id)
	SELECT ?,added.track_id,m.source_sha256,false,true,s.decision_method,s.decision_origin,m.id
	FROM added,track_source s,source_analysis_step step
	JOIN media_metadata_result m ON m.id=step.success_metadata_result_id
	WHERE s.id=? AND step.work_id=? AND step.step='metadata' AND m.source_sha256=decode(?,'hex')
	RETURNING id`, second.RecordingID, secondPublishedTitle, second.TrackID, secondPublishedTitle, first.RecordingID,
		second.PositionID, first.PositionID, uuid.New(), association, second.WorkID, second.SHA256).Scan(ctx, &association); err != nil {
		t.Fatal(err)
	}
	// The helper allocates a separate file claim and generation reservation
	// and takes the source witness from the supplied work's own probe.
	second.Path, _ = seedLocalRecheckCurrent(t, ctx, other, second.PositionID)
	tags["GENRE"] = []string{"Old"}
	writeSecondPublishedTrack(t, ctx, other, first.Path, &second, tags)
	for id, genre := range map[uuid.UUID]string{
		first.PositionID:  `{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000002","source_name":"manual","name":"Manual"}],"authority":"manual","provenance":{"kind":"manual"}}`,
		second.PositionID: `{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}`,
	} {
		if _, err := db.ExecContext(ctx, `UPDATE release_track SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
			metadata_revision=metadata_revision+1 WHERE id=?`,
			`{"version":1,"scope":"position","desired":{"genre":`+genre+`}}`, id); err != nil {
			t.Fatal(err)
		}
	}
	if second.ProbeID == first.ProbeID {
		t.Fatal("M18 sources share a probe")
	}
	grantMatchingMovePredecessorSource(t, ctx, other, association, second.PositionID)
	return [2]publishedEditionPosition{first, second}
}

func analyzeSecondPublishedTrack(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, tags map[string][]string) analysisDispatchFixture {
	const relative = "album/second.flac"
	path := filepath.Join(fixture.source, relative)
	audio, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	writeScanDispatchFile(t, path, string(audio))
	if _, err := (metadata.Writer{}).Write(ctx, path, tags, nil); err != nil {
		t.Fatal(err)
	}
	fixture.track = registerAnalysisDispatchLocation(t, ctx, fixture.database, fixture.root, relative, 1)
	fixture.work = persistence.SourceAnalysisWork{
		ID: uuid.New(), LocationID: fixture.track.ID, SourceRootID: fixture.root.ID,
		ConfiguredPath: fixture.root.ConfiguredPath, InventoryPath: fixture.root.ConfiguredPath,
		RelativePath: relative, SizeBytes: fixture.track.SizeBytes, Mtime: fixture.track.Mtime, OriginScanOperationID: uuid.New(),
	}
	if err := fixture.inventory.StoreSourceAnalysisWork(ctx, &fixture.work, []persistence.SourceAnalysisStepInput{
		{Step: persistence.SourceStepSHA256, State: "pending"},
		{Step: persistence.SourceStepProbe, State: "pending"},
		{Step: persistence.SourceStepFingerprint, State: "pending"},
	}); err != nil {
		t.Fatal(err)
	}
	// River is stopped. Deliver only this job with the native metadata reader
	// and the fixture's managed probe and fingerprint executables.
	op := fixture.startWithMetadata(t, ctx)
	stamp := deliverydiagnostic.ExecutionStamp{JobID: *op.RiverJobID, Attempt: 1}
	if err := fixture.database.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE id=? RETURNING attempted_at`, stamp.JobID).Scan(ctx, &stamp.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	previous := fixture.worker.preparer
	fixture.worker.WithPreparer(nil)
	defer fixture.worker.WithPreparer(previous)
	if err := fixture.worker.Work(deliverydiagnostic.WithExecutionStamp(ctx, stamp), &river.Job[service.SourceAnalysisJobArgs]{
		JobRow: &rivertype.JobRow{ID: stamp.JobID, Attempt: 1, AttemptedAt: &stamp.AttemptedAt, Queue: service.SourceAnalysisQueue, State: rivertype.JobStateRunning},
		Args:   service.SourceAnalysisJobArgs{OperationID: op.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if result := fixture.readOperation(t, ctx, op.ID); result.State != "succeeded" {
		t.Fatalf("M18 source analysis: %s", result.State)
	}
	if err := fixture.database.NewRaw(`UPDATE media_probe_result SET ffprobe_json=?::jsonb
		WHERE id=(SELECT success_probe_result_id FROM source_analysis_step WHERE work_id=? AND step='probe')
		RETURNING id`, matchingRecheckProbe, fixture.work.ID).Scan(ctx, new(uuid.UUID)); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func writeSecondPublishedTrack(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, firstPath string, second *publishedEditionPosition, tags map[string][]string) {
	read := func(path string) metadata.Capture {
		capture, err := (metadata.Reader{}).Read(ctx, path, metadata.ReadRequest{CoverInspection: true})
		if err != nil || capture.CoverInspection == nil || capture.CoverInspection.Cover == nil {
			t.Fatalf("read M18 CURRENT with embedded front %q: %v", path, err)
		}
		return capture
	}
	// eg.flac has both PNG and JPEG attachments. Model the same single
	// front as the first install before capturing this fixture's CURRENT.
	if err := metadata.ClearArtwork(ctx, second.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(ctx, second.Path, tags, read(firstPath).CoverInspection.Cover); err != nil {
		t.Fatal(err)
	}
	capture := read(second.Path)
	assets, err := service.ObservePublicationAssets(capture)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(second.Path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(second.Path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	ownership := persistence.PublicationCurrentOwnership{Version: 1,
		Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(sum[:])}}
	encode := func(value any) string {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if err := fixture.database.NewRaw(`UPDATE track_publication SET ownership=?::jsonb,actual_metadata=?::jsonb,
		actual_assets=?::jsonb,source_filename=?,validated_at=now()
		WHERE position_id=? AND source_sha256=decode(?,'hex') RETURNING generation,source_probe_result_id`,
		encode(ownership), encode(persistence.PublicationCommitMetadata{Version: 1, Tags: capture.Tags}), encode(assets),
		filepath.Base(fixture.track.RelativePath), second.PositionID, second.SHA256).Scan(ctx, &second.Generation, &second.ProbeID); err != nil {
		t.Fatal(err)
	}
}
