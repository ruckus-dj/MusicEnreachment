//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestProviderDiscographyBusyDeliveryImmediatelyRetryablePostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := testpostgres.OpenMigratedWithRiver(t)
	started, unblock := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(started)
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"release-count":0,"release-offset":0,"releases":[]}`))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	repo := persistence.NewSetupManagerRepository(db)
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache).WithDurableOperations(repo, nil)
	source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	contender, err := fetch.PrepareOperation(ctx, "artist_discography", artist, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	id, leaderID := contender.ID, uuid.New()
	key := "artist-discography:" + artist
	intent := fmt.Sprintf(`{"schema_version":1,"mbid":%q,"discography":true}`, artist)
	for _, entry := range []struct {
		id       uuid.UUID
		jobID    int64
		kind     string
		intent   string
		sourceID uuid.UUID
		identity string
		key      string
	}{
		{id, 123, contender.Kind, string(contender.InputSnapshot), *contender.ProviderSourceID, *contender.ProviderConfigurationIdentity, *contender.ProviderCacheKey},
		{leaderID, 124, "provider_artist_release_browse", intent, source.ID, source.ConfigurationIdentity, key},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO operation
			(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_source_id,provider_configuration_identity,provider_cache_key)
			VALUES (?,?,'queued','queued',?::jsonb,1,?,?,?,?)`,
			entry.id, entry.kind, entry.intent, entry.jobID, entry.sourceID, entry.identity, entry.key); err != nil {
			t.Fatal(err)
		}
	}
	worker := NewProviderFetchWorker(fetch, service.NewOperations(repo))
	leaderJob := &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: 124, Attempt: 1},
		Args:   service.ProviderFetchOperationArgs{OperationID: leaderID, Discography: true},
	}
	leaderDone := make(chan error, 1)
	go func() { leaderDone <- worker.Work(ctx, leaderJob) }()
	leaderReceived := false
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		if !leaderReceived {
			<-leaderDone
		}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	job := &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: 123, Attempt: 1},
		Args:   service.ProviderFetchOperationArgs{OperationID: id, Discography: true},
	}
	var snooze *river.JobSnoozeError
	followerCtx, followerCancel := context.WithTimeout(ctx, 2*time.Second)
	defer followerCancel()
	if err := worker.Work(followerCtx, job); !errors.As(err, &snooze) {
		t.Fatalf("busy delivery = %v, want snooze", err)
	}
	if snooze.Duration != time.Second {
		t.Fatalf("busy snooze = %v, want one second", snooze.Duration)
	}
	var epoch int64
	var claimed bool
	if err := db.NewRaw(`SELECT provider_execution_epoch,provider_delivery_claimed_at IS NOT NULL FROM operation WHERE id=?`, id).Scan(ctx, &epoch, &claimed); err != nil {
		t.Fatal(err)
	}
	if epoch != 2 || claimed {
		t.Fatalf("after snooze epoch=%d claimed=%v", epoch, claimed)
	}
	old := persistence.ProviderDeliveryFence{OperationID: id, Attempt: 1, RiverJobID: 123, ExecutionEpoch: 1}
	owner := persistence.ArtistDiscographyOwner{Operation: &old}
	_, _, err = cache.ClaimArtistDiscography(ctx, persistence.ArtistDiscographyKey{
		ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, ArtistMBID: artist,
	}, owner, time.Time{})
	if !errors.Is(err, persistence.ErrArtistDiscographyOwnerStale) {
		t.Fatalf("old epoch claim = %v", err)
	}
	changed, err := repo.TransitionProviderOperationForDelivery(ctx, id, 1, 123, 1, func(operation *persistence.Operation) error {
		operation.State = "succeeded"
		return nil
	})
	if err != nil || changed {
		t.Fatalf("old epoch settlement = %v, %v", changed, err)
	}
	newEpoch, acquired, err := repo.ClaimProviderOperationDelivery(ctx, id, 1, 123)
	if err != nil || !acquired || newEpoch != 3 {
		t.Fatalf("immediate new claim = %d, %v, %v", newEpoch, acquired, err)
	}
	released, err := cache.ReleaseBusyArtistDiscographyDelivery(ctx, old, key)
	if err != nil || released {
		t.Fatalf("stale release of newer claim = %v, %v", released, err)
	}
	if err := db.NewRaw(`SELECT provider_execution_epoch,provider_delivery_claimed_at IS NOT NULL FROM operation WHERE id=?`, id).Scan(ctx, &epoch, &claimed); err != nil {
		t.Fatal(err)
	}
	if epoch != newEpoch || !claimed {
		t.Fatalf("stale release changed newer claim: epoch=%d claimed=%v", epoch, claimed)
	}
	newFence := old
	newFence.ExecutionEpoch = newEpoch
	if released, err := cache.ReleaseBusyArtistDiscographyDelivery(ctx, newFence, key); err != nil || !released {
		t.Fatalf("release test claim = %v, %v", released, err)
	}
	close(unblock)
	err = <-leaderDone
	leaderReceived = true
	if err != nil {
		t.Fatalf("leader: %v", err)
	}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatalf("immediate redelivery: %v", err)
	}
	operation, err := repo.GetOperation(ctx, id)
	if err != nil || operation.State != "succeeded" || calls.Load() != 1 {
		t.Fatalf("redelivery operation=%+v calls=%d err=%v", operation, calls.Load(), err)
	}
	released, err = cache.ReleaseBusyArtistDiscographyDelivery(ctx, old, key)
	if err != nil || released {
		t.Fatalf("stale release = %v, %v", released, err)
	}
}
