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

func TestMusicBrainzTTLFailureDoesNotStarveDueKeysPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "ttl-fairness", Endpoint: "https://example.invalid", ConfigurationIdentity: "fairness-config"}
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
	old := []string{uuid.NewString(), uuid.NewString()}
	healthy := []string{uuid.NewString(), uuid.NewString()}
	for _, cohort := range []struct {
		ids     []string
		checked time.Time
	}{{old, now.Add(-100 * time.Hour)}, {healthy, now.Add(-30 * time.Hour)}} {
		for _, id := range cohort.ids {
			if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
				(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
				VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, id, cohort.checked); err != nil {
				t.Fatal(err)
			}
		}
	}
	repo := persistence.NewSetupManagerRepository(db)
	next := func(at time.Time) string {
		t.Helper()
		items, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, 24*time.Hour, at, 1)
		if err != nil || len(items) != 1 {
			t.Fatalf("list at %s: %+v, %v", at, items, err)
		}
		return items[0].MBID
	}
	fail := func(id string, at time.Time, jobID int64) {
		t.Helper()
		key := "release-lookup:" + id
		intent, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": id, "ttl_refresh": true})
		if err != nil {
			t.Fatal(err)
		}
		op := &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
		result, err := repo.AdmitMusicBrainzTTL(ctx, op, providerOperationTestInserter{jobID: jobID}, providerOperationTestArgs{}, 24*time.Hour, at, 4)
		if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
			t.Fatalf("admit %s: %+v, %v", id, result, err)
		}
		failTTLTestOperation(t, ctx, repo, op.ID, at)
	}
	first := next(now)
	fail(first, now, 1)
	second := next(now)
	if second == first || (second != old[0] && second != old[1]) {
		t.Fatalf("second old candidate = %s", second)
	}
	fail(second, now, 2)
	// At cooldown expiry both failed keys are eligible again, but newer
	// never-failed keys have been eligible longer and must run first.
	expiry := now.Add(time.Hour)
	for range healthy {
		id := next(expiry)
		if id != healthy[0] && id != healthy[1] {
			t.Fatalf("failed key %s starved healthy cohort", id)
		}
		if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, expiry, source.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	retry := next(expiry)
	if retry != first && retry != second {
		t.Fatalf("expected failed key after healthy cohort, got %s", retry)
	}
	fail(retry, expiry, 3)
	if got := next(expiry.Add(time.Hour)); got == retry || (got != first && got != second) {
		t.Fatalf("repeated failure starved other retry: %s", got)
	}
}

func failTTLTestOperation(t *testing.T, ctx context.Context, repo *persistence.SetupManagerRepository, id uuid.UUID, at time.Time) {
	t.Helper()
	op, err := repo.GetOperation(ctx, id)
	if err != nil || op.RiverJobID == nil {
		t.Fatalf("read operation for failure: %+v, %v", op, err)
	}
	changed, err := repo.TransitionProviderOperationForDelivery(ctx, id, op.Attempt, *op.RiverJobID, op.ProviderExecutionEpoch, func(current *persistence.Operation) error {
		safe := "failure"
		current.State, current.Stage, current.SafeError, current.FinishedAt = "failed", "failed", &safe, &at
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("fail TTL operation: changed=%v err=%v", changed, err)
	}
}
