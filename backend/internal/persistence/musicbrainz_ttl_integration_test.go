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

func TestMusicBrainzTTLSweepCandidatesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "catalog", Endpoint: "https://example.invalid", ConfigurationIdentity: "ttl-test"}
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
	ttl := 24 * time.Hour
	ids := map[string]string{"artist": uuid.NewString(), "release": uuid.NewString(), "recording": uuid.NewString()}
	for kind, id := range ids {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,?,?,0,0,1,?)`, source.ID, provider.ID, kind, id, now.Add(-ttl)); err != nil {
			t.Fatal(err)
		}
	}
	discography := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?, ?,0,?,'[]','[]',1,?)`, source.ID, provider.ID, source.ConfigurationIdentity, discography, now, now.Add(-ttl)); err != nil {
		t.Fatal(err)
	}
	// Legacy and noncanonical keys must not enter the sweep.
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
		VALUES (?,?, 'artist', 'artist-search:query',0,0)`, source.ID, provider.ID); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	candidates, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 4 {
		t.Fatalf("got %d candidates, want four: %+v", len(candidates), candidates)
	}
	limited, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now, 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("bounded candidates = %+v, %v", limited, err)
	}
	fresh, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now.Add(-time.Microsecond), 10)
	if err != nil || len(fresh) != 0 {
		t.Fatalf("fresh candidates = %+v, %v", fresh, err)
	}
	key := "release-lookup:" + ids["release"]
	makeOperation := func() *persistence.Operation {
		intent, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": ids["release"], "ttl_refresh": true})
		if err != nil {
			t.Fatal(err)
		}
		return &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
	}
	client := providerOperationTestInserter{jobID: 919}
	result, err := repo.AdmitMusicBrainzTTL(ctx, makeOperation(), client, providerOperationTestArgs{}, ttl, now, 4)
	if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("admission = %+v, %v", result, err)
	}
	reused, err := repo.AdmitMusicBrainzTTL(ctx, makeOperation(), client, providerOperationTestArgs{}, ttl, now, 4)
	if err != nil || reused.Status != persistence.MusicBrainzTTLReused || reused.Operation.ID != result.Operation.ID {
		t.Fatalf("reuse = %+v, %v", reused, err)
	}
	failTTLTestOperation(t, ctx, repo, result.Operation.ID, now)
	cooling, err := repo.AdmitMusicBrainzTTL(ctx, makeOperation(), client, providerOperationTestArgs{}, ttl, now, 4)
	if err != nil || cooling.Status != persistence.MusicBrainzTTLCooling {
		t.Fatalf("cooling = %+v, %v", cooling, err)
	}
	candidates, err = repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now, 10)
	if err != nil || len(candidates) != 3 {
		t.Fatalf("cooling candidates = %+v, %v", candidates, err)
	}
	again, err := repo.AdmitMusicBrainzTTL(ctx, makeOperation(), providerOperationTestInserter{jobID: 920}, providerOperationTestArgs{}, ttl, now.Add(time.Hour), 4)
	if err != nil || again.Status != persistence.MusicBrainzTTLAdmitted || again.Operation.ID == result.Operation.ID {
		t.Fatalf("readmission after cooldown = %+v, %v", again, err)
	}
}

func TestMusicBrainzTTLArtistComponentsShareCycleBudgetPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "cycle", Endpoint: "https://example.invalid", ConfigurationIdentity: "cycle"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	artist, release := uuid.NewString(), uuid.NewString()
	for _, row := range []struct {
		kind, id string
		checked  time.Time
	}{{"artist", artist, now.Add(-48 * time.Hour)}, {"release", release, now.Add(-40 * time.Hour)}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,?,?,0,0,1,?)`, source.ID, provider.ID, row.kind, row.id, row.checked); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,0,?,'[]','[]',1,?)`, source.ID, provider.ID, source.ConfigurationIdentity, artist, now, now.Add(-30*time.Hour)); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	list := func(limit int) []persistence.MusicBrainzTTLCandidate {
		t.Helper()
		result, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, 24*time.Hour, now, limit)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	items := list(2)
	if len(items) != 2 || items[0].MBID != artist || items[0].Kind != "artist" || items[1].MBID != artist || items[1].Kind != "artist_discography" {
		t.Fatalf("cycle should share the two component slots: %+v", items)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_ttl_cooldown
		(provider_source_id,configuration_identity,operation_kind,provider_cache_key,cooldown_until)
		VALUES (?,?,'provider_artist_release_browse',?,?)`,
		source.ID, source.ConfigurationIdentity, "artist-discography:"+artist, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	items = list(2)
	if len(items) != 2 || items[0].Kind != "artist" || items[0].MBID != artist || items[1].MBID != release {
		t.Fatalf("cooling browse must not suppress or consume a slot for its card: %+v", items)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_musicbrainz_ttl_cooldown WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, now, source.ID, artist); err != nil {
		t.Fatal(err)
	}
	items = list(2)
	if len(items) != 2 || items[0].MBID != release || items[1].Kind != "artist_discography" || items[1].MBID != artist {
		t.Fatalf("fresh card must not pull browse ahead of older work: %+v", items)
	}
}
