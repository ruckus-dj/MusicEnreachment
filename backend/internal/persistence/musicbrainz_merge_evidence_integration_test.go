//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzMergeIgnoresReservationAndCardBookkeeping(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	_, _, _, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
	reason, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
		if reason, err := moveMusicBrainzRecordingBinding(ctx, tx, state); reason != "" || err != nil {
			return reason, err
		}
		writer, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		for _, change := range []struct {
			query string
			key   string
		}{
			{`UPDATE provider_response_cache SET generation=generation+1,fetch_order=fetch_order+1
				WHERE provider_source_id=? AND cache_key=?`, "recording-lookup:" + state.TargetMBID},
			{`UPDATE provider_source_entity SET updated_at=updated_at+interval '1 second'
				WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, state.TargetMBID},
		} {
			result, err := db.ExecContext(writer, change.query, source.ID, change.key)
			if err != nil {
				return "", err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return "", fmt.Errorf("bookkeeping affected %d rows: %v", n, err)
			}
		}
		return "", nil
	})
	if err != nil || reason != "" {
		t.Fatalf("unchanged accepted response: reason=%q err=%v", reason, err)
	}
}

func TestMusicBrainzRecordingMergeConcurrentEvidencePostgreSQL(t *testing.T) {
	t.Parallel()
	// ABA writers restore the shared values but advance revisions across the
	// source. Run cases serially and seed fresh MBIDs after each writer.
	db, _, source := openMusicBrainzMergeMatrix(t)
	for _, evidence := range []string{"generation", "timestamp", "target_issue", "configuration ABA", "source ABA"} {
		for _, refusal := range []bool{false, true} {
			for _, commit := range []bool{false, true} {
				name := fmt.Sprintf("%s/refusal_%t/commit_%t", evidence, refusal, commit)
				t.Run(name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					repo := NewProviderCacheRepository(CheckMusicBrainzBindingSQL(t, db))
					_, position, owner, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
					var epoch uuid.UUID
					if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
						t.Fatal(err)
					}
					abort := errors.New("rollback evidence writer")
					changed := false
					conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
						if reason, err := moveMusicBrainzRecordingBinding(ctx, tx, state); reason != "" || err != nil {
							return reason, err
						}
						writerCtx, stop := context.WithTimeout(ctx, 3*time.Second)
						defer stop()
						err := db.RunInTx(writerCtx, nil, func(ctx context.Context, writer bun.Tx) error {
							if _, err := writer.ExecContext(ctx, `SET LOCAL lock_timeout='500ms'`); err != nil {
								return err
							}
							var query string
							var args []any
							switch evidence {
							case "configuration ABA":
								if err := writeMusicBrainzAwareSetting(ctx, writer, "musicbrainz_config_identity", "switched"); err != nil {
									return err
								}
								if err := writeMusicBrainzAwareSetting(ctx, writer, "musicbrainz_config_identity", source.ConfigurationIdentity); err != nil {
									return err
								}
							case "source ABA":
								if _, err := writer.ExecContext(ctx, `UPDATE provider_source SET endpoint=endpoint||'/alternate' WHERE id=?`, source.ID); err != nil {
									return err
								}
								if err := invalidateMusicBrainzSourceEvidence(ctx, writer, source.ID); err != nil {
									return err
								}
								if _, err := writer.ExecContext(ctx, `UPDATE provider_source SET endpoint=? WHERE id=?`, source.Endpoint, source.ID); err != nil {
									return err
								}
								if err := invalidateMusicBrainzSourceEvidence(ctx, writer, source.ID); err != nil {
									return err
								}
							case "generation":
								query = `UPDATE provider_response_cache SET accepted_generation=accepted_generation+1 WHERE provider_source_id=? AND cache_key=?`
								args = []any{source.ID, "recording-lookup:" + merge.TargetMBID}
							case "timestamp":
								query = `UPDATE provider_source_entity SET last_successful_check_at=last_successful_check_at+interval '1 second' WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`
								args = []any{source.ID, merge.TargetMBID}
							case "target_issue":
								query = `INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,'recording',?,'not_found',now(),1,1)`
								args = []any{source.ID, source.ConfigurationIdentity, merge.TargetMBID}
							}
							if query != "" {
								if err := writeMusicBrainzTestChange(ctx, writer, musicBrainzGraphCapture{sourceID: source.ID},
									"recording", []string{merge.TargetMBID}, query, args...); err != nil {
									return err
								}
							}
							if !commit {
								return abort
							}
							return nil
						})
						if (commit && err != nil) || (!commit && !errors.Is(err, abort)) {
							return "", fmt.Errorf("evidence writer: %w", err)
						}
						changed = true
						if refusal {
							return "local_recording_conflict", nil
						}
						return "", nil
					})
					wantConflict := ""
					if refusal && !commit {
						wantConflict = "local_recording_conflict"
					}
					if !changed || (commit && !errors.Is(err, errMusicBrainzMergeStale)) || (!commit && err != nil) || (!commit && conflict != wantConflict) {
						t.Errorf("merge changed=%v conflict=%q err=%v; commit=%t refusal=%t", changed, conflict, err, commit, refusal)
					}
					accepted := !commit && !refusal
					var oldBound, targetBound, alias, pending, refused bool
					var demand int
					if err := db.NewRaw(`SELECT
						EXISTS (SELECT 1 FROM provider_local_recording b JOIN provider_recording r ON r.id=b.provider_recording_id WHERE b.provider_id=? AND b.local_recording_id=? AND r.provider_key=?),
						EXISTS (SELECT 1 FROM provider_local_recording b JOIN provider_recording r ON r.id=b.provider_recording_id WHERE b.provider_id=? AND b.local_recording_id=? AND r.provider_key=?),
						EXISTS (SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording' AND old_mbid=?),
						EXISTS (SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=? AND status='replacement_pending' AND merge_conflict_reason IS NULL),
						EXISTS (SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=? AND merge_conflict_reason='local_recording_conflict'),
						(SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?)`,
						source.ProviderID, owner, merge.OldMBID, source.ProviderID, owner, merge.TargetMBID,
						source.ProviderID, merge.OldMBID, source.ID, merge.OldMBID, source.ID, merge.OldMBID, epoch, position).
						Scan(ctx, &oldBound, &targetBound, &alias, &pending, &refused, &demand); err != nil {
						t.Fatal(err)
					}
					wantDemand := 0
					if accepted {
						wantDemand = 1
					}
					if oldBound == accepted || targetBound != accepted || alias != accepted || pending != commit || refused != (!commit && refusal) || demand != wantDemand {
						t.Errorf("effects old=%v target=%v alias=%v pending=%v refused=%v demand=%d", oldBound, targetBound, alias, pending, refused, demand)
					}
					if commit {
						if evidence == "generation" {
							merge.TargetAcceptedGeneration++
						}
						retryConflict, retryErr := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding)
						if evidence == "target_issue" {
							if !errors.Is(retryErr, errMusicBrainzMergeStale) {
								t.Errorf("fresh retry with target issue: conflict=%q err=%v", retryConflict, retryErr)
							}
						} else if retryErr != nil || retryConflict != "" {
							t.Errorf("fresh retry: conflict=%q err=%v", retryConflict, retryErr)
						}
					}
				})
			}
		}
	}
}
