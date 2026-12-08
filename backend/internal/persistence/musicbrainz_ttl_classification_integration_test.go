//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzTTLDoesNotClassifyExplicitReleasePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "ttl-classification", Endpoint: "https://example.invalid", ConfigurationIdentity: "classification-config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE provider_operation_enqueue_test_job(id bigint PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	mbid := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, mbid, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	key := "release-lookup:" + mbid
	ordinaryIntent, _ := json.Marshal(map[string]any{"schema_version": 1, "mbid": mbid})
	ttlIntent, _ := json.Marshal(map[string]any{"schema_version": 1, "mbid": mbid, "ttl_refresh": true})
	newOperation := func(intent []byte, explicit bool) *persistence.Operation {
		return &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity,
			ProviderCacheKey: &key, ProviderExplicitRefresh: explicit}
	}
	repo := persistence.NewSetupManagerRepository(db)
	ordinary := newOperation(ordinaryIntent, false)
	if err := repo.CreateOperationAndEnqueue(ctx, ordinary, providerOperationTestInserter{jobID: 1}, providerOperationTestArgs{}, nil); err != nil {
		t.Fatal(err)
	}
	list := func() []persistence.MusicBrainzTTLCandidate {
		t.Helper()
		items, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, 24*time.Hour, now, 1)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	if items := list(); len(items) != 1 {
		t.Fatalf("ordinary active work blocked TTL sweep: %+v", items)
	}
	explicit := newOperation(ordinaryIntent, true)
	if err := repo.CreateOperationAndEnqueue(ctx, explicit, providerOperationTestInserter{jobID: 2}, providerOperationTestArgs{}, nil); err != nil {
		t.Fatal(err)
	}
	if persistence.IsMusicBrainzTTLOperation(explicit) || persistence.IsMusicBrainzTTLOperation(ordinary) {
		t.Fatal("ordinary or explicitly forced lookup classified as TTL")
	}
	if items := list(); len(items) != 1 {
		t.Fatalf("explicit lookup blocked TTL sweep: %+v", items)
	}
	result, err := repo.AdmitMusicBrainzTTL(ctx, newOperation(ttlIntent, false), providerOperationTestInserter{jobID: 3}, providerOperationTestArgs{}, 24*time.Hour, now, 4)
	if err != nil || result.Status == persistence.MusicBrainzTTLReused || result.Operation == nil {
		t.Fatalf("TTL admission reused ordinary work: %+v, %v", result, err)
	}
	if !persistence.IsMusicBrainzTTLOperation(result.Operation) {
		t.Fatal("typed TTL operation was not classified as TTL")
	}
	if items := list(); len(items) != 0 {
		t.Fatalf("active TTL did not consume sweep capacity: %+v", items)
	}
}
