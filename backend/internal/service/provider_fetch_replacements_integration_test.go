//go:build integration

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzReplacementRetainsExactPositionsAndCurrentPostgreSQL(t *testing.T) {
	const old = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const target = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const third = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const firstTrack = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	const secondTrack = "ffffffff-ffff-4fff-8fff-ffffffffffff"

	for _, conflict := range []bool{false, true} {
		name := "same_native_positions_uppercase_target"
		if conflict {
			name = "target_positions_swapped"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx := t.Context()
			var redirected atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key, ok := strings.CutPrefix(r.URL.Path, "/ws/2/release/")
				if !ok || (key != old && key != target && key != third) {
					t.Errorf("unexpected MusicBrainz request: %s", r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if redirected.Load() && key != target {
					w.Header().Set("Location", "/ws/2/release/"+target)
					w.WriteHeader(http.StatusMovedPermanently)
					return
				}
				track1, track2 := firstTrack, secondTrack
				if key == target && conflict {
					track1, track2 = track2, track1
				}
				wireID := key
				if key == target && !conflict {
					wireID = strings.ToUpper(key)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":%q,"title":"MusicBrainz edition","media":[{"position":1,"track-count":2,"track-offset":0,"tracks":[
					{"id":%q,"position":1,"number":"1","title":"One","recording":{"id":%q,"title":"Shared"}},
					{"id":%q,"position":2,"number":"2","title":"Two","recording":{"id":%q,"title":"Shared"}}
				]}]}`, wireID, track1, recording, track2, recording)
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
			for _, mbid := range []string{old, third} {
				if _, err := fetch.LookupRelease(ctx, mbid); err != nil {
					t.Fatalf("fetch old %s: %v", mbid, err)
				}
			}
			releaseID, artistID, recordingID := uuid.New(), uuid.New(), uuid.New()
			positionID := uuid.New()
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				for _, statement := range []struct {
					query string
					args  []any
				}{
					{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{artistID}},
					{`INSERT INTO local_release(id,title) VALUES (?,'Local album')`, []any{releaseID}},
					{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')`, []any{releaseID, artistID}},
					{`INSERT INTO local_recording(id,title) VALUES (?,'Local recording')`, []any{recordingID}},
					{testpostgres.BindingSQL("release", `SELECT provider_id,id,?,'manual',NULL FROM provider_release WHERE provider_id=? AND provider_key=?`), []any{releaseID, source.ProviderID, old}},
					{testpostgres.BindingSQL("recording", `SELECT provider_id,id,?,'manual',NULL FROM provider_recording WHERE provider_id=? AND provider_key=?`), []any{recordingID, source.ProviderID, recording}},
				} {
					if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
						return err
					}
				}
				for i, mbid := range []string{firstTrack, secondTrack} {
					trackID, posID := uuid.New(), uuid.New()
					if i == 0 {
						posID = positionID
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title,metadata)
						VALUES (?,'Manual title','{"manual_fixture":true}')`, trackID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
						INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position)
						VALUES (?,?,?,?,0,?) RETURNING release_id, medium
					), fixture_medium AS (
						INSERT INTO release_medium(release_id,medium)
						SELECT DISTINCT release_id, medium FROM fixture_position
						ON CONFLICT (release_id,medium) DO NOTHING
					) SELECT 1 FROM fixture_position`, posID, releaseID, trackID, recordingID, i); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, testpostgres.ManualBindingSQL("track", 1), source.ProviderID, musicbrainz.ReleaseTrackID(old, mbid), trackID); err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication
					(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
					VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'old/track.flac','{}','{}','{}','{}',1,now())`, positionID, uuid.New(), uuid.New())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			testpostgres.SeedCatalogRevisions(t, db)
			readCurrent := func() string {
				t.Helper()
				var value string
				if err := db.NewRaw(`SELECT to_jsonb(p)::text FROM track_publication p WHERE position_id=?`, positionID).Scan(ctx, &value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			current := readCurrent()

			redirected.Store(true)
			for _, mbid := range []string{old, third} {
				expireReleaseCard(t, db, mbid)
				var redirect *musicbrainz.EntityReplacementError
				if _, err := fetch.LookupRelease(ctx, mbid); !errors.As(err, &redirect) || redirect.ToMBID != target {
					t.Fatalf("expected replacement from %s: %v", mbid, err)
				}
			}
			reconcile := func() {
				t.Helper()
				if err := cache.ReconcileMusicBrainzReplacements(ctx, source, time.Now().Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			reconcile() // A redirect alone cannot change any local binding.
			if _, err := fetch.LookupRelease(ctx, target); err != nil {
				t.Fatalf("verify target lookup: %v", err)
			}
			reconcile()
			reconcile()

			wantMBID := target
			if conflict {
				wantMBID = old
			}
			var linked, method string
			if err := db.NewRaw(`SELECT p.provider_key,b.method FROM provider_local_release b
				JOIN provider_release p ON (p.id,p.provider_id)=(b.provider_release_id,b.provider_id)
				WHERE b.local_release_id=?`, releaseID).Scan(ctx, &linked, &method); err != nil || linked != wantMBID || method != "manual" {
				t.Fatalf("release binding = %s/%s, %v; want %s/manual", linked, method, err, wantMBID)
			}
			var trackIDs []uuid.UUID
			if err := db.NewRaw(`SELECT b.provider_track_id FROM release_track p
				JOIN local_track t ON t.id=p.track_id AND t.metadata->>'manual_fixture'='true'
				JOIN provider_local_track b ON b.local_track_id=p.track_id AND b.provider_id=? AND b.method='manual'
				WHERE p.release_id=? AND p.recording_id=? ORDER BY p.position`, source.ProviderID, releaseID, recordingID).Scan(ctx, &trackIDs); err != nil {
				t.Fatal(err)
			}
			if len(trackIDs) != 2 || trackIDs[0] != musicbrainz.ReleaseTrackID(wantMBID, firstTrack) || trackIDs[1] != musicbrainz.ReleaseTrackID(wantMBID, secondTrack) {
				t.Fatalf("position bindings changed unsafely: %v", trackIDs)
			}
			issue, err := cache.GetMusicBrainzLookupIssue(ctx, source.ID, source.ConfigurationIdentity, "release", old)
			if err != nil || (conflict && (issue == nil || issue.ConflictReason != "release_positions_unverified")) || (!conflict && issue != nil) {
				t.Fatalf("unexpected replacement outcome: %+v, %v", issue, err)
			}
			var aliases int
			if err := db.NewRaw(`SELECT count(*) FROM musicbrainz_accepted_alias
				WHERE provider_id=? AND entity_kind='release' AND target_mbid=?`, source.ProviderID, target).Scan(ctx, &aliases); err != nil {
				t.Fatal(err)
			}
			wantAliases := 2
			if conflict {
				wantAliases = 1 // The unbound third MBID can still merge.
			}
			if aliases != wantAliases || readCurrent() != current {
				t.Fatalf("aliases = %d, want %d; CURRENT must remain byte-for-byte unchanged", aliases, wantAliases)
			}
		})
	}
}
