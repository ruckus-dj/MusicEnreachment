//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzTTLOutstandingBudgetPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "ttl-budget", Endpoint: "https://example.invalid", ConfigurationIdentity: "budget-config"}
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
	for range 35 {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, uuid.NewString(), now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	repo := persistence.NewSetupManagerRepository(db)
	admit := func(id string, jobID int64) *persistence.Operation {
		t.Helper()
		key := "release-lookup:" + id
		intent, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": id, "ttl_refresh": true})
		if err != nil {
			t.Fatal(err)
		}
		op := &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
		result, err := repo.AdmitMusicBrainzTTL(ctx, op, providerOperationTestInserter{jobID: jobID}, providerOperationTestArgs{}, 24*time.Hour, now, 4)
		if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
			t.Fatalf("admit %s: %+v, %v", id, result, err)
		}
		return result.Operation
	}
	list := func(tick int) []persistence.MusicBrainzTTLCandidate {
		t.Helper()
		items, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, 24*time.Hour, now.Add(time.Duration(tick)*time.Minute), 32)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	// Both releases and the direct lookup share one recording.
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
	ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, targets := range [][]string{ids[:2], ids[1:]} {
		if err := cache.EnqueueDueRecordingBrowse(ctx, client, scope, uuid.NewString(), targets); err != nil {
			t.Fatal(err)
		}
	}
	lookupID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,
		provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_recording_lookup','queued','queued','{"ttl_refresh":true}',?,?,?)`,
		lookupID, source.ID, source.ConfigurationIdentity, "recording-lookup:"+ids[1]); err != nil {
		t.Fatal(err)
	}
	if got := list(0); len(got) != 32-len(ids) {
		t.Fatalf("remaining budget with active browse: %d", len(got))
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE kind=? AND args->>'ttl'='true'`,
		(persistence.MusicBrainzCatalogEntityArgs{}).Kind()); err != nil {
		t.Fatal(err)
	}
	if got := list(0); len(got) != 31 {
		t.Fatalf("remaining budget with direct lookup alone: %d", len(got))
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET state='succeeded',stage='succeeded',finished_at=? WHERE id=?`, now, lookupID); err != nil {
		t.Fatal(err)
	}
	first := list(0)
	if len(first) != 32 {
		t.Fatalf("first tick: got %d candidates", len(first))
	}
	var operations []*persistence.Operation
	for i, candidate := range first {
		operations = append(operations, admit(candidate.MBID, int64(i+1)))
	}
	for tick := 1; tick <= 3; tick++ {
		if got := list(tick); len(got) != 0 {
			t.Fatalf("saturated tick %d: %+v", tick, got)
		}
	}
	var manualID string
	if err := db.NewRaw(`SELECT e.provider_key FROM provider_source_entity e
		WHERE e.provider_source_id=? AND NOT EXISTS (
			SELECT 1 FROM operation o WHERE o.provider_source_id=e.provider_source_id
			AND o.provider_cache_key='release-lookup:' || e.provider_key AND o.state IN ('queued','running'))
		ORDER BY e.provider_key LIMIT 1`, source.ID).Scan(ctx, &manualID); err != nil {
		t.Fatal(err)
	}
	key := "release-lookup:" + manualID
	intent, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": manualID, "ttl_refresh": true})
	if err != nil {
		t.Fatal(err)
	}
	manual := &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
		InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_metadata_ttl_hours','72')`); err != nil {
		t.Fatal(err)
	}
	fresh, err := repo.AdmitMusicBrainzTTL(ctx, manual, providerOperationTestInserter{jobID: 34}, providerOperationTestArgs{}, 24*time.Hour, now, 1)
	if err != nil || fresh.Status != persistence.MusicBrainzTTLFresh {
		t.Fatalf("live TTL fresh admission: %+v, %v", fresh, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='24' WHERE setting_name='musicbrainz_metadata_ttl_hours'`); err != nil {
		t.Fatal(err)
	}
	manualResult, err := repo.AdmitMusicBrainzTTL(ctx, manual, providerOperationTestInserter{jobID: 34}, providerOperationTestArgs{}, 24*time.Hour, now, 1)
	if err != nil || manualResult.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("manual admission at sweep capacity: %+v, %v", manualResult, err)
	}
	// A terminal failure frees capacity, but the failed key itself is cooling.
	failTTLTestOperation(t, ctx, repo, operations[0].ID, now)
	if got := list(4); len(got) != 0 {
		t.Fatalf("manual admission still occupies capacity: %+v", got)
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET state='succeeded',stage='succeeded',finished_at=? WHERE id=?`, now, manual.ID); err != nil {
		t.Fatal(err)
	}
	next := list(4)
	if len(next) != 1 || next[0].MBID == first[0].MBID {
		t.Fatalf("after terminal failure: %+v", next)
	}
	admit(next[0].MBID, 33)
	if got := list(5); len(got) != 0 {
		t.Fatalf("after refill: %+v", got)
	}
}
