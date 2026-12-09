//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCurrentArtistMatchingProjectionRequiresExactDirectCardsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "current-artist", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	releaseID, releaseKey := uuid.New(), uuid.NewString()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'release')`, releaseID, provider.ID, releaseKey)
	const trackCount = 54
	var lastRecording string
	tracks := make([]map[string]any, 0, trackCount)
	saveRecording := func(key string, direct bool) {
		t.Helper()
		evidence := `{}`
		if direct {
			evidence = `{"__direct_recording_lookup":{"authority":3,"fetch_order":1},
				"name":{"authority":3,"fetch_order":1},"title":{"authority":3,"fetch_order":1}}`
		}
		exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order)
			VALUES (?,?,'recording',?,'direct title','{"title":"direct title"}',?::jsonb,3,1)
			ON CONFLICT (provider_source_id,entity_kind,provider_key) DO UPDATE SET field_evidence=EXCLUDED.field_evidence`,
			source.ID, provider.ID, key, evidence)
	}
	for i := range trackCount {
		recordingID, recordingKey, trackID := uuid.New(), uuid.NewString(), uuid.New()
		lastRecording = recordingKey
		exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'registry')`, recordingID, provider.ID, recordingKey)
		exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,?,?)`,
			trackID, provider.ID, releaseID, recordingID, i, fmt.Sprint(i+1))
		exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order)
			VALUES (?,?,?,?,?,0,?,?,3,1)`, source.ID, provider.ID, trackID, releaseID, recordingID, i, fmt.Sprint(i+1))
		tracks = append(tracks, map[string]any{
			"medium": 0, "position": i, "recording_provider_key": recordingKey,
			"recording": map[string]string{"title": "embedded"},
		})
		if i != trackCount-1 {
			saveRecording(recordingKey, true)
		}
	}
	fields, err := json.Marshal(map[string]any{
		"title": "release", "artist-credit": []string{}, "normalized_artist_credits": []string{},
		"media": []map[string]any{{}}, "normalized_tracks": tracks,
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
		VALUES (?,?,'release',?,'release',?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1}}',3,1,true)`, source.ID, provider.ID, releaseKey, string(fields))
	// Having 54 cards is not enough if one of them is outside the required set.
	saveRecording(uuid.NewString(), true)
	read := func() (ProviderMatchingSnapshot, error) {
		var projection ProviderMatchingSnapshot
		err := db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
			var err error
			projection, err = readCurrentArtistMatchingProjection(ctx, tx, source, []string{releaseKey})
			return err
		})
		return projection, err
	}
	if _, err := read(); !errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		t.Fatalf("missing required card: %v", err)
	}
	saveRecording(lastRecording, false)
	if _, err := read(); !errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		t.Fatalf("embedded-only required card: %v", err)
	}
	saveRecording(lastRecording, true)
	before, err := read()
	if err != nil {
		t.Fatal(err)
	}
	if got := before.Releases[0].Tracks[trackCount-1].TrackTitle; got != "direct title" {
		t.Fatalf("matching title = %q", got)
	}
	// The domain reader has no cache row or delivery to authenticate. It also
	// reads a new value when called again rather than following an older view.
	exec(`UPDATE provider_source_entity SET name='updated title',fields='{"title":"updated title"}'
		WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source.ID, lastRecording)
	after, err := read()
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Releases[0].Tracks[trackCount-1].TrackTitle; got != "updated title" {
		t.Fatalf("matching title after edit = %q", got)
	}
	if got := before.Releases[0].Tracks[trackCount-1].TrackTitle; got != "direct title" {
		t.Fatalf("detached projection was mutated: %q", got)
	}
}
