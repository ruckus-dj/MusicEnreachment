//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestAutomaticFirstSourceCoverOptimisticPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	provider := uuid.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name        string
		fallback    bool
		reenable    bool
		manual      bool
		afterUpdate bool
		conflict    error
	}{
		{name: "first edition binding before update", conflict: ErrPublicationAlbumEditionChanged},
		{name: "manual cover wins revision before update", manual: true, conflict: ErrReleaseCoverConflict},
		{name: "first front evidence after update", fallback: true, afterUpdate: true, conflict: ErrPublicationAlbumArtworkChanged},
		{name: "new ranked candidate after update", afterUpdate: true, conflict: ErrPublicationAlbumArtworkChanged},
		{name: "successful fallback leaves missing front unmaterialized", fallback: true},
		{name: "provider re-enabled after update", fallback: true, reenable: true, afterUpdate: true, conflict: ErrPublicationAlbumArtworkChanged},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			release := seedReleaseCoverRelease(t, db, ctx)
			providerRelease, edition, track := uuid.New(), uuid.New(), uuid.New()
			data := releaseCoverPNG(t)
			digest := sha256.Sum256(data)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Edition')`, providerRelease, provider, edition.String())
			exec(`INSERT INTO release_publication_cover(release_id) VALUES (?)`, release)
			bind := func(ctx context.Context) error {
				_, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL("release", 1), provider, providerRelease, release)
				return err
			}
			addCandidate := func(ctx context.Context, result uuid.UUID) error {
				variant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
				return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, variant); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO media_metadata_result
						(id,observed_tags,provenance,observed_at,winning_result_id,applied_operation_id,cover_observed,cover_data,cover_mime,cover_sha256,cover_size_bytes)
						VALUES (?,'{}','{}',now(),?,?,true,?,'image/png',?,?)`,
						result, result, uuid.New(), data, digest[:], len(data)); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `INSERT INTO track_source
						(id,track_id,media_variant_id,selected,compatible,decision_method,source_metadata_result_id) VALUES (?,?,?,false,true,'manual',?)`,
						uuid.New(), track, variant, result)
					return err
				})
			}
			var change func(context.Context) error
			decision := AutomaticSourceCoverDecision{Version: 1}
			manualGeneration := uuid.New()
			var selectedData []byte
			switch {
			case scenario.fallback:
				if err := bind(ctx); err != nil {
					t.Fatal(err)
				}
				decision.Version = AutomaticSourceCoverProviderFallback
				decision.EditionMBID = edition
				decision.CandidateSetSHA256 = ReleaseCoverCandidateSetSHA256(nil)
				change = func(ctx context.Context) error {
					return NewLibraryRepository(db).MarkCoverArtArchiveFrontAbsent(ctx, edition.String(), []string{"apple_music", "caa"})
				}
				if scenario.reenable {
					decision.ProvidersDisabled = true
					exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('media_provider_policy','{"covers":[]}')
						ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
					change = func(ctx context.Context) error {
						_, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='{"covers":["caa"]}' WHERE setting_name='media_provider_policy'`)
						return err
					}
				}
			default:
				exec(`INSERT INTO local_track(id,title) VALUES (?,'Track')`, track)
				exec(`WITH fixture_position AS (
					INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
				), fixture_medium AS (
					INSERT INTO release_medium(release_id,medium) SELECT release_id,medium FROM fixture_position
				) SELECT 1 FROM fixture_position`, uuid.New(), release, track)
				decision.MetadataResultID = uuid.New()
				if err := addCandidate(ctx, decision.MetadataResultID); err != nil {
					t.Fatal(err)
				}
				library := NewLibraryRepository(db)
				if err := library.SavePublicationCoverDerivativeReady(ctx, digest[:], data); err != nil {
					t.Fatal(err)
				}
				saved, err := library.ReadReleaseCoverCandidates(ctx, release)
				if err != nil {
					t.Fatal(err)
				}
				decision.CandidateSetSHA256 = ReleaseCoverCandidateSetSHA256(saved.Candidates)
				selectedData = data
				change = bind
				if scenario.manual {
					change = func(ctx context.Context) error {
						_, err := library.SetPendingReleaseCover(ctx, release, 1, manualGeneration, data, "image/png")
						return err
					}
				}
				if scenario.afterUpdate {
					change = func(ctx context.Context) error { return addCandidate(ctx, uuid.New()) }
				}
			}

			checked := testpostgres.CheckOptimisticSQL(t, db)
			hook := &sourceCoverCASRace{afterUpdate: scenario.afterUpdate, change: change}
			if scenario.conflict != nil {
				checked = checked.WithQueryHook(hook)
			}
			repository := NewLibraryRepository(checked)
			err := repository.SelectAutomaticFirstSourceCover(ctx, release, decision.EditionMBID, 1, decision, selectedData, "image/png")
			if scenario.conflict != nil {
				if !hook.fired || hook.err != nil {
					t.Fatalf("concurrent writer did not commit during selection: fired=%t, err=%v", hook.fired, hook.err)
				}
				var wantRows int64
				if scenario.afterUpdate {
					wantRows = 1
				}
				if hook.rows != wantRows {
					t.Fatalf("conditional update changed %d rows, want %d", hook.rows, wantRows)
				}
				if !errors.Is(err, scenario.conflict) {
					t.Fatalf("source cover selection = %v, want %v", err, scenario.conflict)
				}
				cover, err := repository.ReadReleaseCover(ctx, release)
				if scenario.manual {
					if err != nil || cover.Revision != 2 || cover.Mode != "manual" || cover.SelectedGeneration != nil ||
						cover.PendingGeneration == nil || *cover.PendingGeneration != manualGeneration {
						t.Fatalf("selection changed manual winner %+v: %v", cover, err)
					}
					return
				}
				if err != nil || cover.Revision != 1 || cover.SelectedGeneration != nil || cover.Warning != nil {
					t.Fatalf("selection changed cover %+v: %v", cover, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var frontExists bool
			if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM cover_art_archive_release WHERE release_mbid=?)`, edition).Scan(ctx, &frontExists); err != nil || frontExists {
				t.Fatalf("cover fallback materialized a missing front: exists=%t, err=%v", frontExists, err)
			}
			if err := repository.SelectAutomaticFirstSourceCover(ctx, release, edition, 2, decision, nil, "image/png"); err != nil {
				t.Fatal(err)
			}
			cover, err := repository.ReadReleaseCover(ctx, release)
			if err != nil || cover.Revision != 2 || cover.SelectedGeneration != nil || cover.Warning == nil {
				t.Fatalf("fallback was not persisted idempotently: %+v, %v", cover, err)
			}
		})
	}
}

type sourceCoverCASRace struct {
	change      func(context.Context) error
	afterUpdate bool
	fired       bool
	rows        int64
	err         error
}

func (race *sourceCoverCASRace) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if !race.afterUpdate && isSourceCoverUpdate(event) {
		race.intervene(ctx)
	}
	return ctx
}

func (race *sourceCoverCASRace) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if !isSourceCoverUpdate(event) || race.err != nil {
		return
	}
	if event.Err != nil {
		race.err = event.Err
		return
	}
	rows, err := event.Result.RowsAffected()
	if err != nil {
		race.err = fmt.Errorf("read source cover update count: %w", err)
		return
	}
	race.rows = rows
	if race.afterUpdate {
		race.intervene(ctx)
	}
}

func isSourceCoverUpdate(event *bun.QueryEvent) bool {
	return strings.HasPrefix(event.Query, "UPDATE release_publication_cover SET revision=revision+1")
}

func (race *sourceCoverCASRace) intervene(ctx context.Context) {
	if race.fired {
		return
	}
	race.fired = true
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	race.err = race.change(ctx)
}
