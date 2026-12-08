//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzTTLAdmissionRollbackAndBindingPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	initializeRiver(t, ctx, db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	cache := NewProviderCacheRepository(db)
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "ttl-admission", Endpoint: "https://example.invalid", ConfigurationIdentity: "ttl-first"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	now, ttl := time.Now().UTC().Truncate(time.Microsecond), 24*time.Hour
	mbid, releaseID, providerReleaseID := uuid.New(), uuid.New(), uuid.New()
	artistID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Bound release')`, releaseID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')`, releaseID, artistID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'release',?,0,0,1,?)`, []any{source.ID, provider.ID, mbid.String(), now.Add(-ttl)}},
		{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Bound release')`, []any{providerReleaseID, provider.ID, mbid.String()}},
		{`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method) VALUES (?,?,?,'manual')`, []any{provider.ID, providerReleaseID, releaseID}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewSetupManagerRepository(db)
	newOperation := func() *Operation {
		key := "release-lookup:" + mbid.String()
		return &Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot:    json.RawMessage(`{"schema_version":1,"ttl_refresh":true,"mbid":"` + mbid.String() + `"}`),
			ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
	}
	args := func(op *Operation) libraryProviderRefreshArgs { return libraryProviderRefreshArgs{OperationID: op.ID} }
	count := func(query string, arg any) int {
		t.Helper()
		var n int
		if err := db.NewRaw(query, arg).Scan(ctx, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	failed := newOperation()
	failing := &libraryProviderRefreshInserter{failAfterInsert: true}
	if _, err := repo.AdmitMusicBrainzTTL(ctx, failed, failing, args(failed), ttl, now, 4); err == nil {
		t.Fatal("expected River insert failure")
	}
	if n := count(`SELECT count(*) FROM operation WHERE id=?`, failed.ID); n != 0 {
		t.Fatalf("failed admission left %d operation rows", n)
	}
	if n := count(`SELECT count(*) FROM river_job WHERE id=?`, failing.jobID); n != 0 {
		t.Fatalf("failed admission left %d River rows", n)
	}
	retry := newOperation()
	client := new(libraryProviderRefreshInserter)
	admitted, err := repo.AdmitMusicBrainzTTL(ctx, retry, client, args(retry), ttl, now, 4)
	if err != nil || admitted.Status != MusicBrainzTTLAdmitted {
		t.Fatalf("retry after rollback = %+v, %v", admitted, err)
	}
	// A sweep admits candidates one transaction at a time: an error on the
	// next candidate rolls back that candidate, not an earlier admission.
	secondMBID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, secondMBID, now.Add(-ttl)); err != nil {
		t.Fatal(err)
	}
	second := newOperation()
	secondKey := "release-lookup:" + secondMBID
	second.ProviderCacheKey = &secondKey
	second.InputSnapshot = json.RawMessage(`{"schema_version":1,"ttl_refresh":true,"mbid":"` + secondMBID + `"}`)
	secondFailure := &libraryProviderRefreshInserter{failAfterInsert: true}
	if _, err := repo.AdmitMusicBrainzTTL(ctx, second, secondFailure, args(second), ttl, now, 4); err == nil {
		t.Fatal("expected second candidate River insert failure")
	}
	if count(`SELECT count(*) FROM operation WHERE id=?`, retry.ID) != 1 ||
		count(`SELECT count(*) FROM river_job WHERE id=?`, client.jobID) != 1 ||
		count(`SELECT count(*) FROM operation WHERE id=?`, second.ID) != 0 ||
		count(`SELECT count(*) FROM river_job WHERE id=?`, secondFailure.jobID) != 0 {
		t.Fatal("candidate failure did not preserve per-admission transaction boundaries")
	}
	// Match a real background delivery's low priority, then attempt a stale
	// foreground promotion. Neither reuse nor the priority update may escape
	// the release-binding validation.
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET priority=4 WHERE id=?`, client.jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_release SET provider_key=? WHERE id=?`, uuid.NewString(), providerReleaseID); err != nil {
		t.Fatal(err)
	}
	stale := newOperation()
	stale.MusicBrainzReleaseBinding = &MusicBrainzReleaseBinding{LocalReleaseID: releaseID, MBID: mbid.String()}
	if _, err := repo.AdmitMusicBrainzTTL(ctx, stale, client, args(stale), ttl, now, 1); !errors.Is(err, ErrMusicBrainzReleaseBindingChanged) {
		t.Fatalf("stale binding on reuse = %v, want binding changed", err)
	}
	var priority int
	if err := db.NewRaw(`SELECT priority FROM river_job WHERE id=?`, client.jobID).Scan(ctx, &priority); err != nil {
		t.Fatal(err)
	}
	if priority != 4 {
		t.Fatalf("stale binding promoted job to priority %d", priority)
	}
	snapshot := stale.InputSnapshot
	stale.InputSnapshot = nil // Legacy ordinary admission may not carry an intent.
	if _, err := repo.StartOrReuseActiveProviderOperation(ctx, stale, client, args(stale)); !errors.Is(err, ErrMusicBrainzReleaseBindingChanged) {
		t.Fatalf("ordinary reuse with stale binding = %v, want binding changed", err)
	}
	stale.InputSnapshot = snapshot
	if n := count(`SELECT count(*) FROM operation WHERE provider_cache_key=?`, *retry.ProviderCacheKey); n != 1 {
		t.Fatalf("expected only original operation, got %d", n)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_release SET provider_key=? WHERE id=?`, mbid.String(), providerReleaseID); err != nil {
		t.Fatal(err)
	}
	stale.InputSnapshot = nil
	ordinary, err := repo.StartOrReuseActiveProviderOperation(ctx, stale, client, args(stale))
	if err != nil || ordinary.ID != retry.ID {
		t.Fatalf("ordinary nil-intent reuse = %+v, %v", ordinary, err)
	}
	stale.InputSnapshot = snapshot
	promoted, err := repo.AdmitMusicBrainzTTL(ctx, stale, client, args(stale), ttl, now, 1)
	if err != nil || promoted.Status != MusicBrainzTTLReused || promoted.Operation.ID != retry.ID {
		t.Fatalf("valid binding promotion = %+v, %v", promoted, err)
	}
	if err := db.NewRaw(`SELECT priority FROM river_job WHERE id=?`, client.jobID).Scan(ctx, &priority); err != nil {
		t.Fatal(err)
	}
	if priority != 1 {
		t.Fatalf("valid binding did not promote priority: %d", priority)
	}

	// A later configuration with the same endpoint is a new identity, not
	// authority to admit work prepared under the former configuration.
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='ttl-middle' WHERE setting_name='musicbrainz_config_identity'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source SET endpoint='https://other.invalid', configuration_identity='ttl-middle' WHERE id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='ttl-aba' WHERE setting_name='musicbrainz_config_identity'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source SET endpoint=?, configuration_identity='ttl-aba' WHERE id=?`, source.Endpoint, source.ID); err != nil {
		t.Fatal(err)
	}
	old := newOperation()
	if _, err := repo.AdmitMusicBrainzTTL(ctx, old, client, args(old), ttl, now, 1); err == nil {
		t.Fatal("old configuration reused after ABA endpoint change")
	}
	if n := count(`SELECT count(*) FROM operation WHERE provider_cache_key=?`, *retry.ProviderCacheKey); n != 1 {
		t.Fatalf("stale configuration changed operation count to %d", n)
	}
	invalidSource := newOperation()
	missingID, currentIdentity := uuid.New(), "ttl-aba"
	invalidSource.ProviderSourceID = &missingID
	invalidSource.ProviderConfigurationIdentity = &currentIdentity
	if _, err := repo.AdmitMusicBrainzTTL(ctx, invalidSource, client, args(invalidSource), ttl, now, 1); err == nil {
		t.Fatal("unknown source admitted under current identity")
	}
}
