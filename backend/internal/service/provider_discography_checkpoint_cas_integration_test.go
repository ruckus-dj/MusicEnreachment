//go:build integration

package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type checkpointCASHook struct {
	target string
	skip   int
	change func(context.Context) error
	fired  bool
	err    error
}

func (h *checkpointCASHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	q := strings.ToUpper(strings.Join(strings.Fields(event.Query), " "))
	if !h.fired && strings.HasPrefix(q, h.target) {
		if h.skip > 0 {
			h.skip--
			return ctx
		}
		h.fired = true
		changeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		h.err = h.change(changeCtx)
	}
	return ctx
}

func (*checkpointCASHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestDiscographyCheckpointLateDriftPostgreSQL(t *testing.T) {
	open := func(t *testing.T) (*bun.DB, persistence.ProviderSource) {
		t.Helper()
		db := testpostgres.OpenMigrated(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		registry := settings.New(persistence.NewSettingsRepository(db), nil)
		if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://localhost:9000"); err != nil {
			t.Fatal(err)
		}
		config, err := registry.GetMusicBrainzConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		plain := persistence.NewProviderCacheRepository(db)
		source, err := plain.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
		if err != nil {
			t.Fatal(err)
		}
		return db, source
	}
	// Sequential cases use distinct owners, artists and releases. Snapshot counts
	// are compared within each case, so previously committed rows are a baseline.
	sharedDB, sharedSource := open(t)
	for _, action := range []string{"page", "completion"} {
		for _, replacement := range []string{"checkpoint", "lease", "insert", "retry", "hints"} {
			if action == "completion" && (replacement == "insert" || replacement == "retry") || action == "page" && replacement == "hints" {
				continue
			}
			for _, commit := range []bool{true, false} {
				name := fmt.Sprintf("%s/%s/commit=%t", action, replacement, commit)
				t.Run(name, func(t *testing.T) {
					db, source := sharedDB, sharedSource
					// Retry changes the schema (trigger and sequence) and needs its own database.
					if replacement == "retry" {
						db, source = open(t)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
					defer cancel()
					plain := persistence.NewProviderCacheRepository(db)
					artist, release := uuid.NewString(), uuid.NewString()
					owner := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
					key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, ArtistMBID: artist}
					claim, _, err := plain.ClaimArtistDiscography(ctx, key, owner, time.Time{})
					if err != nil || claim == nil {
						t.Fatalf("claim=%v err=%v", claim, err)
					}
					raw := fmt.Sprintf(`{"id":"%s","title":"Release"}`, release)
					graph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{ID: release, Raw: []byte(raw)}}})
					if err != nil {
						t.Fatal(err)
					}
					response := persistence.ProviderSuccessfulResponse{
						Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: source.ConfigurationIdentity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)},
						FetchedAt: time.Now(), Payload: []byte(fmt.Sprintf(`{"release-count":1,"release-offset":0,"releases":[%s]}`, raw)), Graph: graph,
					}
					progress := persistence.ArtistDiscographyProgress{Total: 1, ReleaseKeys: []string{release}}
					if action == "completion" {
						if err := plain.ApplySuccessfulDiscographyPage(ctx, response, owner, artist, progress, 0, claim); err != nil {
							t.Fatal(err)
						}
					} else if replacement != "insert" {
						if _, err := db.ExecContext(ctx, `INSERT INTO artist_discography_checkpoint
						(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
						VALUES ('inline',?,?,?,?,1,0,'[]','[]')`, owner.Inline, source.ID, source.ConfigurationIdentity, artist); err != nil {
							t.Fatal(err)
						}
					}
					// Compare the entire winner's checkpoint and lease, and observable
					// cache/projection/completion counts before and after the loser.
					snapshot := func() string {
						t.Helper()
						var value string
						err := db.NewRaw(`SELECT json_build_array(
							(SELECT row_to_json(c) FROM artist_discography_checkpoint c WHERE owner_kind='inline' AND owner_id=?),
							(SELECT row_to_json(l) FROM provider_artist_discography_lease l WHERE provider_source_id=? AND artist_mbid=?),
							(SELECT count(*) FROM provider_source_entity),
							(SELECT count(*) FROM provider_response_cache),
							(SELECT count(*) FROM provider_musicbrainz_enrichment),
							(SELECT count(*) FROM provider_artist_discography))::text`, owner.Inline, source.ID, artist).Scan(ctx, &value)
						if err != nil {
							t.Fatal(err)
						}
						return value
					}
					var winner string
					// Intervene at the target's first write. The lease CAS
					// precedes the checkpoint CAS in both transactions.
					target := map[string]string{
						"page/checkpoint":       "UPDATE ARTIST_DISCOGRAPHY_CHECKPOINT",
						"page/insert":           "INSERT INTO ARTIST_DISCOGRAPHY_CHECKPOINT",
						"page/lease":            "UPDATE PROVIDER_ARTIST_DISCOGRAPHY_LEASE",
						"completion/checkpoint": "DELETE FROM ARTIST_DISCOGRAPHY_CHECKPOINT",
						"completion/hints":      "DELETE FROM ARTIST_DISCOGRAPHY_CHECKPOINT",
						"completion/lease":      "DELETE FROM PROVIDER_ARTIST_DISCOGRAPHY_LEASE",
					}[action+"/"+replacement]
					hook := &checkpointCASHook{target: target}
					if replacement == "retry" {
						// A sequence survives rollback. On the second projection
						// attempt an absent cursor would also validate offset zero,
						// but must not replace the first attempt's observation.
						for _, ddl := range []string{
							`CREATE SEQUENCE checkpoint_write_attempt`,
							`CREATE FUNCTION fail_first_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$
								BEGIN
									IF nextval('checkpoint_write_attempt')=1 THEN
										RAISE EXCEPTION 'retry checkpoint' USING ERRCODE='40001';
									END IF;
									RETURN NEW;
								END $$`,
							`CREATE TRIGGER retry_checkpoint BEFORE UPDATE ON artist_discography_checkpoint
								FOR EACH ROW EXECUTE FUNCTION fail_first_checkpoint()`,
						} {
							if _, err := db.ExecContext(ctx, ddl); err != nil {
								t.Fatal(err)
							}
						}
						hook.target, hook.skip = "SELECT TOKEN FROM PROVIDER_ARTIST_DISCOGRAPHY_LEASE", 1
					}
					hook.change = func(changeCtx context.Context) error {
						tx, err := db.BeginTx(changeCtx, nil)
						if err != nil {
							return err
						}
						defer func() { _ = tx.Rollback() }()
						switch replacement {
						case "retry":
							_, err = tx.ExecContext(changeCtx, `DELETE FROM artist_discography_checkpoint WHERE owner_id=?`, owner.Inline)
						case "hints":
							_, err = tx.ExecContext(changeCtx, `UPDATE artist_discography_checkpoint
								SET release_hints=jsonb_set(release_hints,'{0,extra}','true',true) WHERE owner_id=?`, owner.Inline)
						case "insert":
							_, err = tx.ExecContext(changeCtx, `INSERT INTO artist_discography_checkpoint
								(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
								VALUES ('inline',?,?,?,?,2,0,'[]','[]')`, owner.Inline, source.ID, source.ConfigurationIdentity, artist)
						case "checkpoint":
							_, err = tx.ExecContext(changeCtx, `UPDATE artist_discography_checkpoint SET release_total=2 WHERE owner_kind='inline' AND owner_id=?`, owner.Inline)
						default:
							_, err = tx.ExecContext(changeCtx, `UPDATE provider_artist_discography_lease SET token=? WHERE provider_source_id=? AND artist_mbid=?`, uuid.New(), source.ID, artist)
						}
						if err != nil {
							return err
						}
						if commit {
							err = tx.Commit()
						} else {
							err = tx.Rollback()
						}
						if err == nil {
							winner = snapshot()
						}
						return err
					}
					repo := persistence.NewProviderCacheRepository(db.WithQueryHook(hook))
					if action == "page" {
						err = repo.ApplySuccessfulDiscographyPage(ctx, response, owner, artist, progress, 0, claim)
					} else {
						err = repo.CompleteArtistDiscography(ctx, persistence.ArtistDiscographyCompletion{
							ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: source.ConfigurationIdentity,
							ArtistMBID: artist, ReleaseCount: 1, ReleaseKeys: []string{release}, Owner: &owner, Claim: claim,
						})
					}
					if !hook.fired || hook.err != nil {
						t.Fatalf("checkpoint hook fired=%t change error=%v operation error=%v", hook.fired, hook.err, err)
					}
					if commit {
						if err == nil {
							t.Fatal("committed late drift accepted")
						}
						if got := snapshot(); got != winner {
							t.Fatalf("loser changed committed state:\nwant %s\n got %s", winner, got)
						}
					} else if err != nil {
						t.Fatalf("rolled-back drift prevented progress: %v", err)
					} else if got := snapshot(); got == winner {
						t.Fatalf("successful operation did not change state: %s", got)
					}
				})
			}
		}
	}
}
