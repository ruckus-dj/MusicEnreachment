//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCanonicalMatchingSnapshotDependencies(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "canonical-snapshot", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	releaseKey := "10000000-0000-4000-8000-000000000001"
	recordingKey := "10000000-0000-4000-8000-000000000002"
	releaseID, recordingID, trackID := uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Registry release')`, releaseID, provider.ID, releaseKey)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Registry recording')`, recordingID, provider.ID, recordingKey)
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,0,'1')`, trackID, provider.ID, releaseID, recordingID)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',3,1)`, source.ID, provider.ID, trackID, releaseID, recordingID)
	fields := `{"title":"Canonical release","artist-credit":[],"normalized_artist_credits":[],"media":[{}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"title":"Embedded track"}}]}`
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at) VALUES (?,?,'release',?,'Canonical release',?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1}}',3,1,true,1,now())`, source.ID, provider.ID, releaseKey, fields)
	// A provisional recording must not leak into the canonical track.
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,authority,fetch_order) VALUES (?,?,'recording',?,'Provisional','{"title":"Provisional"}',1,1)`, source.ID, provider.ID, recordingKey)
	snapshot, err := repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Releases[0].Tracks[0].TrackTitle; got != "Embedded track" {
		t.Fatalf("track title = %q", got)
	}
	deps := snapshot.CanonicalDependencies
	if deps == nil || len(deps.Entities) != 2 || !deps.Entities[0].Absent || deps.Entities[0].MBID != recordingKey || deps.Entities[1].MBID != releaseKey {
		t.Fatalf("dependencies = %+v", deps)
	}
	validate := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateMatchingCanonicalDependenciesTx(ctx, tx, *deps)
		})
	}
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_source_entity SET name='Direct',fields='{"title":"Direct"}',field_evidence='{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}',content_revision=1,last_successful_check_at=now() WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source.ID, recordingKey)
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("new direct recording did not invalidate absence: %v", err)
	}
	snapshot, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err != nil || snapshot.Releases[0].Tracks[0].TrackTitle != "Direct" {
		t.Fatalf("direct recording: %+v, %v", snapshot, err)
	}
	exec(`UPDATE provider_source_entity SET field_evidence='{}' WHERE provider_source_id=? AND entity_kind='recording'`, source.ID)
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || err.Error() != `canonical recording "`+recordingKey+`" is not direct` {
		t.Fatalf("non-direct recording: %v", err)
	}
	exec(`UPDATE provider_source_entity SET field_evidence='{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}' WHERE provider_source_id=? AND entity_kind='recording'`, source.ID)
	exec(`UPDATE provider_source_entity SET fields='{"title":"Sparse"}' WHERE provider_source_id=? AND entity_kind='release'`, source.ID)
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || err.Error() != `canonical matching release "`+releaseKey+`" is missing or incomplete` {
		t.Fatalf("sparse release: %v", err)
	}
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{"10000000-0000-4000-8000-000000000099"}, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("missing release: %v", err)
	}
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, "https://missing.example/ws/2", "config", nil, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("missing source scope: %v", err)
	}
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{"invalid"}, nil)
	if err == nil || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("invalid key classified as unavailable: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(cancelled, source.Endpoint, "config", nil, nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("cancelled database read classified as unavailable: %v", err)
	}
	exec(`ALTER TABLE provider_source_entity RENAME TO provider_source_entity_unavailable`)
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err == nil || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("database error classified as unavailable: %v", err)
	}
}
