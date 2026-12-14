//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzRecordingMergeConcurrentTrackBindingPostgreSQL(t *testing.T) {
	for _, action := range []string{"delete", "move", "bind"} {
		for _, commit := range []bool{false, true} {
			name := action + "_rollback"
			if commit {
				name = action + "_commit"
			}
			t.Run(name, func(t *testing.T) {
				db := testpostgres.OpenMigrated(t)
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				repo, source := seedMusicBrainzMergeSource(t, ctx, db)
				track, position, owner, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
				exec := musicBrainzMergeTestExec(t, ctx, db)
				var providerTrack, epoch uuid.UUID
				if err := db.NewRaw(`SELECT provider_track_id FROM provider_local_track WHERE provider_id=? AND local_track_id=?`,
					source.ProviderID, track).Scan(ctx, &providerTrack); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
					t.Fatal(err)
				}
				otherRelease, otherTrack, otherPosition := uuid.New(), uuid.New(), uuid.New()
				if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					for _, stmt := range []struct {
						query string
						args  []any
					}{
						{`INSERT INTO local_release(id,title) VALUES (?,'other')`, []any{otherRelease}},
						{`INSERT INTO local_track(id,title) VALUES (?,'other')`, []any{otherTrack}},
						{`WITH fixture_position AS (
							INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
						), fixture_medium AS (
							INSERT INTO release_medium(release_id,medium)
							SELECT DISTINCT release_id, medium FROM fixture_position
							ON CONFLICT (release_id,medium) DO NOTHING
						) SELECT 1 FROM fixture_position`, []any{otherPosition, otherRelease, otherTrack}},
					} {
						if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
							return err
						}
					}
					return seedRecordingCreditBaselineTx(ctx, tx, otherPosition, otherTrack, "Other", "Artist")
				}); err != nil {
					t.Fatal(err)
				}
				var otherRecording uuid.UUID
				if err := db.NewRaw(`SELECT recording_id FROM release_track WHERE id=?`, otherPosition).Scan(ctx, &otherRecording); err != nil || otherRecording == owner {
					t.Fatalf("other recording=%s owner=%s err=%v", otherRecording, owner, err)
				}
				if action == "bind" {
					exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, source.ProviderID, providerTrack)
				}
				testpostgres.SeedCatalogRevisions(t, db)
				abort := errors.New("rollback concurrent binding change")
				changed := false
				conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
					if conflict, err := moveMusicBrainzRecordingBinding(ctx, tx, state); conflict != "" || err != nil {
						return conflict, err
					}
					writerCtx, stop := context.WithTimeout(ctx, 3*time.Second)
					defer stop()
					err := db.RunInTx(writerCtx, nil, func(ctx context.Context, writer bun.Tx) error {
						if _, err := writer.ExecContext(ctx, `SET LOCAL lock_timeout='500ms'`); err != nil {
							return err
						}
						var n int64
						var resultErr error
						switch action {
						case "delete":
							n, resultErr = writeCatalogBinding(ctx, writer, "track", `DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=? AND local_track_id=?`, source.ProviderID, providerTrack, track)
						case "move":
							n, resultErr = writeCatalogBinding(ctx, writer, "track", `UPDATE provider_local_track SET local_track_id=? WHERE provider_id=? AND provider_track_id=? AND local_track_id=?`, otherTrack, source.ProviderID, providerTrack, track)
						case "bind":
							n, resultErr = writeCatalogBinding(ctx, writer, "track", bindingidentity.InsertProvisionedSQL("track",
								`VALUES (?::uuid,?::uuid,?::uuid,'manual',NULL)`, ""), source.ProviderID, providerTrack, otherTrack)
						}
						if resultErr != nil {
							return resultErr
						}
						if n != 1 {
							return fmt.Errorf("binding change affected %d rows", n)
						}
						if !commit {
							return abort
						}
						return nil
					})
					if (commit && err != nil) || (!commit && !errors.Is(err, abort)) {
						return "", fmt.Errorf("concurrent %s: %w", action, err)
					}
					changed = true
					return "", nil
				})
				if !changed || conflict != "" || (commit && !errors.Is(err, errMusicBrainzMergeStale)) || (!commit && err != nil) {
					t.Fatalf("merge after concurrent %s: changed=%v conflict=%q err=%v", action, changed, conflict, err)
				}
				wantKey := merge.TargetMBID
				wantDemand := 1
				if commit {
					wantKey, wantDemand = merge.OldMBID, 0
				}
				var bound, alias, issue, original, other bool
				var demand int
				if err := db.NewRaw(`SELECT
					EXISTS (SELECT 1 FROM provider_local_recording b JOIN provider_recording r ON r.id=b.provider_recording_id WHERE b.provider_id=? AND b.local_recording_id=? AND r.provider_key=?),
					EXISTS (SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording' AND old_mbid=?),
					EXISTS (SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=? AND status='replacement_pending' AND merge_conflict_reason IS NULL),
					EXISTS (SELECT 1 FROM provider_local_track WHERE provider_id=? AND provider_track_id=? AND local_track_id=?),
					EXISTS (SELECT 1 FROM provider_local_track WHERE provider_id=? AND provider_track_id=? AND local_track_id=?),
					(SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id IN (?,?))`,
					source.ProviderID, owner, wantKey, source.ProviderID, merge.OldMBID, source.ID, merge.OldMBID,
					source.ProviderID, providerTrack, track, source.ProviderID, providerTrack, otherTrack,
					epoch, position, otherPosition).Scan(ctx, &bound, &alias, &issue, &original, &other, &demand); err != nil ||
					!bound || alias == commit || issue != commit || original != (action != "bind" && !commit) ||
					other != (commit && action != "delete") || demand != wantDemand {
					t.Fatalf("state bound=%v alias=%v issue=%v original=%v other=%v demand=%d err=%v", bound, alias, issue, original, other, demand, err)
				}
				if commit {
					conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding)
					wantConflict := "local_recording_conflict"
					if action == "delete" {
						wantConflict = ""
					}
					if err != nil || conflict != wantConflict {
						t.Fatalf("fresh retry: conflict=%q want=%q err=%v", conflict, wantConflict, err)
					}
				}
			})
		}
	}
}
