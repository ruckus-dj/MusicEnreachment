//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const pendingGraphTestIdentity = "ecea501d-97b9-4bab-9eb3-a77dffe87c23"
const pendingGraphMusicBrainzWebsite = "https://musicbrainz.example"
const pendingGraphTestReleaseKey = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

type pendingGraphFixture struct {
	f          publicationExecutionFixture
	repo       *SetupManagerRepository
	cache      *ProviderCacheRepository
	source     ProviderSource
	release    uuid.UUID
	position   uuid.UUID
	guard      PendingPublicationUpdate
	witness    *PublicationReconciliationNoop
	releaseKey string
}

func pendingGraphAuthorityGraph(t *testing.T) ProviderGraph {
	t.Helper()
	graph := publicationProviderTagAuthorityGraph()
	var fields map[string]any
	if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
		t.Fatal(err)
	}
	fields["id"] = pendingGraphTestReleaseKey
	var err error
	graph.Entities[0].Fields, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	graph.Entities[0].FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 3}
	graph.Entities[0].FieldEvidence["normalized_artist_credits"] = catalogdb.FieldEvidence{Authority: 3}
	return graph
}

func preparePendingGraphFixture(t *testing.T) pendingGraphFixture {
	t.Helper()
	ctx := context.Background()
	f := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(f.db)
	if committed, err := repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("establish CURRENT publication = %v, %v", committed, err)
	}
	seedLocalNoopAuthority(t, ctx, f.db, f.guard.Epoch, f.guard.ExpectedPositionID, f.guard.CandidateGeneration)
	fixture := prepareBoundPublicationProvider(t, f)
	// Retain the source and all binding identities; withdraw only accepted graph
	// evidence so the strict binding lookup remains valid.
	if _, err := f.db.NewRaw(`UPDATE provider_source_entity SET field_evidence=field_evidence-'__tracks' WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, pendingGraphTestReleaseKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, f.guard.Epoch, []uuid.UUID{fixture.position}, []string{"publication_result_test"})
	}); err != nil {
		t.Fatal(err)
	}
	guard, err := repo.ReadPendingPublicationUpdate(ctx, f.guard.Epoch, fixture.position)
	if err != nil || guard == nil {
		t.Fatalf("read initial pending publication update = %+v, %v", guard, err)
	}
	snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, *guard)
	if err != nil || snapshot == nil || snapshot.CurrentDecision.Action != AllNoop || snapshot.CurrentDecision.Noop == nil {
		t.Fatalf("metadata-only missing-evidence baseline = %+v, %v", snapshot, err)
	}
	fixture.guard, fixture.witness = *guard, snapshot.CurrentDecision.Noop
	return fixture
}

func prepareBoundPublicationProvider(t *testing.T, f publicationExecutionFixture) pendingGraphFixture {
	t.Helper()
	ctx := t.Context()
	repo := NewSetupManagerRepository(f.db)
	position := f.guard.ExpectedPositionID
	var release uuid.UUID
	if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, position).Scan(ctx, &release); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES('musicbrainz_config_identity',?) ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphTestIdentity).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	cache := NewProviderCacheRepository(f.db)
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: pendingGraphTestIdentity, Endpoint: pendingGraphMusicBrainzWebsite + "/ws/2", ConfigurationIdentity: pendingGraphTestIdentity}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	graph := pendingGraphAuthorityGraph(t)
	artist := graph.Artists[0]
	artistEntity := graph.Entities[1]
	graph.Entities = graph.Entities[:1]
	graph.Artists[0] = ProviderArtist{ID: artist.ID, ProviderKey: artist.ProviderKey}
	ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+pendingGraphTestReleaseKey, pendingGraphTestIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: graph.Releases[0].RawSource, Graph: graph}); err != nil {
		t.Fatal(err)
	}
	artist.RawSource = json.RawMessage(`{"id":"` + artist.ProviderKey + `","name":"Artist","sort-name":"Artist"}`)
	artistEntity.RawSource = artist.RawSource
	artistEntity.Fields = artist.RawSource
	artistRefresh, err := cache.BeginRefresh(ctx, source.ID, "artist-lookup:"+artist.ProviderKey, pendingGraphTestIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{
		Ticket: artistRefresh, FetchedAt: time.Now().UTC(), Payload: artist.RawSource,
		Graph: ProviderGraph{Artists: []ProviderArtist{artist}, Entities: []ProviderSourceEntity{artistEntity}},
	}); err != nil {
		t.Fatal(err)
	}
	var providerReleaseID uuid.UUID
	if err := f.db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, provider.ID, pendingGraphTestReleaseKey).Scan(ctx, &providerReleaseID); err != nil {
		t.Fatal(err)
	}
	var localTrack uuid.UUID
	if err := f.db.NewRaw(`SELECT track_id FROM release_track WHERE id=?`, position).Scan(ctx, &localTrack); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(testpostgres.ManualBindingSQL("release", 1), provider.ID, providerReleaseID, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(testpostgres.ManualBindingSQL("track", 1), provider.ID, graph.Tracks[0].ID, localTrack).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var baselineContext *PublicationProviderTagContext
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return readPublicationProviderTagContextForPositionTx(ctx, tx, release, position, source.Endpoint, pendingGraphTestIdentity, &baselineContext)
	}); err != nil || baselineContext == nil || baselineContext.Position.ID != graph.Tracks[0].ID {
		t.Fatalf("valid accepted provider binding baseline = %+v, %v", baselineContext, err)
	}
	return pendingGraphFixture{f: f, repo: repo, cache: cache, source: source, release: release, position: position, releaseKey: pendingGraphTestReleaseKey}
}

func refreshBoundPublicationProvider(t *testing.T, ctx context.Context, fixture pendingGraphFixture, refreshedTitle string) {
	t.Helper()
	if err := fixture.cache.ApplySuccessfulResponse(ctx, boundPublicationProviderRefresh(t, ctx, fixture, refreshedTitle)); err != nil {
		t.Fatal(err)
	}
}

func boundPublicationProviderRefresh(t *testing.T, ctx context.Context, fixture pendingGraphFixture, refreshedTitle string) ProviderSuccessfulResponse {
	t.Helper()
	refresh, err := fixture.cache.BeginRefresh(ctx, fixture.source.ID, "release-lookup:"+fixture.releaseKey, pendingGraphTestIdentity)
	if err != nil {
		t.Fatal(err)
	}
	graph := pendingGraphAuthorityGraph(t)
	graph.Entities = graph.Entities[:1]
	graph.Artists[0] = ProviderArtist{ID: graph.Artists[0].ID, ProviderKey: graph.Artists[0].ProviderKey}
	graph.Releases[0].Title = refreshedTitle
	var raw map[string]any
	if err := json.Unmarshal(graph.Releases[0].RawSource, &raw); err != nil {
		t.Fatal(err)
	}
	raw["title"] = refreshedTitle
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	graph.Releases[0].RawSource = encoded
	for index := range graph.Entities {
		entity := &graph.Entities[index]
		if entity.Kind != "release" {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(entity.Fields, &fields); err != nil {
			t.Fatal(err)
		}
		fields["title"] = refreshedTitle
		entity.Fields, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		entity.Name, entity.RawSource = refreshedTitle, encoded
	}
	return ProviderSuccessfulResponse{Ticket: refresh, FetchedAt: time.Now().UTC(), Payload: encoded, Graph: graph}
}

func assertAcceptedRefreshWakesPendingGraph(t *testing.T, ctx context.Context, fixture pendingGraphFixture) {
	t.Helper()
	refreshBoundPublicationProvider(t, ctx, fixture, "Refreshed provider release")
	var requested int64
	if err := fixture.f.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`, fixture.guard.OutputEpoch, fixture.position).Scan(ctx, &requested); err != nil {
		t.Fatal(err)
	}
	pending, err := fixture.repo.ReadPendingPublicationUpdate(ctx, fixture.guard.OutputEpoch, fixture.position)
	if err != nil || pending == nil || pending.ObservedGeneration != requested {
		t.Fatalf("accepted refresh pending update = %+v, %v; requested=%d", pending, err, requested)
	}
	// Missing provider evidence cannot produce an exact metadata delta. The
	// generic graph refresh must not invent a successor, but the already-pending
	// change remains available for direct planning.
	if requested != fixture.guard.ObservedGeneration {
		t.Fatalf("generic graph refresh changed pending generation: requested=%d observed=%d", requested, fixture.guard.ObservedGeneration)
	}
	var genericOperations, genericJobs int
	if err := fixture.f.db.NewRaw(`SELECT (SELECT count(*) FROM operation WHERE kind='publication_reconcile_v1'),
		(SELECT count(*) FROM river_job WHERE kind='publication_reconcile_v1')`).Scan(ctx, &genericOperations, &genericJobs); err != nil || genericOperations != 0 || genericJobs != 0 {
		t.Fatalf("generic reconciliation operations=%d jobs=%d err=%v", genericOperations, genericJobs, err)
	}
}

func TestMusicBrainzRefreshPersistsDeltaDuringFirstPublicationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	if _, err := f.db.ExecContext(ctx, `UPDATE local_track SET metadata=jsonb_set(
		metadata,'{artist_credit_origin}','{"version":1,"kind":"provider_position"}'::jsonb,true)
		WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, f.guard.ExpectedPositionID); err != nil {
		t.Fatal(err)
	}
	fixture := prepareBoundPublicationProvider(t, f)
	const title = "Refreshed during first publication"
	refreshBoundPublicationProvider(t, ctx, fixture, title)
	if pending, err := fixture.repo.ReadPendingPublicationUpdate(ctx, f.guard.Epoch, fixture.position); err != nil || pending != nil {
		t.Fatalf("provider update should wait for first settlement: %+v, %v", pending, err)
	}
	if committed, err := fixture.repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("settle first publication = %v, %v", committed, err)
	}
	guard, err := fixture.repo.ReadPendingPublicationUpdate(ctx, f.guard.Epoch, fixture.position)
	if err != nil || guard == nil || guard.ObservedGeneration != 1 {
		t.Fatalf("settlement did not release provider update: %+v, %v", guard, err)
	}
	snapshot, err := fixture.repo.ReadPublicationReconciliationSnapshot(ctx, *guard)
	if err != nil || snapshot == nil {
		t.Fatalf("read reconciliation snapshot: %+v, %v", snapshot, err)
	}
	delta := snapshot.ProviderDelta
	if delta == nil || len(delta.AfterTags["ALBUM"]) != 1 ||
		delta.AfterTags["ALBUM"][0] != title || delta.AfterPathTokens["ALBUM_NAME"] != title {
		t.Fatalf("first publication lost accepted MusicBrainz tag/path diff: %+v", delta)
	}

	// A later refresh must not replace the Local edition or its path.
	local := uuid.New()
	if _, err := f.db.ExecContext(ctx, "INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Pinned')", local, localProviderID, fixture.releaseKey); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, testpostgres.ManualBindingSQL("release", 1), localProviderID, local, fixture.release); err != nil {
		t.Fatal(err)
	}
	if err := fixture.repo.SetMetadataEdition(ctx, fixture.release, uuid.Nil, local); err != nil {
		t.Fatal(err)
	}
	refreshBoundPublicationProvider(t, ctx, fixture, "Unselected edition")
	if _, err := fixture.repo.ReadPublicationProviderTagContextForPosition(ctx, fixture.release, fixture.position, fixture.source.Endpoint, pendingGraphTestIdentity); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("unselected provider retained tag authority: %v", err)
	}
	pending, err := fixture.repo.ReadPendingPublicationUpdate(ctx, f.guard.Epoch, fixture.position)
	if err != nil || pending == nil || pending.ObservedGeneration != guard.ObservedGeneration {
		t.Fatalf("unselected provider requested publication: %+v, %v", pending, err)
	}
}

func TestMusicBrainzRefreshIncludesConcurrentFirstPublicationBinding(t *testing.T) {
	fixture := prepareConcurrentFirstProviderRefresh(t)
	f := fixture.f
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var releaseParent, trackParent, localTrack uuid.UUID
	if err := f.db.NewRaw(`DELETE FROM provider_local_release WHERE local_release_id=? AND provider_id=? RETURNING provider_release_id`,
		fixture.release, fixture.source.ProviderID).Scan(ctx, &releaseParent); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`DELETE FROM provider_local_track WHERE provider_id=?
		AND local_track_id=(SELECT track_id FROM release_track WHERE id=?) RETURNING provider_track_id,local_track_id`,
		fixture.source.ProviderID, fixture.position).Scan(ctx, &trackParent, &localTrack); err != nil {
		t.Fatal(err)
	}
	testpostgres.SeedCatalogRevisions(t, f.db)
	binder, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = binder.Rollback() }()
	if err := insertMatchingBinding(ctx, binder, "release", fixture.source.ProviderID, releaseParent, fixture.release, "manual", nil); err != nil {
		t.Fatal(err)
	}
	if err := insertMatchingBinding(ctx, binder, "track", fixture.source.ProviderID, trackParent, localTrack, "manual", nil); err != nil {
		t.Fatal(err)
	}
	assertConcurrentFirstProviderRefresh(t, ctx, fixture, binder, "UPDATE catalog_edge_revision", "During a concurrent binding")
}

func TestMusicBrainzRefreshRecordsLatentDeltaBeforeFirstEligibility(t *testing.T) {
	fixture := prepareConcurrentFirstProviderRefresh(t)
	f := fixture.f
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// Hide FIRST eligibility before the race without changing its local
	// binding. Make FIRST visible only after the provider writer commits.
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET expected_generation=? WHERE operation_id=?`,
		uuid.New(), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	admission, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admission.Rollback() }()
	if _, err := admission.ExecContext(ctx, `UPDATE track_publication_attempt SET expected_generation=NULL WHERE operation_id=?`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	const title = "During concurrent FIRST admission"
	refreshBoundPublicationProvider(t, ctx, fixture, title)
	var latent bool
	if err := f.db.NewRaw(`SELECT requires_current FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, f.guard.Epoch, fixture.position).Scan(ctx, &latent); err != nil || !latent {
		t.Fatalf("latent metadata request=%t err=%v", latent, err)
	}
	if err := admission.Commit(); err != nil {
		t.Fatal(err)
	}
	assertFirstProviderDelta(t, ctx, fixture, title)
}

func prepareConcurrentFirstProviderRefresh(t *testing.T) pendingGraphFixture {
	t.Helper()
	f := preparePublicationResultFixture(t)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE local_track SET metadata=jsonb_set(
		metadata,'{artist_credit_origin}','{"version":1,"kind":"provider_position"}'::jsonb,true)
		WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, f.guard.ExpectedPositionID); err != nil {
		t.Fatal(err)
	}
	return prepareBoundPublicationProvider(t, f)
}

func assertConcurrentFirstProviderRefresh(t *testing.T, ctx context.Context, fixture pendingGraphFixture, owner bun.Tx, waitingQuery, title string) {
	t.Helper()
	f := fixture.f
	var blockerPID int
	if err := owner.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &blockerPID); err != nil {
		t.Fatal(err)
	}
	response := boundPublicationProviderRefresh(t, ctx, fixture, title)
	done := make(chan error, 1)
	go func() { done <- fixture.cache.ApplySuccessfulResponse(ctx, response) }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND strpos(query, ?) > 0
			AND ?=ANY(pg_blocking_pids(pid)))`, waitingQuery, blockerPID).Scan(ctx, &blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("refresh skipped the %q lock: %v", waitingQuery, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assertFirstProviderDelta(t, ctx, fixture, title)
}

func assertFirstProviderDelta(t *testing.T, ctx context.Context, fixture pendingGraphFixture, title string) {
	t.Helper()
	f := fixture.f
	if committed, err := fixture.repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("settle first publication = %v, %v", committed, err)
	}
	guard, err := fixture.repo.ReadPendingPublicationUpdate(ctx, f.guard.Epoch, fixture.position)
	if err != nil || guard == nil {
		t.Fatalf("first publication lost concurrent refresh: %+v, %v", guard, err)
	}
	snapshot, err := fixture.repo.ReadPublicationReconciliationSnapshot(ctx, *guard)
	if err != nil || snapshot == nil {
		t.Fatalf("read reconciliation snapshot: %+v, %v", snapshot, err)
	}
	delta := snapshot.ProviderDelta
	if delta == nil || len(delta.AfterTags["ALBUM"]) != 1 || delta.AfterTags["ALBUM"][0] != title {
		t.Fatalf("first publication lost accepted MusicBrainz tag diff: %+v", delta)
	}
}

func TestFirstPublicationFencesProviderOnlyArtistRefresh(t *testing.T) {
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	fixture := prepareBoundPublicationProvider(t, f)
	if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite); err != nil {
		t.Fatal(err)
	}
	graph := pendingGraphAuthorityGraph(t)
	artist := graph.Artists[0].ProviderKey
	embeddedArtist := uuid.NewString()
	if _, err := f.db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=jsonb_set(fields,
		'{normalized_tracks,0,recording,artist-credit}',jsonb_build_array(jsonb_build_object('artist',jsonb_build_object('id',?::text))))
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, embeddedArtist, fixture.source.ID, fixture.releaseKey); err != nil {
		t.Fatal(err)
	}
	var locallyBound bool
	if err := f.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider_local_artist b JOIN provider_artist a ON a.provider_id=b.provider_id AND a.id=b.provider_artist_id
		WHERE a.provider_id=? AND a.provider_key=?)`, fixture.source.ProviderID, artist).Scan(ctx, &locallyBound); err != nil || locallyBound {
		t.Fatalf("artist binding = %v, %v; fixture must exercise provider-only credits", locallyBound, err)
	}
	assertGuard := func(key string, wantConflict bool) {
		t.Helper()
		reader, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Rollback() }()
		var proof musicBrainzGraphCapture
		if err := observeFirstPublicationProjection(ctx, reader, fixture.release, fixture.position, &proof); err != nil {
			t.Fatal(err)
		}
		err = f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			writer := musicBrainzGraphCapture{sourceID: fixture.source.ID}
			if err := writer.observe(ctx, tx, "artist", key); err != nil {
				return err
			}
			return writer.advance(ctx, tx)
		})
		if err != nil {
			t.Fatal(err)
		}
		err = validatePublicationProjection(ctx, reader, &proof)
		if wantConflict && !errors.Is(err, errPublicationProjectionChanged) || !wantConflict && err != nil {
			t.Fatalf("FIRST guard for artist %q = %v; want conflict %v", key, err, wantConflict)
		}
	}
	assertGuard(artist, true)
	assertGuard(embeddedArtist, true)
	assertGuard(uuid.NewString(), false)
}

func observeFirstPublicationProjection(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, evidence *musicBrainzGraphCapture) error {
	var releaseKey string
	if err := tx.NewRaw(releaseMusicBrainzEditionQuery+`?`, releaseID).Scan(ctx, &releaseKey); err != nil && err != sql.ErrNoRows {
		return err
	}
	if releaseKey == "" {
		return nil
	}
	source, found, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil || !found {
		return err
	}
	evidence.sourceID = source.ID
	if err := evidence.observe(ctx, tx, "release", releaseKey); err != nil {
		return err
	}
	edge, err := readFirstPublicationMusicBrainzEdge(ctx, tx, source, releaseID, positionID)
	if err != nil {
		return err
	}
	var artistKeys []string
	if err := tx.NewRaw(`SELECT DISTINCT artist.provider_key FROM provider_source_release_artist_credit credit
		JOIN provider_release release ON release.provider_id=credit.provider_id AND release.id=credit.release_id
		JOIN provider_artist artist ON artist.provider_id=credit.provider_id AND artist.id=credit.artist_id
		WHERE credit.provider_source_id=? AND credit.provider_id=? AND release.provider_key=?`,
		source.ID, source.ProviderID, releaseKey).Scan(ctx, &artistKeys); err != nil {
		return err
	}
	if edge != nil {
		if err := evidence.observe(ctx, tx, "recording", edge.RecordingKey); err != nil {
			return err
		}
		var more []string
		if err := tx.NewRaw(`SELECT DISTINCT lower(credit->'artist'->>'id')
			FROM (SELECT entity.fields->'artist-credit' AS credits FROM provider_source_entity entity
				WHERE entity.provider_source_id=? AND entity.provider_id=? AND entity.entity_kind='recording' AND entity.provider_key=?
				UNION ALL
				SELECT `+providerTrackArtistCredits+` FROM provider_source_entity entity
				CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entity.fields->'normalized_tracks')='array'
					THEN entity.fields->'normalized_tracks' ELSE '[]'::jsonb END) AS track
				WHERE entity.provider_source_id=? AND entity.provider_id=? AND entity.entity_kind='release' AND entity.provider_key=?
					AND track->>'medium'=?::text AND track->>'position'=?::text
					AND lower(track->>'recording_provider_key')=?
			) position_credits
			CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(credits)='array' THEN credits ELSE '[]'::jsonb END) AS credit
			WHERE credit->'artist'->>'id' IS NOT NULL`, source.ID, source.ProviderID, edge.RecordingKey,
			source.ID, source.ProviderID, releaseKey, edge.Medium, edge.Position, edge.RecordingKey).Scan(ctx, &more); err != nil {
			return err
		}
		artistKeys = append(artistKeys, more...)
	}
	return evidence.observe(ctx, tx, "artist", artistKeys...)
}
