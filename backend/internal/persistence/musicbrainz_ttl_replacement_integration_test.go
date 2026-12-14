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

func TestMusicBrainzTTLReplacementTargetsPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "replacement", Endpoint: "https://example.invalid", ConfigurationIdentity: "replacement-config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE provider_operation_enqueue_test_job(id bigint PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	now, ttl := time.Now().UTC().Truncate(time.Microsecond), 24*time.Hour
	target, other := uuid.NewString(), uuid.NewString()
	for _, row := range []struct{ config, target string }{
		{source.ConfigurationIdentity, target}, {source.ConfigurationIdentity, target}, {"old-config", other},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO musicbrainz_lookup_issue
			(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
			VALUES (?,?,'release',?,'replacement_pending',?,?,1,1)`,
			source.ID, row.config, uuid.New(), row.target, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
		SELECT provider_source_id,?,'release',mbid::text,0,0,1,? FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? LIMIT 1`,
		provider.ID, now.Add(-2*ttl), source.ID, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	list := func() []persistence.MusicBrainzTTLCandidate {
		t.Helper()
		candidates, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now, 10)
		if err != nil {
			t.Fatal(err)
		}
		return candidates
	}
	if candidates := list(); len(candidates) != 1 || candidates[0].Kind != "release" || candidates[0].MBID != target {
		t.Fatalf("replacement candidates = %+v", candidates)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, target, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_response_cache
		(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
		VALUES (?,?,?,'{}',?,1,1,1,decode(repeat('00',32),'hex'),'old-config')`, source.ID, provider.ID, "release-lookup:"+target, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if candidates := list(); len(candidates) != 1 || candidates[0].MBID != target {
		t.Fatalf("fresh target from old configuration = %+v", candidates)
	}
	if _, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, persistence.MusicBrainzReserveTTL); err != nil || fresh {
		t.Fatalf("reserve target from old configuration: fresh=%v err=%v", fresh, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`,
		source.ConfigurationIdentity, source.ID, "release-lookup:"+target); err != nil {
		t.Fatal(err)
	}
	if candidates := list(); len(candidates) != 1 || candidates[0].MBID != target {
		t.Fatalf("pre-redirect witness candidates = %+v", candidates)
	}
	if _, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, persistence.MusicBrainzReserveTTL); err != nil || fresh {
		t.Fatalf("reserve pre-redirect witness: fresh=%v err=%v", fresh, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND provider_key=?`, now, source.ID, target); err != nil {
		t.Fatal(err)
	}
	if candidates := list(); len(candidates) != 0 {
		t.Fatalf("fresh target candidates = %+v", candidates)
	}
	if _, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, persistence.MusicBrainzReserveTTL); err != nil || !fresh {
		t.Fatalf("reserve current fresh target: fresh=%v err=%v", fresh, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE musicbrainz_lookup_issue SET observed_at=? WHERE provider_source_id=? AND mbid=(SELECT min(mbid::text)::uuid FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND configuration_identity=?)`,
		now.Add(time.Second), source.ID, source.ID, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if candidates := list(); len(candidates) != 1 || candidates[0].MBID != target {
		t.Fatalf("new redirect wave candidates = %+v", candidates)
	}
	if _, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, persistence.MusicBrainzReserveTTL); err != nil || fresh {
		t.Fatalf("reserve new redirect wave: fresh=%v err=%v", fresh, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND provider_key=?`, now.Add(time.Second), source.ID, target); err != nil {
		t.Fatal(err)
	}
	if candidates := list(); len(candidates) != 0 {
		t.Fatalf("verified redirect wave candidates = %+v", candidates)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND provider_key=?`, now.Add(-ttl), source.ID, target); err != nil {
		t.Fatal(err)
	}
	if candidates := list(); len(candidates) != 1 || candidates[0].MBID != target {
		t.Fatalf("stale target candidates = %+v", candidates)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_source_entity WHERE provider_source_id=? AND provider_key=?`, source.ID, target); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, source.ID, "release-lookup:"+target); err != nil {
		t.Fatal(err)
	}
	operation := func(id string) *persistence.Operation {
		t.Helper()
		key := "release-lookup:" + id
		intent, err := json.Marshal(map[string]any{"mbid": id, "ttl_refresh": true})
		if err != nil {
			t.Fatal(err)
		}
		return &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
	}
	client := providerOperationTestInserter{jobID: 919}
	if _, err := db.ExecContext(ctx, `UPDATE musicbrainz_lookup_issue SET configuration_identity='old-config'
		WHERE provider_source_id=? AND configuration_identity=?`, source.ID, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(target), client, providerOperationTestArgs{}, ttl, now, 4); err != nil || result.Status != persistence.MusicBrainzTTLMissing {
		t.Fatalf("stale candidate admission = %+v, %v", result, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE musicbrainz_lookup_issue SET configuration_identity=?
		WHERE provider_source_id=? AND replacement_mbid=?`, source.ConfigurationIdentity, source.ID, target); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{other, uuid.NewString()} {
		result, err := repo.AdmitMusicBrainzTTL(ctx, operation(id), client, providerOperationTestArgs{}, ttl, now, 4)
		if err != nil || result.Status != persistence.MusicBrainzTTLMissing {
			t.Fatalf("unrelated target admission = %+v, %v", result, err)
		}
	}
	result, err := repo.AdmitMusicBrainzTTL(ctx, operation(target), client, providerOperationTestArgs{}, ttl, now, 4)
	if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted || result.Operation == nil {
		t.Fatalf("target admission = %+v, %v", result, err)
	}
	reused, err := repo.AdmitMusicBrainzTTL(ctx, operation(target), client, providerOperationTestArgs{}, ttl, now, 4)
	if err != nil || reused.Status != persistence.MusicBrainzTTLReused || reused.Operation.ID != result.Operation.ID {
		t.Fatalf("target reuse = %+v, %v", reused, err)
	}
	if candidates := list(); len(candidates) != 0 {
		t.Fatalf("active target candidates = %+v", candidates)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM provider_operation_enqueue_test_job`).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("durable queue count = %d, %v", count, err)
	}
	failTTLTestOperation(t, ctx, repo, result.Operation.ID, now)
	if candidates := list(); len(candidates) != 0 {
		t.Fatalf("cooling target candidates = %+v", candidates)
	}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(target), client, providerOperationTestArgs{}, ttl, now, 4); err != nil || result.Status != persistence.MusicBrainzTTLCooling {
		t.Fatalf("cooling target admission = %+v, %v", result, err)
	}
	if _, err := db.ExecContext(ctx, testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'release',?,?,?,?,?,1)`), provider.ID, target, other, other, source.ID, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, persistence.MusicBrainzReserveTTL); err != nil || !fresh {
		t.Fatalf("reserve aliased target: fresh=%v err=%v", fresh, err)
	}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(target), client, providerOperationTestArgs{}, ttl, now.Add(2*time.Hour), 4); err != nil || result.Status != persistence.MusicBrainzTTLFresh {
		t.Fatalf("aliased target admission = %+v, %v", result, err)
	}
	candidates, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now.Add(2*time.Hour), 10)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("aliased target candidates = %+v, %v", candidates, err)
	}
}

func TestMusicBrainzTTLRotatedConfigurationAdmitsFreshTargetPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "rotation", Endpoint: "https://example.invalid", ConfigurationIdentity: "new"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	target, ordinary, before := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','new')`, nil},
		{`CREATE TABLE provider_operation_enqueue_test_job(id bigint PRIMARY KEY)`, nil},
		{`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
			VALUES (?,'new','release',?,'replacement_pending',?,?,1,1)`, []any{source.ID, uuid.New(), target, now}},
		{`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'release',?,0,0,1,?),(?,?,'release',?,0,0,1,?)`, []any{source.ID, provider.ID, target, now, source.ID, provider.ID, ordinary, now}},
		{`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,generation,fetch_order,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
			VALUES (?,?,?,1,1,1,decode(repeat('00',32),'hex'),'old')`, []any{source.ID, provider.ID, "release-lookup:" + target}},
		{`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
			VALUES (?,'new','release',?,'replacement_pending',?,?,1,1)`, []any{source.ID, uuid.New(), before, now}},
		{`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'release',?,0,0,1,?)`, []any{source.ID, provider.ID, before, now.Add(-time.Second)}},
		{`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
			VALUES (?,?,?,'{}',?,1,1,1,decode(repeat('00',32),'hex'),'new')`, []any{source.ID, provider.ID, "release-lookup:" + before, now.Add(-time.Second)}},
	} {
		if _, err := db.ExecContext(ctx, query.sql, query.args...); err != nil {
			t.Fatal(err)
		}
	}
	repo := persistence.NewSetupManagerRepository(db)
	operation := func(id string) *persistence.Operation {
		intent, err := json.Marshal(map[string]any{"mbid": id, "ttl_refresh": true})
		if err != nil {
			t.Fatal(err)
		}
		key := "release-lookup:" + id
		return &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
	}
	client := providerOperationTestInserter{jobID: 920}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(ordinary), client, providerOperationTestArgs{}, 24*time.Hour, now, 4); err != nil || result.Status != persistence.MusicBrainzTTLFresh {
		t.Fatalf("ordinary fresh admission = %+v, %v", result, err)
	}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(target), client, providerOperationTestArgs{}, 24*time.Hour, now, 4); err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("rotated fresh target admission = %+v, %v", result, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND provider_key=?`, now, source.ID, before); err != nil {
		t.Fatal(err)
	}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(before), providerOperationTestInserter{jobID: 921}, providerOperationTestArgs{}, 24*time.Hour, now, 4); err != nil || result.Status != persistence.MusicBrainzTTLFresh {
		t.Fatalf("same-time witness admission = %+v, %v", result, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND provider_key=?`, now.Add(-time.Second), source.ID, before); err != nil {
		t.Fatal(err)
	}
	if result, err := repo.AdmitMusicBrainzTTL(ctx, operation(before), providerOperationTestInserter{jobID: 921}, providerOperationTestArgs{}, 24*time.Hour, now, 4); err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("pre-redirect fresh target admission = %+v, %v", result, err)
	}
}
