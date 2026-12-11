//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const pendingGraphTestIdentity = "publication-reconciliation-pending-graph"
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
	graph.Entities[0].FieldEvidence["media"] = ProviderFieldEvidence{Authority: 3}
	graph.Entities[0].FieldEvidence["normalized_artist_credits"] = ProviderFieldEvidence{Authority: 3}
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
	decision, err := repo.EvaluatePublicationReconciliationCurrent(ctx, fixture.release, *guard, fixture.source.Endpoint, pendingGraphTestIdentity)
	if err != nil || decision.Action != AllNoop || decision.Noop == nil {
		t.Fatalf("metadata-only missing-evidence baseline = %+v, %v", decision, err)
	}
	fixture.guard, fixture.witness = *guard, decision.Noop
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
	if _, err := f.db.NewRaw(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method) VALUES(?,?,?,'manual')`, provider.ID, providerReleaseID, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO provider_local_track(provider_id,provider_track_id,local_track_id,method) VALUES(?,?,?,'manual')`, provider.ID, graph.Tracks[0].ID, localTrack).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var baselineContext *PublicationProviderTagContext
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return readPublicationProviderTagContextForPositionTx(ctx, tx, release, position, source.Endpoint, pendingGraphTestIdentity, false, &baselineContext)
	}); err != nil || baselineContext == nil || baselineContext.Position.ID != graph.Tracks[0].ID {
		t.Fatalf("valid accepted provider binding baseline = %+v, %v", baselineContext, err)
	}
	return pendingGraphFixture{f: f, repo: repo, cache: cache, source: source, release: release, position: position, releaseKey: pendingGraphTestReleaseKey}
}

func refreshBoundPublicationProvider(t *testing.T, ctx context.Context, fixture pendingGraphFixture, refreshedTitle string) {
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
	if err := fixture.cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: refresh, FetchedAt: time.Now().UTC(), Payload: encoded, Graph: graph}); err != nil {
		t.Fatal(err)
	}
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
	delta, err := fixture.repo.ReadPublicationMusicBrainzDelta(ctx, *guard)
	if err != nil || delta == nil || len(delta.AfterTags["ALBUM"]) != 1 ||
		delta.AfterTags["ALBUM"][0] != title || delta.AfterPathTokens["ALBUM_NAME"] != title {
		t.Fatalf("first publication lost accepted MusicBrainz tag/path diff: %+v, %v", delta, err)
	}
}
