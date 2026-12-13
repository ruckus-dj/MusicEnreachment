//go:build integration

package persistence_test

import (
	"errors"
	"maps"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestStandaloneReleaseRechecksOnlyChangedSharedBindingsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repository := persistence.NewLibraryRepository(db)
	cache := persistence.NewProviderCacheRepository(db)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{
		ID: uuid.New(), ProviderID: provider.ID, Namespace: "standalone-bindings",
		Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config",
	}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	providerArtistID, artistKey := uuid.New(), uuid.NewString()
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`, providerArtistID, provider.ID, artistKey)
	addProviderRecording := func() *persistence.LibraryReleaseCreateRecordingRef {
		t.Helper()
		id, key := uuid.New(), uuid.NewString()
		exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Recording')`, id, provider.ID, key)
		exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,authority,fetch_order,fields,field_evidence)
			VALUES (?,?,'recording',?,'Recording',3,1,
				jsonb_build_object('artist-credit',jsonb_build_array(jsonb_build_object('name','Artist',
					'artist',jsonb_build_object('id',?::text,'name','Artist')))),
				'{"artist-credit":{"authority":3,"fetch_order":1}}')`, source.ID, provider.ID, key, artistKey)
		return &persistence.LibraryReleaseCreateRecordingRef{
			Kind: "provider", ProviderID: provider.ID, ProviderSourceID: source.ID,
			ProviderRecordingID: id, ConfigurationIdentity: source.ConfigurationIdentity,
		}
	}
	create := func(request persistence.LibraryReleaseCreateRequest) persistence.LibraryReleaseCreateResult {
		t.Helper()
		result, err := repository.CreateStandaloneRelease(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	assertRequests := func(want map[uuid.UUID]int64) {
		t.Helper()
		var rows []struct {
			PositionID uuid.UUID
			Requested  int64
			Dirty      int64
		}
		if err := db.NewRaw(`SELECT r.position_id,r.requested_generation AS requested,COALESCE(d.generation,0) AS dirty
			FROM publication_reconciliation_request r LEFT JOIN publication_reconciliation_dirty_scope d
			ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id AND d.scope='binding_change'`).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		got := make(map[uuid.UUID]int64, len(rows))
		for _, row := range rows {
			if row.Dirty != row.Requested {
				t.Fatalf("position %s requested generation %d, binding change generation %d", row.PositionID, row.Requested, row.Dirty)
			}
			got[row.PositionID] = row.Requested
		}
		if !maps.Equal(got, want) {
			t.Fatalf("binding-change requests = %v, want %v", got, want)
		}
	}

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
	seed := create(request).Positions[0]
	sharedRecording := addProviderRecording()
	exec(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method,policy_version)
		VALUES (?,?,?,'automatic','test')`, provider.ID, sharedRecording.ProviderRecordingID, *seed.RecordingID)
	request.NewRecordings = nil
	request.Media[0].Positions[0].RecordingRef = sharedRecording
	request.Media[0].Positions = append(request.Media[0].Positions, persistence.LibraryReleaseCreatePosition{
		Key: "second-position", Title: "Track again", DisplayedNumber: "2", RecordingRef: sharedRecording,
	})
	releaseID := uuid.New()
	request.ReleaseID = &releaseID
	promotion := create(request)
	assertRequests(map[uuid.UUID]int64{seed.PositionID: 1})
	var method string
	if err := db.NewRaw(`SELECT method FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?`,
		provider.ID, sharedRecording.ProviderRecordingID).Scan(ctx, &method); err != nil || method != "manual" {
		t.Fatalf("recording binding method = %q, err = %v", method, err)
	}
	if _, err := repository.CreateStandaloneRelease(ctx, request); !errors.Is(err, persistence.ErrLibraryReleaseCreateConflict) {
		t.Fatalf("replayed release creation returned %v, want release conflict", err)
	}
	request.ReleaseID = nil
	reuse := create(request)
	assertRequests(map[uuid.UUID]int64{seed.PositionID: 1})

	// A new recording materializes its artist binding. The artist is credited
	// in the accepted projection of the existing recording as well.
	request.Media[0].Positions = request.Media[0].Positions[:1]
	request.Media[0].Positions[0].RecordingRef = addProviderRecording()
	create(request)
	afterArtistBinding := map[uuid.UUID]int64{
		seed.PositionID:                   2,
		promotion.Positions[0].PositionID: 1,
		promotion.Positions[1].PositionID: 1,
		reuse.Positions[0].PositionID:     1,
		reuse.Positions[1].PositionID:     1,
	}
	assertRequests(afterArtistBinding)
	request.Media[0].Positions[0].RecordingRef = addProviderRecording()
	create(request)
	assertRequests(afterArtistBinding)
}
