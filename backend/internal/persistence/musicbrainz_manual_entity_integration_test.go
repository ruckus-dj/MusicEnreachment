//go:build integration

package persistence_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestManualEntityRematchPostgreSQL(t *testing.T) {
	for _, kind := range []string{"artist", "recording"} {
		t.Run(kind, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := t.Context()
			cache := persistence.NewProviderCacheRepository(db)
			provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
			if err := cache.CreateProvider(ctx, &provider); err != nil {
				t.Fatal(err)
			}
			source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "manual-entity", Endpoint: "https://example.invalid", ConfigurationIdentity: "manual-entity"}
			if err := cache.CreateProviderSource(ctx, &source); err != nil {
				t.Fatal(err)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?) ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)

			old, target, local, other, oldProvider := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Target artist","sort-name":"Artist, Target"}`, target))
			if kind == "recording" {
				body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Target recording","releases":[]}`, target))
			}
			lookup := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: body}}
			var graph persistence.ProviderGraph
			var err error
			if kind == "artist" {
				graph, err = service.NormalizeMusicBrainzArtistLookup(lookup)
			} else {
				graph, err = service.NormalizeMusicBrainzRecordingLookup(lookup)
			}
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := cache.BeginRefresh(ctx, source.ID, kind+"-lookup:"+target.String(), source.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: body, Graph: graph}); err != nil {
				t.Fatal(err)
			}
			var targetProvider uuid.UUID
			if kind == "artist" {
				targetProvider = graph.Artists[0].ID
				exec(`INSERT INTO local_artist(id,name) VALUES (?,'local data'),(?,'other')`, local, other)
				exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'old')`, oldProvider, provider.ID, old.String())
				exec(testpostgres.ManualBindingSQL("artist", 1), provider.ID, oldProvider, local)
			} else {
				targetProvider = graph.Recordings[0].ID
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				release, artist := uuid.New(), uuid.New()
				for _, step := range []struct {
					query string
					args  []any
				}{
					{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
					{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
					{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{release, artist}},
					{`INSERT INTO local_recording(id,title) VALUES (?,'local data'),(?,'other')`, []any{local, other}},
					{`INSERT INTO local_track(id,title) VALUES (?,'one'),(?,'two'),(?,'other')`, []any{uuid.New(), uuid.New(), uuid.New()}},
				} {
					if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
						t.Fatal(err)
					}
				}
				// Reuse a recording in two positions to ensure its relationships survive.
				var tracks []uuid.UUID
				if err := tx.NewRaw(`SELECT id FROM local_track ORDER BY title`).Scan(ctx, &tracks); err != nil {
					t.Fatal(err)
				}
				for i, recording := range []uuid.UUID{local, local, other} {
					if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
						INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,?) RETURNING release_id, medium
					), fixture_medium AS (
						INSERT INTO release_medium(release_id,medium)
						SELECT DISTINCT release_id, medium FROM fixture_position
						ON CONFLICT (release_id,medium) DO NOTHING
					) SELECT 1 FROM fixture_position`, uuid.New(), release, tracks[i], recording, i); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'old')`, oldProvider, provider.ID, old.String())
				exec(testpostgres.ManualBindingSQL("recording", 1), provider.ID, oldProvider, local)
			}
			exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,?,?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, kind, old)
			testpostgres.SeedCatalogRevisions(t, db)
			repo := persistence.NewLibraryRepository(persistence.CheckMusicBrainzBindingSQL(t, db))
			intent := persistence.LibraryMusicBrainzRematchIntent{Kind: kind, LocalID: local, OldMBID: old, TargetMBID: target, Source: persistence.AutomaticFallbackProviderSource{ID: source.ID, ProviderID: provider.ID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity}, FreshAfter: time.Now().Add(-time.Hour)}
			candidate, err := repo.ReadLibraryMusicBrainzRematchCandidate(ctx, intent)
			if err != nil {
				t.Fatal(err)
			}
			wantLabel := "Target artist"
			if kind == "recording" {
				wantLabel = "Target recording"
			}
			if candidate.Label != wantLabel || candidate.LocalID != local || candidate.OldMBID != old || candidate.TargetMBID != target || len(candidate.PreviewDigest) != 64 {
				t.Fatalf("unexpected preview: %+v", candidate)
			}
			expired := intent
			expired.FreshAfter = time.Now().Add(time.Hour)
			if _, err := repo.ReadLibraryMusicBrainzRematchCandidate(ctx, expired); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("stale target preview: %v", err)
			}
			if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, intent, strings.Repeat("0", 64)); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("incorrect digest accepted: %v", err)
			}
			if kind == "artist" {
				exec(testpostgres.ManualBindingSQL("artist", 1), provider.ID, targetProvider, other)
			} else {
				exec(testpostgres.ManualBindingSQL("recording", 1), provider.ID, targetProvider, other)
			}
			if _, err := repo.ReadLibraryMusicBrainzRematchCandidate(ctx, intent); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("occupied target preview: %v", err)
			}
			if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, intent, candidate.PreviewDigest); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("occupied target confirmation: %v", err)
			}
			if kind == "artist" {
				exec(`DELETE FROM provider_local_artist WHERE provider_id=? AND local_artist_id=?`, provider.ID, other)
			} else {
				exec(`DELETE FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?`, provider.ID, other)
			}
			candidate, err = repo.ReadLibraryMusicBrainzRematchCandidate(ctx, intent)
			if err != nil {
				t.Fatal(err)
			}
			// Each API call computes its own freshness cutoff.
			intent.FreshAfter = intent.FreshAfter.Add(time.Minute)
			if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, intent, candidate.PreviewDigest); err != nil {
				t.Fatal(err)
			}
			intent.FreshAfter = intent.FreshAfter.Add(time.Minute)
			if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, intent, candidate.PreviewDigest); err != nil {
				t.Fatalf("idempotent retry: %v", err)
			}
			wrongIntent := intent
			wrongIntent.LocalID = other
			if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, wrongIntent, candidate.PreviewDigest); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("receipt reused for different intent: %v", err)
			}
			var bound uuid.UUID
			var data string
			query := `SELECT b.provider_artist_id,l.name FROM provider_local_artist b JOIN local_artist l ON l.id=b.local_artist_id WHERE b.provider_id=? AND l.id=?`
			if kind == "recording" {
				query = `SELECT b.provider_recording_id,l.title FROM provider_local_recording b JOIN local_recording l ON l.id=b.local_recording_id WHERE b.provider_id=? AND l.id=?`
			}
			if err := db.NewRaw(query, provider.ID, local).Scan(ctx, &bound, &data); err != nil {
				t.Fatal(err)
			}
			if bound != targetProvider || data != "local data" {
				t.Fatalf("local binding/data changed unexpectedly: %s %q", bound, data)
			}
			if kind == "recording" {
				var positions int
				if err := db.NewRaw(`SELECT count(*) FROM release_track WHERE recording_id=?`, local).Scan(ctx, &positions); err != nil || positions != 2 {
					t.Fatalf("shared recording positions=%d: %v", positions, err)
				}
			}
			var aliases, receipts int
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND old_mbid=?), (SELECT count(*) FROM musicbrainz_manual_entity_receipt WHERE preview_digest=?)`, provider.ID, kind, old, candidate.PreviewDigest).Scan(ctx, &aliases, &receipts); err != nil {
				t.Fatal(err)
			}
			if aliases != 0 || receipts != 1 {
				t.Fatalf("aliases=%d receipts=%d", aliases, receipts)
			}
		})
	}
}
