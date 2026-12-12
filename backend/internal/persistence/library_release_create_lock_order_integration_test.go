//go:build integration

package persistence_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestStandaloneReleaseLocksRecordingBeforeBindingPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{
		ID: uuid.New(), ProviderID: provider.ID, Namespace: "standalone-recording",
		Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config",
	}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	repository := persistence.NewLibraryRepository(db)
	request := persistence.LibraryReleaseCreateRequest{
		Title:         "Release",
		NewArtists:    []persistence.LibraryReleaseCreateArtist{{Key: "artist", Name: "Artist"}},
		NewRecordings: []persistence.LibraryReleaseCreateRecording{{Key: "recording", Title: "Recording"}},
		Credits: []persistence.LibraryReleaseCreateCredit{{
			ArtistRef: persistence.LibraryReleaseCreateArtistRef{Kind: "new", Key: "artist"}, CreditName: "Artist",
		}},
		Media: []persistence.LibraryReleaseCreateMedium{{
			Key: "medium", Positions: []persistence.LibraryReleaseCreatePosition{{
				Key: "position", Title: "Track", DisplayedNumber: "1",
				RecordingRef: &persistence.LibraryReleaseCreateRecordingRef{Kind: "new", Key: "recording"},
			}},
		}},
	}
	seed, err := repository.CreateStandaloneRelease(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	localID, providerID, key := *seed.Positions[0].RecordingID, uuid.New(), uuid.NewString()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Recording')`, providerID, provider.ID, key)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,authority,fetch_order)
		VALUES (?,?,'recording',?,'Recording',3,1)`, source.ID, provider.ID, key)
	exec(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method)
		VALUES (?,?,?,'manual')`, provider.ID, providerID, localID)

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var pid int
	if err := holder.NewRaw(`SELECT pg_backend_pid() FROM local_recording WHERE id=? FOR UPDATE`, localID).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	request.NewRecordings = nil
	request.Media[0].Positions[0].RecordingRef = &persistence.LibraryReleaseCreateRecordingRef{
		Kind: "provider", ProviderID: provider.ID, ProviderSourceID: source.ID,
		ProviderRecordingID: providerID, ConfigurationIdentity: source.ConfigurationIdentity,
	}
	done := make(chan error, 1)
	go func() {
		_, err := repository.CreateStandaloneRelease(ctx, request)
		done <- err
	}()
	assertPostgresLockWait(t, ctx, db, pid)
	if _, err := holder.ExecContext(ctx, `SELECT local_recording_id FROM provider_local_recording
		WHERE provider_id=? AND provider_recording_id=? FOR UPDATE NOWAIT`, provider.ID, providerID); err != nil {
		t.Fatalf("release create held the binding before locking the recording: %v", err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
