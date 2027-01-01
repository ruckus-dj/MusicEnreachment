//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestAcoustIDCredentialFenceWithPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSettingsRepository(database)

	registry := settings.New(repository, nil)
	read := func() settings.AcoustIDCredentials {
		t.Helper()
		c, err := registry.ReadAcoustIDCredentials(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	save := func(revision, application, user string) settings.AcoustIDCredentials {
		t.Helper()
		if err := registry.SaveAcoustIDCredentials(ctx, revision, application, user); err != nil {
			t.Fatal(err)
		}
		c := read()
		if !c.Ready() || c.ApplicationKey != application || c.UserKey != user {
			t.Fatal("verified pair was not saved atomically")
		}
		return c
	}
	const client, user = "opaque-client", "opaque-user"
	if read() != (settings.AcoustIDCredentials{}) {
		t.Fatal("expected empty initial snapshot")
	}
	if err := repository.SaveAcoustIDCredentials(ctx, "", client, ""); err == nil || read() != (settings.AcoustIDCredentials{}) {
		t.Fatal("partial initial installation accepted")
	}
	first := save("", client, user)
	if err := registry.SaveAcoustIDCredentials(ctx, first.Revision, "other-client", "other-user"); err == nil || read() != first {
		t.Fatal("both keys replaced in one edit")
	}
	if err := registry.SaveAcoustIDCredentials(ctx, "", "stale-client", user); !errors.Is(err, settings.ErrAcoustIDConfigurationChanged) {
		t.Fatal("concurrent first installation was not fenced")
	}
	sourceID, providerID := assertAcoustIDRegistration(t, ctx, database)
	cacheKey := "acoustid-lookup:fixture"
	if _, err := database.NewRaw(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,revision,generation,fetch_order)
		VALUES(?,?,?,?,now(),'accepted-response-revision',1,7)`, sourceID, providerID, cacheKey, `{"available":true,"results":[]}`).Exec(ctx); err != nil {
		t.Fatalf("seed accepted AcoustID response: %v", err)
	}

	if save(first.Revision, client, user) != first {
		t.Fatal("identical pair changed revision")
	}
	second := save(first.Revision, client, "other-user")
	if second.Revision == first.Revision {
		t.Fatal("user rotation did not advance revision")
	}
	restored := save(second.Revision, client, user)
	if restored.Revision == second.Revision || restored.Revision == first.Revision {
		t.Fatal("restoring a pair reused its previous revision")
	}
	if err := registry.SaveAcoustIDCredentials(ctx, first.Revision, "stale-client", user); !errors.Is(err, settings.ErrAcoustIDConfigurationChanged) || read() != restored {
		t.Fatal("stale probe overwrote a restored pair")
	}
	replaced := save(restored.Revision, "other-client", user)
	if replaced.Revision == restored.Revision {
		t.Fatal("client rotation did not advance revision")
	}
	secondSourceID, _ := assertAcoustIDRegistration(t, ctx, database)
	if secondSourceID != sourceID {
		t.Fatalf("source changed across key replacement: %s -> %s", sourceID, secondSourceID)
	}
	assertAcoustIDCachePayload(t, ctx, database, sourceID, cacheKey, `{"results": [], "available": true}`, "accepted-response-revision", 1, 7)

	if err := registry.DeleteAcoustIDApplicationKey(ctx); err != nil {
		t.Fatal(err)
	}
	deleted := read()
	if deleted.ApplicationKey != "" || deleted.UserKey != user || deleted.Verified || deleted.Revision == replaced.Revision || deleted.Revision == "" {
		t.Fatal("client deletion lost user key or retained proof or revision")
	}
	if err := registry.SaveAcoustIDCredentials(ctx, replaced.Revision, "other-client", "new-user"); !errors.Is(err, settings.ErrAcoustIDConfigurationChanged) || read() != deleted {
		t.Fatal("stale probe recreated deleted client")
	}
	deletedSourceID, _ := assertAcoustIDRegistration(t, ctx, database)
	if deletedSourceID != sourceID {
		t.Fatalf("source changed across key deletion: %s -> %s", sourceID, deletedSourceID)
	}
	assertAcoustIDCachePayload(t, ctx, database, sourceID, cacheKey, `{"results": [], "available": true}`, "accepted-response-revision", 1, 7)

	if err := registry.DeleteAcoustIDApplicationKey(ctx); err != nil || read() != deleted {
		t.Fatal("repeated deletion changed configuration")
	}
	if err := registry.DeleteAcoustIDUserKey(ctx); err != nil {
		t.Fatal(err)
	}
	empty := read()
	if empty.ApplicationKey != "" || empty.UserKey != "" || empty.Verified || empty.Revision == "" || empty.Revision == deleted.Revision {
		t.Fatal("deleting last key did not retain a fresh revision")
	}
}

func TestAcoustIDSameKeySaveRepairsOnlyExplicitly(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSettingsRepository(database)
	key := "opaque-inconsistent-key"
	if err := repository.SaveAcoustIDCredentials(ctx, "", key, "user"); err != nil {
		t.Fatal(err)
	}
	sourceID, providerID := assertAcoustIDRegistration(t, ctx, database)
	cacheKey := "acoustid-lookup:inconsistent-revision-fixture"
	if _, err := database.NewRaw(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,revision,generation,fetch_order)
		VALUES(?,?,?,?,now(),'accepted-before-repair',2,13)`, sourceID, providerID, cacheKey, `{"accepted":true}`).Exec(ctx); err != nil {
		t.Fatalf("seed accepted response: %v", err)
	}
	if _, err := database.NewRaw(`DELETE FROM app_setting WHERE setting_name='internal_acoustid_config_identity'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	observed, err := repository.ReadAcoustIDCredentials(ctx)
	if err != nil || observed.ApplicationKey != key || observed.UserKey != "user" || observed.Revision != "" || observed.Ready() {
		t.Fatal("missing revision was treated as ready")
	}
	var identityCount int
	if err := database.NewRaw(`SELECT count(*) FROM app_setting WHERE setting_name='internal_acoustid_config_identity'`).Scan(ctx, &identityCount); err != nil || identityCount != 0 {
		t.Fatalf("read repaired credential identity count=%d err=%v; reads must not backfill", identityCount, err)
	}

	if err := repository.SaveAcoustIDCredentials(ctx, "", key, "user"); err != nil {
		t.Fatal(err)
	}
	observed, err = repository.ReadAcoustIDCredentials(ctx)
	if err != nil || !observed.Ready() {
		t.Fatal("explicit save did not establish revision")
	}
	repairedSourceID, _ := assertAcoustIDRegistration(t, ctx, database)
	if repairedSourceID != sourceID {
		t.Fatalf("source ID changed while establishing revision: %s -> %s", sourceID, repairedSourceID)
	}
	assertAcoustIDCachePayload(t, ctx, database, sourceID, cacheKey, `{"accepted":true}`, "accepted-before-repair", 2, 13)
	var responseCount int
	if err := database.NewRaw(`SELECT count(*) FROM provider_response_cache WHERE provider_source_id=?`, sourceID).Scan(ctx, &responseCount); err != nil || responseCount != 1 {
		t.Fatalf("same-key revision establishment changed cache rows: count=%d err=%v", responseCount, err)
	}
	if err := repository.SaveAcoustIDCredentials(ctx, observed.Revision, key, "user"); err != nil {
		t.Fatal(err)
	}
	if repeated, err := repository.ReadAcoustIDCredentials(ctx); err != nil || repeated != observed {
		t.Fatal("repeat save changed repaired configuration")
	}
}

func TestAcoustIDCredentialVerificationIsAtomicWithRevision(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSettingsRepository(database)
	registry := settings.New(repository, nil)

	// Existing installations have a client, a revision and a client-only proof.
	revision := uuid.NewString()
	if _, err := database.NewRaw(`INSERT INTO app_setting(setting_name, setting_value) VALUES
		('acoustid_application_key', 'legacy-client'), ('acoustid_application_key_verified', 'true'),
		('internal_acoustid_config_identity', ?)`, revision).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	checkRuntime := func(user, verified bool) {
		t.Helper()
		runtime, err := registry.ReadRuntimeSettings(ctx)
		if err != nil || !runtime.HasAcoustIDApplicationKey || runtime.HasAcoustIDUserKey != user || runtime.AcoustIDKeysVerified != verified {
			t.Fatal("unexpected AcoustID runtime flags")
		}
		snapshot, err := repository.GetRuntimeSettingsValues(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range snapshot.Values {
			if name == settings.AcoustIDApplicationKey || name == settings.AcoustIDUserKey || value == "legacy-client" || value == "personal-user" {
				t.Fatal("runtime values exposed AcoustID credentials")
			}
		}
	}
	checkRuntime(false, false)
	legacy, err := registry.ReadAcoustIDCredentials(ctx)
	if err != nil || legacy.Verified || legacy.ApplicationKey != "legacy-client" || legacy.Revision != revision {
		t.Fatal("legacy client or verification handled incorrectly")
	}
	if err := registry.SaveAcoustIDCredentials(ctx, revision, legacy.ApplicationKey, "personal-user"); err != nil {
		t.Fatal(err)
	}
	checkRuntime(true, true)
	pair, err := registry.ReadAcoustIDCredentials(ctx)
	if err != nil || !pair.Ready() || pair.Revision == revision {
		t.Fatal("adding the personal key did not establish a new verified revision")
	}
	if _, err := database.NewRaw(`DELETE FROM app_setting WHERE setting_name='acoustid_keys_verified'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	checkRuntime(true, false)
	if err := registry.SaveAcoustIDCredentials(ctx, pair.Revision, pair.ApplicationKey, pair.UserKey); err != nil {
		t.Fatal(err)
	}
	if verified, err := registry.ReadAcoustIDCredentials(ctx); err != nil || verified != pair {
		t.Fatal("reverification changed the pair revision")
	}
	if err := registry.DeleteAcoustIDUserKey(ctx); err != nil {
		t.Fatal(err)
	}
	checkRuntime(false, false)
	if remaining, err := registry.ReadAcoustIDCredentials(ctx); err != nil || remaining.ApplicationKey != legacy.ApplicationKey ||
		remaining.UserKey != "" || remaining.Verified || remaining.Revision == pair.Revision {
		t.Fatal("user deletion lost client or retained proof or revision")
	}
}

func assertAcoustIDRegistration(t *testing.T, ctx context.Context, database *bun.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	const endpoint = "https://api.acoustid.org/v2/lookup"
	var sourceID, providerID uuid.UUID
	var identity, namespace string
	var count int
	err := database.NewRaw(`SELECT source.id,source.provider_id,source.configuration_identity,source.namespace FROM provider_source AS source
		JOIN provider ON provider.id = source.provider_id
		WHERE provider.code = 'acoustid' AND source.endpoint = ?`, endpoint).Scan(ctx, &sourceID, &providerID, &identity, &namespace)
	namespaceHash := sha256.Sum256([]byte(endpoint))
	wantNamespace := "acoustid:" + hex.EncodeToString(namespaceHash[:])
	if err != nil || identity != "acoustid-official-v1" || namespace != wantNamespace {
		t.Fatalf("AcoustID source = (%s,%s,%q,%q), err=%v", sourceID, providerID, identity, namespace, err)
	}
	if err := database.NewRaw(`SELECT count(*) FROM provider_source WHERE provider_id=? AND endpoint=?`, providerID, endpoint).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("AcoustID sources for official endpoint = %d, err=%v; want exactly one", count, err)
	}
	return sourceID, providerID
}

func assertAcoustIDCachePayload(t *testing.T, ctx context.Context, database *bun.DB, sourceID uuid.UUID, cacheKey, wantPayload, wantRevision string, wantGeneration, wantOrder int64) {
	t.Helper()
	var payload, revision string
	var generation, fetchOrder int64
	if err := database.NewRaw(`SELECT payload::text,revision,generation,fetch_order FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, sourceID, cacheKey).Scan(ctx, &payload, &revision, &generation, &fetchOrder); err != nil {
		t.Fatalf("read accepted AcoustID cache state: %v", err)
	}
	var wantJSON, gotJSON any
	if err := json.Unmarshal([]byte(wantPayload), &wantJSON); err != nil {
		t.Fatalf("decode expected accepted payload: %v", err)
	}
	if err := json.Unmarshal([]byte(payload), &gotJSON); err != nil {
		t.Fatalf("decode accepted cache payload: %v", err)
	}
	if !reflect.DeepEqual(gotJSON, wantJSON) || revision != wantRevision || generation != wantGeneration || fetchOrder != wantOrder {
		t.Fatalf("accepted AcoustID cache state = (%q,%q,%d,%d); want (%q,%q,%d,%d)", payload, revision, generation, fetchOrder, wantPayload, wantRevision, wantGeneration, wantOrder)
	}
}
