//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzTTLCooldownSurvivesDismissalPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "cooldown", Endpoint: "https://example.invalid", ConfigurationIdentity: "cooldown-config"}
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
	id := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, id, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	key := "release-lookup:" + id
	intent, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": id, "ttl_refresh": true})
	if err != nil {
		t.Fatal(err)
	}
	newOperation := func() *persistence.Operation {
		return &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
	}
	repo := persistence.NewSetupManagerRepository(db)
	op := newOperation()
	result, err := repo.AdmitMusicBrainzTTL(ctx, op, providerOperationTestInserter{jobID: 1}, providerOperationTestArgs{}, 24*time.Hour, now, 4)
	if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("admit: %+v, %v", result, err)
	}
	failTTLTestOperation(t, ctx, repo, op.ID, now)
	_, err = repo.RetryOperationAndEnqueue(ctx, op.ID, providerOperationTestInserter{jobID: 2}, providerOperationTestArgs{}, nil)
	if !errors.Is(err, persistence.ErrMusicBrainzTTLCooling) {
		t.Fatalf("retry during cooldown: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_ttl_cooldown SET cooldown_until=? WHERE provider_source_id=?`, now.Add(-time.Second), source.ID); err != nil {
		t.Fatal(err)
	}
	sibling := newOperation()
	result, err = repo.AdmitMusicBrainzTTL(ctx, sibling, providerOperationTestInserter{jobID: 2}, providerOperationTestArgs{}, 24*time.Hour, now, 4)
	if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("admit sibling: %+v, %v", result, err)
	}
	retried, err := repo.RetryOperationAndEnqueue(ctx, op.ID, providerOperationTestInserter{jobID: 3}, providerOperationTestArgs{}, nil)
	if err != nil || retried.ID != sibling.ID {
		t.Fatalf("retry should reuse sibling: %+v, %v", retried, err)
	}
	failTTLTestOperation(t, ctx, repo, sibling.ID, now)
	if err := repo.DismissOperation(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.DismissOperation(ctx, sibling.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, id); err != nil {
		t.Fatal(err)
	}
	result, err = repo.AdmitMusicBrainzTTL(ctx, newOperation(), providerOperationTestInserter{jobID: 3}, providerOperationTestArgs{}, 24*time.Hour, now, 1)
	if err != nil || result.Status != persistence.MusicBrainzTTLCooling {
		t.Fatalf("missing after dismissal: %+v, %v", result, err)
	}
	result, err = repo.AdmitMusicBrainzTTL(ctx, newOperation(), providerOperationTestInserter{jobID: 4}, providerOperationTestArgs{}, 24*time.Hour, now.Add(time.Hour), 1)
	if err != nil || result.Status != persistence.MusicBrainzTTLMissing {
		t.Fatalf("missing after cooldown: %+v, %v", result, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_musicbrainz_ttl_cooldown WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, id, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	orphan := newOperation()
	result, err = repo.AdmitMusicBrainzTTL(ctx, orphan, providerOperationTestInserter{jobID: 5}, providerOperationTestArgs{}, 24*time.Hour, now, 4)
	if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("admit orphan: %+v, %v", result, err)
	}
	captured, err := repo.GetOperation(ctx, orphan.ID)
	if err != nil {
		t.Fatal(err)
	}
	stale := *captured
	stale.ProviderExecutionEpoch++
	changed, err := repo.FailInterruptedMusicBrainzTTL(ctx, &stale, "interrupted")
	if err != nil || changed {
		t.Fatalf("stale orphan fence: changed=%v err=%v", changed, err)
	}
	changed, err = repo.FailInterruptedMusicBrainzTTL(ctx, captured, "interrupted")
	if err != nil || !changed {
		t.Fatalf("recover orphan: changed=%v err=%v", changed, err)
	}
	result, err = repo.AdmitMusicBrainzTTL(ctx, newOperation(), providerOperationTestInserter{jobID: 6}, providerOperationTestArgs{}, 24*time.Hour, time.Now(), 1)
	if err != nil || result.Status != persistence.MusicBrainzTTLCooling {
		t.Fatalf("orphan cooldown: %+v, %v", result, err)
	}
}
