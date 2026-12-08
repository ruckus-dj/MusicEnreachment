//go:build integration

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzDirectReleaseEditionTrackIdentityPostgreSQL(t *testing.T) {
	const oldRelease = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const newRelease = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const track = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const unrelatedRecording = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"

	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var changed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/ws/2/release/")
		if !ok || (id != oldRelease && id != newRelease) {
			http.NotFound(w, r)
			return
		}
		recordingID := recording
		if id == oldRelease && changed.Load() {
			recordingID = unrelatedRecording
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Edition %s","media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":%q,"number":"1","position":1,"title":"Track","recording":{"id":%q,"title":"Recording"}}]}]}`, id, id, track, recordingID)
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.LookupRelease(ctx, oldRelease); err != nil {
		t.Fatalf("fetch old edition: %v", err)
	}
	localRelease, localArtist := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Test artist')`, localArtist); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Local album')`, localRelease); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Test artist','')`, localRelease, localArtist); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method)
			SELECT provider_id,id,?,'manual' FROM provider_release WHERE provider_key=? AND provider_id=?`, localRelease, oldRelease, source.ProviderID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := fetch.LookupRelease(ctx, newRelease); err != nil {
		t.Fatalf("fetch second exact edition with shared track MBID: %v", err)
	}
	type trackRow struct {
		ReleaseKey   string    `bun:"release_key"`
		TrackID      uuid.UUID `bun:"track_id"`
		RecordingKey string    `bun:"recording_key"`
	}
	assertState := func() {
		t.Helper()
		var rows []trackRow
		err := db.NewRaw(`SELECT r.provider_key AS release_key, t.id AS track_id, rec.provider_key AS recording_key
			FROM provider_release_track t
			JOIN provider_release r ON r.id=t.release_id AND r.provider_id=t.provider_id
			JOIN provider_recording rec ON rec.id=t.recording_id
			JOIN provider_source_release_track st ON st.track_id=t.id AND st.provider_id=t.provider_id AND st.recording_id=t.recording_id
			WHERE t.provider_id=? AND st.provider_source_id=? AND st.present ORDER BY r.provider_key`, source.ProviderID, source.ID).Scan(ctx, &rows)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ReleaseKey != oldRelease || rows[1].ReleaseKey != newRelease ||
			rows[0].TrackID != musicbrainz.ReleaseTrackID(oldRelease, track) ||
			rows[1].TrackID != musicbrainz.ReleaseTrackID(newRelease, track) ||
			rows[0].TrackID == rows[1].TrackID || rows[0].RecordingKey != recording || rows[1].RecordingKey != recording {
			t.Fatalf("edition tracks: %+v", rows)
		}
		var bound string
		if err := db.NewRaw(`SELECT r.provider_key FROM provider_local_release b
			JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
			WHERE b.provider_id=? AND b.local_release_id=?`, source.ProviderID, localRelease).Scan(ctx, &bound); err != nil || bound != oldRelease {
			t.Fatalf("local binding: %q, %v", bound, err)
		}
	}
	assertState()
	before, err := fetch.CachedResponse(ctx, "release-lookup:"+oldRelease)
	if err != nil || before == nil {
		t.Fatalf("read old cached card: %+v, %v", before, err)
	}
	expireReleaseCard(t, db, oldRelease)
	changed.Store(true)
	if _, err := fetch.LookupRelease(ctx, oldRelease); err == nil {
		t.Fatal("same-edition track changing to unrelated recording unexpectedly succeeded")
	}
	assertState()
	after, err := fetch.CachedResponse(ctx, "release-lookup:"+oldRelease)
	if err != nil || after == nil || string(after.Payload) != string(before.Payload) {
		t.Fatalf("failed refresh changed old cached card: %+v, %v", after, err)
	}
}
