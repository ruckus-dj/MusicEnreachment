//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type rejectDiscographyHTTP struct{ calls atomic.Int64 }

func (transport *rejectDiscographyHTTP) RoundTrip(*http.Request) (*http.Response, error) {
	transport.calls.Add(1)
	return nil, fmt.Errorf("unexpected provider HTTP request")
}

func TestMatchingDiscographyRedeliveryReplaysCapturedReceiptPostgreSQL(t *testing.T) {
	run := prepareAutomaticArtistDeliveryWithSetup(t, json.RawMessage(`{"count":0,"offset":0,"artists":[]}`), false,
		func(ctx context.Context, db *bun.DB, fixture *incomingMatchFixture) {
			identity := uuid.NewString()
			if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity=? WHERE id=?`, identity, fixture.source).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, identity).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		})
	ctx, db := run.ctx, run.db
	var source struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		Identity   string    `bun:"configuration_identity"`
		Endpoint   string    `bun:"endpoint"`
	}
	if err := db.NewRaw(`SELECT provider_id,configuration_identity,endpoint FROM provider_source WHERE id=?`, run.source.source).Scan(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	artist := uuid.NewString()
	key := "artist-discography:" + artist
	input := json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q,"discography":true}`, artist))
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_artist_release_browse", State: "queued", Stage: "queued",
		InputSnapshot: input, Attempt: 1, ProviderSourceID: &run.source.source,
		ProviderID: &source.ProviderID, ProviderConfigurationIdentity: &source.Identity,
		ProviderEndpoint: source.Endpoint, ProviderCacheKey: &key,
	}
	client := openScanEnqueueRiver(t, db)
	args := service.ProviderFetchOperationArgs{OperationID: operation.ID, Discography: true}
	if err := run.repository.CreateOperationAndEnqueue(ctx, operation, client, args, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
		run.admission.OriginalRunID, operation.ID, key).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *operation.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(ctx, operation.ID, 1, *operation.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim: %t %v", claimed, err)
	}
	if changed, err := run.repository.TransitionProviderOperationForDelivery(ctx, operation.ID, 1, *operation.RiverJobID, epoch, func(op *persistence.Operation) error {
		op.State, op.Stage = "running", "fetching"
		return nil
	}); err != nil || !changed {
		t.Fatalf("start: %t %v", changed, err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,0,now(),'[]','[]',1,now())`, run.source.source, source.ProviderID, source.Identity, artist).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshotKey := persistence.ArtistDiscographyKey{ProviderSourceID: run.source.source, ConfigurationIdentity: source.Identity, ArtistMBID: artist}
	snapshot, err := run.cache.ReadArtistDiscography(ctx, snapshotKey)
	if err != nil || snapshot == nil {
		t.Fatalf("read catalog: %v", err)
	}
	fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: 1, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch}
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, fence, persistence.ArtistDiscographySnapshot{Key: snapshotKey}); err == nil {
		t.Fatal("uncaptured key-only snapshot was accepted")
	}
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, fence, *snapshot); err != nil {
		t.Fatalf("capture original catalog: %v", err)
	}
	wrongKey := snapshotKey
	wrongKey.ArtistMBID = uuid.NewString()
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, fence, persistence.ArtistDiscographySnapshot{Key: wrongKey}); err == nil {
		t.Fatal("replay accepted a different artist")
	}
	staleFence := fence
	staleFence.ExecutionEpoch++
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, staleFence, persistence.ArtistDiscographySnapshot{Key: snapshotKey}); err == nil {
		t.Fatal("replay accepted a stale delivery fence")
	}
	release := uuid.NewString()
	hints, err := json.Marshal([]persistence.ArtistDiscographyReleaseHint{{ReleaseID: release}})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := json.Marshal([]string{release})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE provider_artist_discography SET release_count=1,release_mbids=?::jsonb,release_hints=?::jsonb,content_revision=2
		WHERE provider_source_id=? AND artist_mbid=?`, string(keys), string(hints), run.source.source, artist).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	transport := &rejectDiscographyHTTP{}
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil)
	fetch := service.NewProviderFetchService(registry, factory, run.cache).WithDurableOperations(run.repository, client)
	worker := jobs.NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(run.repository, client))
	if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{JobRow: &rivertype.JobRow{ID: *operation.RiverJobID, Attempt: 1}, Args: args}); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	settled, err := run.repository.GetOperation(ctx, operation.ID)
	if err != nil || settled.State != "succeeded" || settled.Stage != "provider_result_reused" || transport.calls.Load() != 0 {
		t.Fatalf("redelivery state=%+v HTTP=%d err=%v", settled, transport.calls.Load(), err)
	}
	receipt, err := run.repository.GetMatchingArtistResponse(ctx, run.admission.OriginalRunID, operation.ID)
	if err != nil || receipt == nil {
		t.Fatalf("read settled receipt: %+v %v", receipt, err)
	}
	var saved persistence.ArtistDiscographySnapshot
	if err := json.Unmarshal(receipt.Payload, &saved); err != nil || saved.ContentRevision != 1 || len(saved.ReleaseKeys) != 0 {
		t.Fatalf("receipt changed: %+v %v", saved, err)
	}
}
