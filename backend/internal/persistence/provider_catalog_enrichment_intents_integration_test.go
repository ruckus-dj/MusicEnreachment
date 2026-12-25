//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzEnrichmentIntentRevisionAndRollback(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	mbid := uuid.New()
	record := func(revision int64, renew, rollback bool) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := recordMusicBrainzEnrichmentIntentTx(ctx, tx, source.ID, "config", musicBrainzEnrichmentRelease, mbid, revision, renew); err != nil {
				return err
			}
			if rollback {
				return errors.New("rollback")
			}
			return nil
		})
	}
	if err := record(1, false, true); err == nil {
		t.Fatal("expected rollback")
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_enrichment`).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("rolled-back intent count = %d: %v", count, err)
	}
	if err := record(1, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET next_offset=7, settled_at=now()`); err != nil {
		t.Fatal(err)
	}
	if err := record(1, false, false); err != nil {
		t.Fatal(err)
	}
	var revision int64
	var offset int
	var settled sql.NullTime
	check := func() {
		t.Helper()
		if err := db.NewRaw(`SELECT content_revision,next_offset,settled_at FROM provider_musicbrainz_enrichment`).Scan(ctx, &revision, &offset, &settled); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if revision != 1 || offset != 7 || !settled.Valid {
		t.Fatalf("replay changed settled cursor: revision=%d offset=%d settled=%v", revision, offset, settled.Valid)
	}
	if err := record(2, false, false); err != nil {
		t.Fatal(err)
	}
	check()
	if revision != 2 || offset != 0 || settled.Valid {
		t.Fatalf("new revision did not reset cursor: revision=%d offset=%d settled=%v", revision, offset, settled.Valid)
	}
	if err := record(1, true, false); err != nil {
		t.Fatal(err)
	}
	check()
	if revision != 2 || offset != 0 || settled.Valid {
		t.Fatal("older revision changed cursor")
	}
}

type discographyArtistCardInsertCounter struct {
	RiverInserter
	calls int
}

func (client *discographyArtistCardInsertCounter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	client.calls++
	return client.RiverInserter.InsertTx(ctx, tx, args, opts)
}

func TestEnqueueArtistCardForDiscographyOwnerRevisionPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	provider := uuid.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','current')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	riverClient, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	// Dispatch scans a whole source. Give each race its own namespace and
	// run the only successful enqueue last to keep global leak checks exact.
	for _, race := range []string{"completion", "intent advanced", "predecessor retired", "source deleted", "owner replaced", "equal"} {
		t.Run(race, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			source, artist, release, op := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			namespace := "musicbrainz-" + source.String()
			exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
				VALUES (?,?,?,'https://musicbrainz.test','current')`, source, provider, namespace)
			exec(`INSERT INTO provider_artist_discography
				(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
				VALUES (?,?,'current',?,1,now(),jsonb_build_array(?::text),jsonb_build_array(jsonb_build_object('release_id',?::text)),1,now())`,
				source, provider, artist, release, release)
			exec(`INSERT INTO provider_musicbrainz_enrichment
				(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision,next_offset,settled_at,outstanding_deliveries)
				VALUES (?,'current','discography',?,1,7,now(),'{"pending":42}')`, source, artist)

			owner := ArtistDiscographyOwner{Inline: uuid.New()}
			if race != "source deleted" {
				var job int64
				if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
					VALUES ('provider_fetch_v1',?,'{}','running',1,now()) RETURNING id`, MusicBrainzFetchQueue).Scan(ctx, &job); err != nil {
					t.Fatal(err)
				}
				exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,
					provider_source_id,provider_configuration_identity,provider_cache_key,updated_at)
					VALUES (?,'provider_artist_release_browse','running','running','{}',1,?,7,?,'current',?,'2000-01-01 UTC')`,
					op, job, source, "artist-discography:"+artist.String())
				owner = ArtistDiscographyOwner{Operation: &ProviderDeliveryFence{OperationID: op, Attempt: 1, RiverJobID: job, ExecutionEpoch: 7}}
			}
			args := MusicBrainzArtistCardArgs{SourceID: source, ConfigurationIdentity: "current", ArtistMBID: artist.String()}
			client := &discographyArtistCardInsertCounter{RiverInserter: riverClient}
			hook := &discographyCASRaceHook{target: "INSERT INTO PROVIDER_MUSICBRAINZ_ENRICHMENT"}
			switch race {
			case "completion":
				repo := NewProviderCacheRepository(db)
				walker := ArtistDiscographyOwner{Inline: uuid.New()}
				key := ArtistDiscographyKey{ProviderSourceID: source, ConfigurationIdentity: "current", ArtistMBID: artist.String()}
				claim, _, err := repo.ClaimArtistDiscography(ctx, key, walker, time.Now().Add(time.Hour))
				if err != nil || claim == nil {
					t.Fatalf("claim = %v, %v", claim, err)
				}
				exec(`INSERT INTO artist_discography_checkpoint
					(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
					VALUES ('inline',?,?,'current',?,0,0,'[]','[]')`, walker.Inline, source, artist)
				hook.change = func(ctx context.Context) error {
					return repo.CompleteArtistDiscography(ctx, ArtistDiscographyCompletion{
						ProviderSourceID: source, ProviderID: provider, ConfigurationIdentity: "current",
						ArtistMBID: artist.String(), Owner: &walker, Claim: claim,
					})
				}
			case "intent advanced":
				hook.change = func(ctx context.Context) error {
					_, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2 WHERE predecessor_mbid=?`, artist)
					return err
				}
			case "predecessor retired":
				// Leave the intent at revision 1 so the write succeeds and the
				// post-write check must detect the stale revision and roll it back.
				hook.change = func(ctx context.Context) error {
					if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET content_revision=2 WHERE artist_mbid=?`, artist); err != nil {
						return err
					}
					_, err := NewProviderCacheRepository(db).DispatchMusicBrainzEnrichmentPage(ctx, riverClient, ProviderSource{
						ID: source, ProviderID: provider, Namespace: namespace, Endpoint: "https://musicbrainz.test", ConfigurationIdentity: "current",
					}, 1)
					return err
				}
			case "source deleted":
				hook.change = func(ctx context.Context) error {
					_, err := db.ExecContext(ctx, `DELETE FROM provider_source WHERE id=?`, source)
					return err
				}
			case "owner replaced":
				hook.target = "UPDATE OPERATION SET UPDATED_AT"
				hook.change = func(ctx context.Context) error {
					_, err := db.ExecContext(ctx, `UPDATE operation SET provider_execution_epoch=8 WHERE id=?`, op)
					return err
				}
			}
			repo := NewProviderCacheRepository(db)
			if hook.change != nil {
				repo = NewProviderCacheRepository(db.WithQueryHook(hook))
			}
			err := repo.EnqueueArtistCardForDiscographyOwner(ctx, client, args, owner)
			if hook.change != nil && (!hook.fired || hook.err != nil) {
				t.Fatalf("competing write fired=%v, error=%v", hook.fired, hook.err)
			}
			wantCalls := 0
			if race == "equal" {
				wantCalls = 1
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || race == "owner replaced" && !errors.Is(err, ErrArtistDiscographyOwnerStale) {
				t.Fatalf("expected stale handoff, got %v", err)
			}
			var jobs, deliveries int
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM river_job WHERE kind=?),
				(SELECT count(*) FROM provider_artist_card_delivery)`, args.Kind()).Scan(ctx, &jobs, &deliveries); err != nil {
				t.Fatal(err)
			}
			if client.calls != wantCalls || jobs != wantCalls || deliveries != wantCalls {
				t.Fatalf("artist card: calls=%d jobs=%d deliveries=%d, want all %d", client.calls, jobs, deliveries, wantCalls)
			}
			if owner.Operation != nil {
				var touched bool
				if err := db.NewRaw(`SELECT updated_at > '2000-01-01 UTC' FROM operation WHERE id=?`, op).Scan(ctx, &touched); err != nil || touched != (race == "equal") {
					t.Fatalf("operation progress persisted=%t, err=%v", touched, err)
				}
			}
			var revision, offset int
			var settled, outstanding bool
			err = db.NewRaw(`SELECT content_revision,next_offset,settled_at IS NOT NULL,outstanding_deliveries='{"pending":42}'::jsonb
				FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography' AND predecessor_mbid=?`,
				source, artist).Scan(ctx, &revision, &offset, &settled, &outstanding)
			switch race {
			case "source deleted":
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("cascade left an intent: %v", err)
				}
			case "completion":
				if err != nil || revision != 2 || offset != 0 || settled || outstanding {
					t.Fatalf("newer intent: revision=%d offset=%d settled=%t outstanding=%t err=%v", revision, offset, settled, outstanding, err)
				}
			case "intent advanced":
				if err != nil || revision != 2 || offset != 7 || !settled || !outstanding {
					t.Fatalf("untouched newer intent: revision=%d offset=%d settled=%t outstanding=%t err=%v", revision, offset, settled, outstanding, err)
				}
			case "predecessor retired":
				if err != nil || revision != 1 || offset != 7 || !settled || outstanding {
					t.Fatalf("retired intent: revision=%d offset=%d settled=%t outstanding=%t err=%v", revision, offset, settled, outstanding, err)
				}
			case "equal":
				if err != nil || revision != 1 || offset != 0 || settled || !outstanding {
					t.Fatalf("renewed intent: revision=%d offset=%d settled=%t outstanding=%t err=%v", revision, offset, settled, outstanding, err)
				}
			default:
				if err != nil || revision != 1 || offset != 7 || !settled || !outstanding {
					t.Fatalf("unchanged intent: revision=%d offset=%d settled=%t outstanding=%t err=%v", revision, offset, settled, outstanding, err)
				}
			}
		})
	}
}
