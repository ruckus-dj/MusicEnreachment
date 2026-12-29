//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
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
			source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "manual-entity", Endpoint: "https://example.invalid/ws/2", ConfigurationIdentity: uuid.NewString()}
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

			apply := func(kind string, id uuid.UUID, payload json.RawMessage) persistence.ProviderGraph {
				t.Helper()
				result := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}}
				var g persistence.ProviderGraph
				var err error
				switch kind {
				case "artist":
					g, err = service.NormalizeMusicBrainzArtistLookup(result)
				case "release":
					g, err = service.NormalizeMusicBrainzReleaseLookup(result)
				default:
					g, err = service.NormalizeMusicBrainzRecordingLookup(result)
				}
				if err != nil {
					t.Fatal(err)
				}
				refresh, err := cache.BeginRefresh(ctx, source.ID, kind+"-lookup:"+id.String(), source.ConfigurationIdentity)
				if err != nil {
					t.Fatal(err)
				}
				if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
					Ticket: refresh, FetchedAt: time.Now(), Payload: payload, Graph: g,
				}); err != nil {
					t.Fatal(err)
				}
				return g
			}
			old, target, local, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Target artist","sort-name":"Artist, Target"}`, target))
			if kind == "recording" {
				body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Target recording","releases":[]}`, target))
			}
			graph := apply(kind, target, body)
			if kind == "artist" {
				oldProvider := uuid.New()
				targetProvider := graph.Artists[0].ID
				exec(`INSERT INTO local_artist(id,name) VALUES (?,'local data'),(?,'other')`, local, other)
				exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'old')`, oldProvider, provider.ID, old.String())
				exec(testpostgres.ManualBindingSQL("artist", 1), provider.ID, oldProvider, local)
				exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,?,?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, kind, old)
				testpostgres.SeedCatalogRevisions(t, db)
				repo := persistence.NewLibraryRepository(persistence.CheckMusicBrainzBindingSQL(t, db))
				intent := persistence.LibraryMusicBrainzRematchIntent{Kind: kind, LocalID: local, OldMBID: old, TargetMBID: target, Source: persistence.AutomaticFallbackProviderSource{ID: source.ID, ProviderID: provider.ID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity}, FreshAfter: time.Now().Add(-time.Hour)}
				candidate, err := repo.ReadLibraryMusicBrainzRematchCandidate(ctx, intent)
				if err != nil {
					t.Fatal(err)
				}
				wantLabel := "Target artist"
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
				exec(testpostgres.ManualBindingSQL("artist", 1), provider.ID, targetProvider, other)
				if _, err := repo.ReadLibraryMusicBrainzRematchCandidate(ctx, intent); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
					t.Fatalf("occupied target preview: %v", err)
				}
				if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, intent, candidate.PreviewDigest); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
					t.Fatalf("occupied target confirmation: %v", err)
				}
				exec(`DELETE FROM provider_local_artist WHERE provider_id=? AND local_artist_id=?`, provider.ID, other)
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
				if err := db.NewRaw(query, provider.ID, local).Scan(ctx, &bound, &data); err != nil {
					t.Fatal(err)
				}
				if bound != targetProvider || data != "local data" {
					t.Fatalf("local binding/data changed unexpectedly: %s %q", bound, data)
				}
				var aliases, receipts int
				if err := db.NewRaw(`SELECT (SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND old_mbid=?), (SELECT count(*) FROM musicbrainz_manual_entity_receipt WHERE preview_digest=?)`, provider.ID, kind, old, candidate.PreviewDigest).Scan(ctx, &aliases, &receipts); err != nil {
					t.Fatal(err)
				}
				if aliases != 0 || receipts != 1 {
					t.Fatalf("aliases=%d receipts=%d", aliases, receipts)
				}
				return
			}

			// A and B have direct cards. Each release has its own accepted track
			// list, independent of the recording binding we are about to move.
			targetProvider := graph.Recordings[0].ID
			oldProvider := apply("recording", old, json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Old recording","releases":[]}`, old))).Recordings[0].ID
			type member struct {
				release, position, track, recording uuid.UUID
				key                                 persistence.RecordingIdentityKey
				discNumber, trackNumber             int
			}
			artist, artistMBID := uuid.New(), uuid.New()
			artistCard := apply("artist", artistMBID, json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Artist","sort-name":"Artist"}`, artistMBID)))
			credit := fmt.Sprintf(`[{"name":"Artist","joinphrase":"","artist":{"id":%q,"name":"Artist","sort-name":"Artist"}}]`, artistMBID)
			exec(`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, artist)
			exec(testpostgres.ManualBindingSQL("artist", 1), provider.ID, artistCard.Artists[0].ID, artist)
			makeRelease := func(id uuid.UUID, title string) persistence.RecordingIdentityKey {
				t.Helper()
				mbid := uuid.New()
				g := apply("release", mbid, json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Album","artist-credit":%s,
					"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":%q,"title":%q,
					"number":"1","position":1,"artist-credit":%s,"recording":{"id":%q,"title":"Song"}}]}]}`, mbid, credit, uuid.New(), title, credit, id)))
				return persistence.RecordingIdentityKey{
					Provider: provider.Code, EditionID: g.Releases[0].ID, ProviderTrackID: g.Tracks[0].ID,
				}
			}
			album := func(id, owner uuid.UUID, title string) member {
				t.Helper()
				m := member{uuid.New(), uuid.New(), uuid.New(), id, makeRelease(id, title), 1, 1}
				exec(`INSERT INTO local_release(id,title) VALUES (?,'Album');
					INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'Artist');
					INSERT INTO local_recording(id,title) VALUES (?,'local data');
					INSERT INTO local_track(id,title) VALUES (?,?);
					INSERT INTO release_medium(release_id,medium) VALUES (?,0);
					INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0)`,
					m.release, m.release, artist, owner, m.track, title, m.release, m.position, m.release, m.track, owner)
				return m
			}
			a, b := album(old, local, "Song"), album(target, other, "Song")
			exec(`INSERT INTO track_artist(track_id,position,artist_id,name) VALUES (?,0,?,'Artist');
				INSERT INTO recording_artist(recording_id,position,artist_id,name) VALUES (?,0,?,'Artist')`,
				a.track, artist, local, artist)
			editions := persistence.NewSetupManagerRepository(db)
			bind := func(m member) {
				t.Helper()
				exec(testpostgres.ManualBindingSQL("release", 1), provider.ID, m.key.EditionID, m.release)
				exec(testpostgres.ManualBindingSQL("track", 1), provider.ID, m.key.ProviderTrackID, m.track)
				if err := editions.SetMetadataEdition(ctx, m.release, uuid.Nil, m.key.EditionID, provider.ID); err != nil {
					t.Fatal(err)
				}
			}
			bind(a)
			exec(testpostgres.ManualBindingSQL("recording", 1), provider.ID, oldProvider, local)
			if err := editions.SetMetadataEdition(ctx, a.release, a.position, a.key.EditionID); err != nil {
				t.Fatal(err)
			}
			manual, err := json.Marshal(librarymetadata.Envelope{
				Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeRelease,
				Desired: map[string]librarymetadata.FieldValue{
					"title":   librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Manual album", true),
					"barcode": librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false),
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE local_release SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
				metadata_revision=metadata_revision+1 WHERE id=?`, string(manual), a.release)

			// PlanMetadataSourcePath verifies the installed file, its claim and
			// reservation. Use the same planner as the service, also after MOVE.
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic CURRENT")
			exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
				('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://example.invalid'),
				('output_directory',?),('output_case_sensitive','true'),('output_unicode_normalization','none'),
				(?,'{TRACK_NAME}.{EXT}') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`,
				root, settings.PublicationPathTemplateKey)
			var epoch uuid.UUID
			if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
				t.Fatal(err)
			}
			install := func(m member, path string) uuid.UUID {
				t.Helper()
				file := filepath.Join(root, path)
				if err := os.WriteFile(file, content, 0o600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				ownership := fmt.Sprintf(`{"version":1,"identity":{"size_bytes":%d,"mtime":%d,"sha256":"%x"}}`,
					info.Size(), info.ModTime().UnixMicro(), sha256.Sum256(content))
				generation, claim := uuid.New(), uuid.New()
				exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,
				epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at,
				metadata_provider_id,metadata_release_id,metadata_track_id)
				SELECT source_sha256,id,?,?,?,?,?::jsonb,
					'{"version":1,"facts":{"stream_index":0,"codec":"flac","lossless":true,"container":"flac","supported_source_container":true}}',
					'{"version":1,"tags":{"ALBUM":["Manual album"],"TITLE":["Installed"],"MUSICBRAINZ_TRACKID":["`+m.recording.String()+`"]}}',
					'{"version":1,"cover":{"state":"absent"},"lyrics":{"state":"absent"}}',
					1,now(),?,?,? FROM fixture_probe`, m.position, epoch, generation, path, ownership, provider.ID, m.key.EditionID, m.key.ProviderTrackID)
				digest := sha256.Sum256([]byte(path))
				exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
					VALUES (?,?,?,?,?,'file',?);
					INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`,
					claim, epoch, digest[:], path, path, m.position, claim, m.position, generation)
				return generation
			}
			const path = "Song.flac"
			file := filepath.Join(root, path)
			generation := install(a, path)
			testpostgres.SeedCatalogRevisions(t, db)
			repo := persistence.NewLibraryRepository(db)
			repo.SetCatalogMatchPlanner(service.PlanMetadataSourcePath)
			intent := persistence.RecordingIdentityIntent{
				ReleaseID: a.release, RecordingID: local, Provider: provider.Code, CurrentID: old, TargetID: target,
			}
			preview := func(i persistence.RecordingIdentityIntent, second *member) persistence.RecordingIdentityConfirmation {
				t.Helper()
				want := map[uuid.UUID]member{a.position: a}
				if second != nil {
					want[second.position] = *second
				}
				count := len(want)
				v, err := repo.PreviewRecordingIdentity(ctx, i, repo)
				if err != nil || v.RecordingIdentityIntent != i || !v.Complete || len(v.Token) != 64 ||
					v.Blockers == nil || len(v.Blockers) != 0 || !v.NeedsApproval || v.MethodBefore != "manual" ||
					v.AffectedPositions != count || v.AffectedReleases != count || len(v.Positions) != count {
					t.Fatalf("recording preview: %+v, %v", v, err)
				}
				labels := map[uuid.UUID]string{old: "Old recording", target: "Target recording"}
				if v.Current.Namespace != provider.Code || v.Current.ID != i.CurrentID || v.Current.Label != labels[i.CurrentID] ||
					v.Target.Namespace != provider.Code || v.Target.ID != i.TargetID || v.Target.Label != labels[i.TargetID] {
					t.Fatalf("wrong recording cards: %+v -> %+v", v.Current, v.Target)
				}
				for _, p := range v.Positions {
					m, ok := want[p.PositionID]
					delete(want, p.PositionID)
					e := p.Effects
					// Preview coordinates are one-based, unlike release_track.
					if !ok || p.ReleaseID != m.release || p.TrackID != m.track || p.RecordingID != local ||
						p.Medium != m.discNumber || p.Position != m.trackNumber ||
						!e.Complete || e.Before == nil || e.After == nil || e.Before.Tags == nil || e.After.Tags == nil {
						t.Fatalf("position %+v, effects %+v", p, e)
					}
					if m.recording == uuid.Nil {
						if p.Published || p.Current != nil || p.Effective != nil || p.ProviderRecording != nil ||
							p.RecordingBoundBefore || p.RecordingBoundAfter || e.File != "unpublished" {
							t.Fatalf("unexpected local position: %+v", p)
						}
						for _, projection := range []*persistence.RecordingIdentityProjection{e.Before, e.After} {
							if projection.RelativePath != nil || len(projection.Tags["MUSICBRAINZ_TRACKID"]) != 0 ||
								!slices.Equal(projection.Tags["TRACKNUMBER"], []string{strconv.Itoa(m.trackNumber)}) ||
								!slices.Equal(projection.Tags["DISCNUMBER"], []string{strconv.Itoa(m.discNumber)}) {
								t.Fatalf("local projection without edition: %+v", projection)
							}
						}
						continue
					}
					if p.Live == nil || *p.Live != m.key || p.Album == nil || *p.Album != m.key || p.Effective == nil || *p.Effective != m.key ||
						p.ProviderRecording == nil || p.ProviderRecording.Namespace != provider.Code || p.ProviderRecording.ID != m.recording ||
						p.ProviderRecording.Label != labels[m.recording] || p.RecordingBoundBefore != (m.recording == i.CurrentID) ||
						p.RecordingBoundAfter != (m.recording == i.TargetID) || p.Pending || p.PendingSource != nil || p.OriginUnknown {
						t.Fatalf("position %+v, effects %+v", p, e)
					}
					bound, unbound := e.Before, e.After
					if !p.RecordingBoundBefore {
						bound, unbound = unbound, bound
					}
					if !slices.Equal(bound.Tags["MUSICBRAINZ_TRACKID"], []string{m.recording.String()}) ||
						m == b && len(unbound.Tags["MUSICBRAINZ_TRACKID"]) != 0 {
						t.Fatalf("recording authority leaked across pairs: %+v -> %+v", e.Before, e.After)
					}
					if m == b {
						if p.Pin != nil || p.Published || p.Current != nil || e.File != "unpublished" ||
							e.Before.RelativePath != nil || e.After.RelativePath != nil {
							t.Fatalf("unpublished position: %+v", p)
						}
						continue
					}
					c := p.Current
					if c == nil || !slices.Equal(c.Tags["MUSICBRAINZ_TRACKID"], []string{old.String()}) ||
						!slices.Equal(unbound.Tags["MUSICBRAINZ_TRACKID"], c.Tags["MUSICBRAINZ_TRACKID"]) {
						t.Fatalf("ordinary refresh removed an installed recording ID: %+v", unbound)
					}
					if p.Pin == nil || *p.Pin != m.key || !p.Published || c.OutputEpoch != epoch ||
						c.Generation != generation || c.RelativePath != path || c.Source == nil || *c.Source != m.key ||
						!slices.Equal(c.Tags["TITLE"], []string{"Installed"}) || e.File != "unchanged" {
						t.Fatalf("installed position: %+v, CURRENT %+v", p, c)
					}
					for _, projection := range []*persistence.RecordingIdentityProjection{e.Before, e.After} {
						if projection.RelativePath == nil || *projection.RelativePath != path ||
							!slices.Equal(projection.Tags["ALBUM"], []string{"Manual album"}) ||
							projection.Tags["BARCODE"] == nil || len(projection.Tags["BARCODE"]) != 0 {
							t.Fatalf("future path or manual tags: %+v", projection)
						}
					}
				}
				return persistence.RecordingIdentityConfirmation{
					RecordingIdentityIntent: i, Token: v.Token, RequestID: uuid.New(), AcceptManual: true,
				}
			}
			blocked := func(code string) {
				t.Helper()
				v, err := repo.PreviewRecordingIdentity(ctx, intent, repo)
				if err != nil || v.Complete || v.Token != "" || !slices.Contains(v.Blockers, persistence.RecordingIdentityBlocker{Code: code}) {
					t.Fatalf("expected %s: %+v, %v", code, v, err)
				}
			}
			unknown := func(release, request uuid.UUID) {
				t.Helper()
				if _, err := repo.ReadRecordingIdentityReceipt(ctx, release, request); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("unexpected receipt for %s/%s: %v", release, request, err)
				}
			}
			reject := func(c persistence.RecordingIdentityConfirmation, want error) {
				t.Helper()
				if _, err := repo.ConfirmRecordingIdentity(ctx, c, repo); !errors.Is(err, want) || errors.Is(err, persistence.ErrCatalogPriorityBusy) {
					t.Fatalf("confirmation: got %v, want %v", err, want)
				}
				unknown(c.ReleaseID, c.RequestID)
			}
			exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
				VALUES (?,?,'recording',?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, old)
			one := preview(intent, nil)
			legacy := persistence.LibraryMusicBrainzRematchIntent{
				Kind: kind, LocalID: local, OldMBID: old, TargetMBID: target, FreshAfter: time.Now().Add(-time.Hour),
				Source: persistence.AutomaticFallbackProviderSource{
					ID: source.ID, ProviderID: provider.ID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
				},
			}
			if _, err := repo.ReadLibraryMusicBrainzRematchCandidate(ctx, legacy); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("legacy recording candidate: %v", err)
			}
			if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, legacy, one.Token); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
				t.Fatalf("legacy recording confirmation: %v", err)
			}
			exec(`DELETE FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='recording' AND mbid=?`, source.ID, old)
			// Before B gets an edition, its second position has only local
			// coordinates and credits. It still participates in the preview.
			spare, sparePosition := uuid.New(), uuid.New()
			exec(`INSERT INTO local_track(id,title,metadata) VALUES (?,'Other','{"artist_credit_origin":{"version":1,"kind":"provider_position"}}');
				INSERT INTO track_artist(track_id,position,artist_id,name) VALUES (?,0,?,'Artist');
				INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,1)`,
				spare, spare, artist, sparePosition, b.release, spare, local)
			testpostgres.SeedCatalogRevisions(t, db)
			extra := member{release: b.release, position: sparePosition, track: spare, discNumber: 1, trackNumber: 2}
			preview(intent, &extra)
			exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,1);
				UPDATE release_track SET medium=1,position=0 WHERE id=?`, b.release, sparePosition)
			testpostgres.SeedCatalogRevisions(t, db)
			extra.discNumber, extra.trackNumber = 2, 1
			preview(intent, &extra)
			exec(`UPDATE release_track SET recording_id=?,medium=0,position=1 WHERE id=?;
				DELETE FROM release_medium WHERE release_id=? AND medium=1`, other, sparePosition, b.release)
			one = preview(intent, nil)
			bind(b)
			blocked("foreign_position")
			reject(one, persistence.ErrRecordingIdentityBlocked)
			// Keep the unrelated owner reachable. Leave B's track bound but
			// unattached until after preview, then let the position writer
			// capture the pair without any change to the catalog bindings.
			exec(`DELETE FROM release_track WHERE id=?`, b.position)
			testpostgres.SeedCatalogRevisions(t, db)
			one = preview(intent, nil)
			b.position = uuid.New()
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position)
					VALUES (?,?,?,?,0,0)`, b.position, b.release, b.track, local); err != nil {
					return err
				}
				return persistence.SyncMetadataPositionsForTest(ctx, tx, []uuid.UUID{b.position}, nil)
			}); err != nil {
				t.Fatal(err)
			}
			reject(one, persistence.ErrRecordingIdentityStale)
			cmd := preview(intent, &b)
			exec(testpostgres.ManualBindingSQL("recording", 1), provider.ID, targetProvider, other)
			blocked("target_owned")
			reject(cmd, persistence.ErrRecordingIdentityBlocked)
			owner := func(entity, id uuid.UUID) {
				t.Helper()
				var got uuid.UUID
				if err := db.NewRaw(`SELECT local_recording_id FROM provider_local_recording
					WHERE provider_id=? AND provider_recording_id=? AND method='manual' AND decision_origin IS NULL`,
					provider.ID, entity).Scan(ctx, &got); err != nil || got != id {
					t.Fatalf("owner of %s: %s, %v", entity, got, err)
				}
			}
			owner(targetProvider, other)
			owner(oldProvider, local)
			exec(`DELETE FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?`, provider.ID, other)
			exec(`UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years'
				WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source.ID, target.String())
			blocked("target_unverified")
			reject(cmd, persistence.ErrRecordingIdentityBlocked)
			apply("recording", target, body)

			// A legacy retirement forbids delayed acquisition of B but cannot
			// prevent an explicit choice of B. A has no legacy receipt.
			exec(`INSERT INTO musicbrainz_manual_entity_receipt(preview_digest,provider_id,entity_kind,old_provider_entity_id,intent)
				VALUES (repeat('a',64),?,'recording',?,jsonb_build_object('LocalID',?::uuid,'OldMBID',?::uuid,'TargetMBID',?::uuid))`,
				provider.ID, targetProvider, local, target, old)
			delayed := func(entity uuid.UUID, want error) {
				t.Helper()
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, _, err = persistence.EnsureAutomaticLocalRecordingForTest(ctx, tx, provider.ID, entity, "Late", persistence.DecisionOriginMatching, nil)
				if rollback := tx.Rollback(); rollback != nil || !errors.Is(err, want) {
					t.Fatalf("delayed apply of %s: %v, want %v, rollback %v", entity, err, want, rollback)
				}
			}
			delayed(targetProvider, persistence.ErrIncomingMatchConflict)
			state := func() string {
				t.Helper()
				var snapshot string
				if err := db.NewRaw(`SELECT jsonb_build_array(
					(SELECT jsonb_agg(r ORDER BY r.id) FROM local_recording r),
					(SELECT jsonb_agg(a ORDER BY a.provider_artist_id) FROM provider_local_artist a),
					(SELECT jsonb_agg(a ORDER BY a.release_id,a.position) FROM release_artist a),
					(SELECT jsonb_agg(a ORDER BY a.track_id,a.position) FROM track_artist a),
					(SELECT jsonb_agg(a ORDER BY a.recording_id,a.position) FROM recording_artist a),
					(SELECT jsonb_agg(r ORDER BY r.id) FROM local_release r),
					(SELECT jsonb_agg(t ORDER BY t.id) FROM local_track t),
					(SELECT jsonb_agg(p ORDER BY p.id) FROM release_track p),
					(SELECT jsonb_agg(l ORDER BY l.provider_release_id) FROM provider_local_release l),
					(SELECT jsonb_agg(l ORDER BY l.provider_track_id) FROM provider_local_track l),
					(SELECT jsonb_agg(e ORDER BY e.decision_id) FROM metadata_edition e),
					(SELECT jsonb_agg(m ORDER BY m.decision_id,m.position_id) FROM metadata_edition_track m),
					(SELECT jsonb_agg(f ORDER BY f.position_id) FROM metadata_edition_fresh f),
					(SELECT jsonb_agg(p ORDER BY p.position_id) FROM track_publication p),
					(SELECT jsonb_agg(c ORDER BY c.id) FROM publication_namespace_claim c),
					(SELECT jsonb_agg(r ORDER BY r.namespace_claim_id) FROM publication_namespace_reservation r),
					(SELECT jsonb_agg(g ORDER BY g.position_id) FROM metadata_source_guard g),
					(SELECT jsonb_agg(q ORDER BY q.position_id) FROM publication_reconciliation_request q),
					(SELECT jsonb_agg(d ORDER BY d.position_id,d.scope) FROM publication_reconciliation_dirty_scope d),
					(SELECT count(*) FROM river_job))::text`).Scan(ctx, &snapshot); err != nil {
					t.Fatal(err)
				}
				return snapshot
			}
			before := state()
			cmd = preview(intent, &b)
			unknown(a.release, cmd.RequestID)
			bad := cmd
			bad.Token = strings.Repeat("0", 64)
			reject(bad, persistence.ErrRecordingIdentityStale)
			bad = cmd
			bad.AcceptManual = false
			reject(bad, persistence.ErrRecordingIdentityApproval)
			// A second connection is writing the target card. NOWAIT must
			// reject the confirmation even though preview can still read it.
			writer, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			var key string
			if err := writer.NewRaw(`UPDATE provider_source_entity SET last_successful_check_at=clock_timestamp()
				WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=? RETURNING provider_key`,
				source.ID, target.String()).Scan(ctx, &key); err != nil || key != target.String() {
				t.Fatalf("concurrent card update: %s %v", key, err)
			}
			if _, err := repo.ConfirmRecordingIdentity(ctx, cmd, repo); !errors.Is(err, persistence.ErrCatalogPriorityBusy) ||
				errors.Is(err, persistence.ErrRecordingIdentityStale) || errors.Is(err, persistence.ErrRecordingIdentityBlocked) || state() != before {
				t.Fatalf("busy target card changed recording: %v", err)
			}
			unknown(a.release, cmd.RequestID)
			if err := writer.Rollback(); err != nil {
				t.Fatal(err)
			}

			// Receipt insertion follows MOVE. Require this particular failure
			// so an earlier stale plan cannot masquerade as rollback coverage.
			exec(`ALTER TABLE recording_identity_receipt ADD CONSTRAINT fail_after_move CHECK (request_id<>?)`, cmd.RequestID)
			if _, err := repo.ConfirmRecordingIdentity(ctx, cmd, repo); err == nil || !strings.Contains(err.Error(), "fail_after_move") {
				t.Fatalf("expected receipt failure after MOVE: %v", err)
			}
			exec(`ALTER TABLE recording_identity_receipt DROP CONSTRAINT fail_after_move`)
			unknown(a.release, cmd.RequestID)
			owner(oldProvider, local)
			if state() != before {
				t.Fatal("preview or failed confirmation changed library state")
			}

			// Race two request IDs against the same snapshot, each with a concurrent replay.
			rival := cmd
			rival.RequestID = uuid.New()
			requests := [...]persistence.RecordingIdentityConfirmation{cmd, rival, cmd, rival}
			type result struct {
				id      uuid.UUID
				receipt persistence.RecordingIdentityReceipt
				err     error
			}
			raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			done := make(chan result, len(requests))
			start := make(chan struct{})
			for _, request := range requests {
				go func(c persistence.RecordingIdentityConfirmation) {
					<-start
					r, err := repo.ConfirmRecordingIdentity(raceCtx, c, repo)
					done <- result{c.RequestID, r, err}
				}(request)
			}
			close(start)
			var results [len(requests)]result
			successes := make(map[uuid.UUID]int)
			for i := range results {
				select {
				case r := <-done:
					results[i] = r
					if r.err == nil {
						successes[r.id]++
					}
				case <-raceCtx.Done():
					t.Fatalf("received %d/%d confirmations: %v", i, len(requests), raceCtx.Err())
				}
			}
			cancel()
			if successes[rival.RequestID] != 0 {
				cmd, rival = rival, cmd
			}
			if len(successes) != 1 || successes[cmd.RequestID] != 2 {
				t.Fatalf("expected one MOVE and its replay, got %+v", results)
			}
			want := persistence.RecordingIdentityReceipt{
				RecordingIdentityIntent: intent, RequestID: cmd.RequestID, AffectedPositions: 2, AffectedReleases: 2,
			}
			for _, r := range results {
				if r.id == cmd.RequestID {
					if r.err != nil || r.receipt != want {
						t.Errorf("confirmation or replay for %s: %+v, %v", r.id, r.receipt, r.err)
					}
					continue
				}
				if errors.Is(r.err, persistence.ErrCatalogPriorityBusy) {
					if errors.Is(r.err, persistence.ErrRecordingIdentityStale) || errors.Is(r.err, persistence.ErrRecordingIdentityBlocked) {
						t.Fatalf("ambiguous busy result: %v", r.err)
					}
					r.receipt, r.err = repo.ConfirmRecordingIdentity(ctx, rival, repo)
				}
				if !errors.Is(r.err, persistence.ErrRecordingIdentityStale) && !errors.Is(r.err, persistence.ErrRecordingIdentityBlocked) {
					t.Errorf("competing request %s: %+v, %v", r.id, r.receipt, r.err)
				}
			}
			unknown(a.release, rival.RequestID)
			recoverReceipt := func() {
				t.Helper()
				if r, err := repo.ReadRecordingIdentityReceipt(ctx, a.release, cmd.RequestID); err != nil || r != want {
					t.Fatalf("receipt recovery: %+v, %v", r, err)
				}
				unknown(b.release, cmd.RequestID)
			}
			recoverReceipt()
			bad = cmd
			bad.RecordingID = other
			if _, err := repo.ConfirmRecordingIdentity(ctx, bad, repo); !errors.Is(err, persistence.ErrRecordingIdentityRequest) {
				t.Fatalf("receipt reused for another recording: %v", err)
			}
			owner(targetProvider, local)
			delayed(oldProvider, persistence.ErrIncomingMatchConflict)
			delayed(targetProvider, persistence.ErrMatchingManualProtection)
			if state() != before {
				t.Fatal("confirmation changed positions, pairs, metadata, CURRENT or pending work")
			}
			back := intent
			back.CurrentID, back.TargetID = target, old
			restore := preview(back, &b)
			returned := want
			returned.RecordingIdentityIntent, returned.RequestID = back, restore.RequestID
			var probe persistence.ConfirmCreditProbe
			moving := persistence.NewLibraryRepository(db.WithQueryHook(&probe))
			moving.SetCatalogMatchPlanner(service.PlanMetadataSourcePath)
			var restored persistence.RecordingIdentityReceipt
			err = probe.Check(t, db, a.release, a.track, local, func(ctx context.Context) error {
				var err error
				restored, err = moving.ConfirmRecordingIdentity(ctx, restore, moving)
				if errors.Is(err, persistence.ErrCatalogPriorityBusy) {
					unknown(a.release, restore.RequestID)
					owner(targetProvider, local)
				}
				return err
			})
			if err != nil || restored != returned || state() != before {
				t.Fatalf("explicit return: %+v, %v", restored, err)
			}
			if replay, err := repo.ConfirmRecordingIdentity(ctx, restore, repo); err != nil || replay != returned {
				t.Fatalf("return replay: %+v, %v", replay, err)
			}
			exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, uuid.NewString())
			recoverReceipt()
			if r, err := repo.ConfirmRecordingIdentity(ctx, cmd, repo); err != nil || r != want {
				t.Fatalf("replay after return and configuration change: %+v, %v", r, err)
			}
			owner(oldProvider, local)
			var exact bool
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM provider_local_recording)=1
				AND NOT EXISTS (SELECT FROM musicbrainz_accepted_alias)
				AND (SELECT count(*) FROM musicbrainz_manual_entity_receipt)=1
				AND (SELECT count(*) FROM recording_identity_receipt)=2
				AND EXISTS (SELECT FROM recording_identity_receipt WHERE request_id=? AND provider_id=?
					AND old_provider_entity_id=? AND target_provider_entity_id=? AND token=?)
				AND EXISTS (SELECT FROM recording_identity_receipt WHERE request_id=? AND provider_id=?
					AND old_provider_entity_id=? AND target_provider_entity_id=? AND token=?)`,
				cmd.RequestID, provider.ID, oldProvider, targetProvider, cmd.Token,
				restore.RequestID, provider.ID, targetProvider, oldProvider, restore.Token).Scan(ctx, &exact); err != nil || !exact {
				t.Fatalf("unexpected owner, aliases or retirement history: %v", err)
			}
			if data, err := os.ReadFile(file); err != nil || !slices.Equal(data, content) || state() != before {
				t.Fatalf("return or replay changed library state or installed file: %v", err)
			}

			// Restore the common source after the replay test. Give each album
			// direct cards so no command needs to fence a missing card.
			exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, source.ConfigurationIdentity)
			recordingCard := func(id uuid.UUID) uuid.UUID {
				t.Helper()
				return apply("recording", id, json.RawMessage(fmt.Sprintf(
					`{"id":%q,"title":"Song","artist-credit":%s,"releases":[]}`, id, credit))).Recordings[0].ID
			}
			type decision struct {
				name                   string
				album                  member
				edition                persistence.RecordingIdentityKey
				owner, target, request uuid.UUID
				token                  string
				hook                   persistence.ConfirmCreditProbe
				confirm                func(context.Context) error
				effect                 *bun.RawQuery
			}
			prepare := func(name string) *decision {
				t.Helper()
				current, owner := uuid.New(), uuid.New()
				entity := recordingCard(current)
				title := "Song " + current.String()
				m := album(current, owner, title)
				bind(m)
				d := &decision{name: name, album: m, owner: owner, request: uuid.New()}
				switch name {
				case "metadata_source":
					d.effect = db.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition WHERE release_id=? AND position_id=?
						AND provider_release_id=? AND pinned)`, m.release, m.position, m.key.EditionID)
				case "catalog_match":
					// Move both live edges while CURRENT retains its admitted edition.
					d.edition = makeRelease(current, title)
					d.effect = db.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_release r JOIN provider_local_track t
						ON t.binding_release_id=r.provider_release_id WHERE r.local_release_id=? AND r.provider_release_id=?
						AND t.local_track_id=? AND t.provider_track_id=? AND r.method='manual' AND t.method='manual')`,
						m.release, d.edition.EditionID, m.track, d.edition.ProviderTrackID)
				case "recording_identity":
					exec(testpostgres.ManualBindingSQL("recording", 1), provider.ID, entity, owner)
					d.target = uuid.New()
					d.effect = db.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_recording WHERE local_recording_id=?
						AND provider_recording_id=? AND method='manual')`, owner, recordingCard(d.target))
				}
				install(m, title+".flac")
				return d
			}
			firstPin := true
			review := func(d *decision) {
				t.Helper()
				m := d.album
				hooked := db.WithQueryHook(&d.hook)
				library := persistence.NewLibraryRepository(hooked)
				library.SetCatalogMatchPlanner(service.PlanMetadataSourcePath)
				switch d.name {
				case "metadata_source":
					setup := persistence.NewSetupManagerRepository(hooked)
					setup.SetMetadataSourcePlanner(service.PlanMetadataSourcePath)
					pin := persistence.MetadataSourceIntent{
						ReleaseID: m.release, PositionID: m.position, ProviderReleaseID: m.key.EditionID,
					}
					if firstPin {
						// Even a same-edition pin corrects the installed title. Establish
						// the lyrics prerequisite before isolating the concurrency probe.
						pending, err := setup.PreviewMetadataSource(ctx, pin)
						if err != nil || len(pending.Blockers) != 0 || len(pending.FileDiff) != 1 ||
							pending.FileDiff[0].Empty || pending.FileDiff[0].Lyrics.Effect != "pending" {
							t.Fatalf("expected lyrics preparation before confirmation: %+v, %v", pending, err)
						}
						t.Logf("before overlap: lyrics=%+v", pending.FileDiff[0].Lyrics)
						exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,'false')
							ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, settings.LRCLIBEnabledKey)
						firstPin = false
					}
					v, err := setup.PreviewMetadataSource(ctx, pin)
					if err != nil || len(v.Token) != 64 || len(v.Blockers) != 0 || v.Selection.Before.Pinned || !v.Selection.After.Pinned {
						t.Fatalf("independent pin preview: %+v, %v", v, err)
					}
					if len(v.FileDiff) != 1 || v.FileDiff[0].Empty || v.FileDiff[0].Lyrics.State != "disabled" ||
						v.FileDiff[0].Lyrics.Effect != "none" {
						t.Fatalf("expected a confirmable CURRENT change: %+v", v.FileDiff)
					}
					d.token = v.Token
					d.confirm = func(ctx context.Context) error {
						_, err := setup.ConfirmMetadataSource(ctx, d.request, v.Intent, v.Token, true)
						return err
					}
				case "catalog_match":
					match := service.NewLibraryReleaseRematch(library, nil, nil)
					i := persistence.CatalogMatchIntent{
						ReleaseID: m.release, Provider: provider.Code, EditionID: d.edition.EditionID,
						Pairs: []persistence.CatalogMatchPair{{PositionID: m.position, ProviderTrackID: d.edition.ProviderTrackID, Explicit: true}},
					}
					v, err := match.PreviewCatalogMatch(ctx, i)
					if err != nil || len(v.Token) != 64 || len(v.Blockers) != 0 || v.BeforeEdition == nil ||
						*v.BeforeEdition != m.key.EditionID || !v.NeedsApproval {
						t.Fatalf("independent match preview: %+v, %v", v, err)
					}
					d.token = v.Token
					d.confirm = func(ctx context.Context) error {
						_, err := match.ConfirmCatalogMatch(ctx, persistence.CatalogMatchConfirmation{
							CatalogMatchIntent: i, RequestID: d.request, Token: v.Token, AcceptManual: true,
						})
						return err
					}
				case "recording_identity":
					i := persistence.RecordingIdentityIntent{
						ReleaseID: m.release, RecordingID: d.owner, Provider: provider.Code, CurrentID: m.recording, TargetID: d.target,
					}
					v, err := library.PreviewRecordingIdentity(ctx, i, library)
					if err != nil || len(v.Token) != 64 || !v.Complete || len(v.Blockers) != 0 ||
						v.AffectedPositions != 1 || v.AffectedReleases != 1 {
						t.Fatalf("independent recording preview: %+v, %v", v, err)
					}
					d.token = v.Token
					d.confirm = func(ctx context.Context) error {
						_, err := library.ConfirmRecordingIdentity(ctx, persistence.RecordingIdentityConfirmation{
							RecordingIdentityIntent: i, RequestID: d.request, Token: v.Token, AcceptManual: true,
						}, library)
						return err
					}
				}
			}
			// Each confirm locks its local_release FOR UPDATE. Observe the actual
			// PostgreSQL sessions holding those relation locks from a third connection.
			holders := func(ctx context.Context) []int {
				t.Helper()
				var pids []int
				if err := db.NewRaw(`SELECT DISTINCT pid FROM pg_locks WHERE locktype='relation' AND granted
					AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
					AND relation='local_release'::regclass AND mode='RowShareLock'`).Scan(ctx, &pids); err != nil {
					t.Fatal(err)
				}
				return pids
			}
			visible := func(ctx context.Context, d *decision, want bool) {
				t.Helper()
				var receipt, effect bool
				err := db.NewRaw(`SELECT EXISTS (SELECT FROM ? WHERE request_id=? AND release_id=? AND token=?), (?)`,
					bun.Ident(d.name+"_receipt"), d.request, d.album.release, d.token, d.effect).Scan(ctx, &receipt, &effect)
				if err != nil || receipt != want || effect != want {
					t.Fatalf("%s %s: receipt=%t effect=%t want=%t: %v", d.name, d.request, receipt, effect, want, err)
				}
			}
			overlap := func(first, second *decision) {
				t.Helper()
				testpostgres.SeedCatalogRevisions(t, db)
				review(first)
				review(second)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				visible(ctx, first, false)
				visible(ctx, second, false)
				first.hook.AtReceipt = func() {
					before := holders(ctx)
					second.hook.AtReceipt = func() {
						both := holders(ctx)
						if len(before) != 1 || len(both) != 2 || !slices.Contains(both, before[0]) {
							t.Fatalf("%s + %s: album lock PIDs %v -> %v", first.name, second.name, before, both)
						}
						t.Logf("%s + %s: simultaneous album lock PIDs %v -> %v", first.name, second.name, before, both)
					}
					if err := second.confirm(ctx); err != nil || second.hook.AtReceipt != nil {
						t.Fatalf("%s held, %s did not commit a new receipt: %v", first.name, second.name, err)
					}
					visible(ctx, first, false)
					visible(ctx, second, true)
				}
				if err := first.confirm(ctx); err != nil || first.hook.AtReceipt != nil {
					t.Fatalf("%s around %s did not commit a new receipt: %v", first.name, second.name, err)
				}
				visible(ctx, first, true)
				visible(ctx, second, true)
				t.Logf("%s + %s: both receipts and effects committed", first.name, second.name)
			}
			commands := []string{"metadata_source", "catalog_match", "recording_identity"}
			for i, first := range commands {
				for _, second := range commands[i:] {
					overlap(prepare(first), prepare(second))
				}
			}
		})
	}
}
