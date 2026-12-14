//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzRecordingMergeConcurrentProjectionInsertPostgreSQL(t *testing.T) {
	for _, projection := range []string{"registry", "source"} {
		for _, commit := range []bool{false, true} {
			name := projection + "_rollback"
			if commit {
				name = projection + "_commit"
			}
			t.Run(name, func(t *testing.T) {
				db := testpostgres.OpenMigrated(t)
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				repo, source := seedMusicBrainzMergeSource(t, ctx, db)
				_, position, owner, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
				exec := musicBrainzMergeTestExec(t, ctx, db)
				var old, target, epoch uuid.UUID
				if err := db.NewRaw(`SELECT old.id,target.id FROM provider_recording old JOIN provider_recording target USING (provider_id)
					WHERE old.provider_id=? AND old.provider_key=? AND target.provider_key=?`,
					source.ProviderID, merge.OldMBID, merge.TargetMBID).Scan(ctx, &old, &target); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
					t.Fatal(err)
				}
				release, providerTrack, unrelated := uuid.New(), uuid.New(), uuid.New()
				exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'other')`, release, source.ProviderID, uuid.New())
				exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'unrelated')`, unrelated, source.ProviderID, uuid.New())
				if projection == "source" {
					exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,present)
						VALUES (?,?,?,?,0,0,'1',true)`, providerTrack, source.ProviderID, release, unrelated)
				}
				testpostgres.SeedCatalogRevisions(t, db)
				abort := errors.New("rollback projection insert")
				called := false
				conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
					if reason, err := moveMusicBrainzRecordingBinding(ctx, tx, state); reason != "" || err != nil {
						return reason, err
					}
					called = true
					writerCtx, stop := context.WithTimeout(ctx, 3*time.Second)
					defer stop()
					err := db.RunInTx(writerCtx, nil, func(ctx context.Context, writer bun.Tx) error {
						if _, err := writer.ExecContext(ctx, `SET LOCAL lock_timeout='500ms'`); err != nil {
							return err
						}
						var err error
						if projection == "registry" {
							_, err = writeCatalogEdges(ctx, writer, providerTrackMutation, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,present)
								VALUES (?,?,?,?,0,0,'1',true)`, providerTrack, source.ProviderID, release, old)
						} else {
							_, err = writeCatalogEdges(ctx, writer, providerSourceTrackMutation, `INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order)
								VALUES (?,?,?,?,?,0,0,'1',3,1)`, source.ID, source.ProviderID, providerTrack, release, old)
						}
						if err != nil {
							return err
						}
						if !commit {
							return abort
						}
						return nil
					})
					if (commit && err != nil) || (!commit && !errors.Is(err, abort)) {
						return "", fmt.Errorf("concurrent insert: %w", err)
					}
					return "", nil
				})
				if !called || conflict != "" || (commit && !errors.Is(err, errMusicBrainzMergeStale)) || (!commit && err != nil) {
					t.Fatalf("merge: called=%v conflict=%q err=%v", called, conflict, err)
				}
				wantBinding, wantAlias, wantIssue, wantDemand := target, true, false, 1
				if commit {
					wantBinding, wantAlias, wantIssue, wantDemand = old, false, true, 0
				}
				var binding uuid.UUID
				var alias, issue, inserted bool
				var demand int
				if err := db.NewRaw(`SELECT
					(SELECT provider_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?),
					EXISTS (SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording' AND old_mbid=? AND target_mbid=?),
					EXISTS (SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=? AND status='replacement_pending' AND merge_conflict_reason IS NULL),
					(SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?),
					CASE WHEN ? THEN EXISTS (SELECT 1 FROM provider_release_track WHERE id=? AND recording_id=?)
						ELSE EXISTS (SELECT 1 FROM provider_source_release_track WHERE provider_source_id=? AND track_id=? AND recording_id=?) END`,
					source.ProviderID, owner, source.ProviderID, merge.OldMBID, merge.TargetMBID, source.ID, merge.OldMBID,
					epoch, position, projection == "registry", providerTrack, old, source.ID, providerTrack, old).
					Scan(ctx, &binding, &alias, &issue, &demand, &inserted); err != nil {
					t.Fatal(err)
				}
				if binding != wantBinding || alias != wantAlias || issue != wantIssue || demand != wantDemand || inserted != commit {
					t.Fatalf("state binding=%s alias=%v issue=%v demand=%d inserted=%v", binding, alias, issue, demand, inserted)
				}
				if commit {
					if conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding); err != nil || conflict != "" {
						t.Fatalf("fresh retry: conflict=%q err=%v", conflict, err)
					}
					if err := db.NewRaw(`SELECT
						(SELECT provider_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?),
						EXISTS (SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording' AND old_mbid=? AND target_mbid=?),
						EXISTS (SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?),
						(SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?)`,
						source.ProviderID, owner, source.ProviderID, merge.OldMBID, merge.TargetMBID, source.ID, merge.OldMBID, epoch, position).
						Scan(ctx, &binding, &alias, &issue, &demand); err != nil {
						t.Fatal(err)
					}
					if binding != target || !alias || issue || demand != 1 {
						t.Fatalf("retry state binding=%s alias=%v issue=%v demand=%d", binding, alias, issue, demand)
					}
				}
				var registryRecording uuid.UUID
				err = db.NewRaw(`SELECT recording_id FROM provider_release_track WHERE id=?`, providerTrack).Scan(ctx, &registryRecording)
				if projection == "source" {
					if err != nil || registryRecording != unrelated {
						t.Fatalf("source-only registry recording=%s err=%v", registryRecording, err)
					}
				} else if commit {
					if err != nil || registryRecording != old {
						t.Fatalf("inserted registry recording=%s err=%v", registryRecording, err)
					}
				} else if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("rolled-back registry insert: recording=%s err=%v", registryRecording, err)
				}
			})
		}
	}
}
