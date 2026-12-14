//go:build integration

package persistence

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Enable only after matching-recheck execution no longer depends on live bindings.
// The current receipt veto deliberately prevents these merges.
func TestMusicBrainzRecordingMergePreservesPendingRecheckReceiptPostgreSQL(t *testing.T) {
	for _, endpoint := range []string{"predecessor", "destination"} {
		t.Run(endpoint, func(t *testing.T) {
			ctx := t.Context()
			f := preparePublicationResultFixture(t)
			root := t.TempDir()
			old, claim, source, result := seedMatchingRecheckMove(t, f, root, false)
			recheck := seedMatchingRecheckBatch(t, f.db, source)
			seedMatchingRecheckReceipt(t, f, recheck, old, claim, false)

			position := old.PositionID
			if endpoint == "destination" {
				position = f.guard.ExpectedPositionID
			}
			owner := uuid.New()
			if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_recording(id,title) VALUES (?,'merge owner')`, owner); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE release_track SET recording_id=? WHERE id=?`, owner, position)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			repo, provider := seedMusicBrainzMergeSource(t, ctx, f.db)
			merge := seedMusicBrainzRecordingMerge(t, ctx, f.db, provider, owner)
			if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return NewSetupManagerRepository(f.db).RequestPublicationReconciliationWith(ctx, tx, f.guard.Epoch, []uuid.UUID{position}, []string{publicationBindingChangeScope})
			}); err != nil {
				t.Fatal(err)
			}
			readGenerations := func() (int64, int64) {
				t.Helper()
				var requested, dirty int64
				if err := f.db.NewRaw(`SELECT r.requested_generation, d.generation
					FROM publication_reconciliation_request r
					JOIN publication_reconciliation_dirty_scope d
					  ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id AND d.scope=?
					WHERE r.output_epoch=? AND r.position_id=?`,
					publicationBindingChangeScope, f.guard.Epoch, position).Scan(ctx, &requested, &dirty); err != nil {
					t.Fatal(err)
				}
				return requested, dirty
			}
			baseline, baselineDirty := readGenerations()
			if baselineDirty != baseline {
				t.Fatalf("baseline requested=%d dirty=%d", baseline, baselineDirty)
			}

			// Compare complete rows, not just identifiers, so no attempt, receipt,
			// claim, CURRENT, operation, or cleanup authority can silently change.
			snapshot := func() string {
				t.Helper()
				var value string
				err := f.db.NewRaw(`SELECT jsonb_build_object(
					'epoch', (SELECT to_jsonb(s) FROM publication_namespace_state s WHERE singleton),
					'recheck', (SELECT coalesce(jsonb_agg(to_jsonb(r) ORDER BY r.id),'[]'::jsonb) FROM matching_local_recheck r),
					'receipts', (SELECT coalesce(jsonb_agg(to_jsonb(r) ORDER BY r.operation_id),'[]'::jsonb) FROM matching_local_recheck_publication r),
					'attempts', (SELECT coalesce(jsonb_agg(to_jsonb(a) ORDER BY a.operation_id),'[]'::jsonb) FROM track_publication_attempt a),
					'execution_claims', (SELECT coalesce(jsonb_agg(to_jsonb(c) ORDER BY c.operation_id),'[]'::jsonb) FROM publication_execution_claim c),
					'claims', (SELECT coalesce(jsonb_agg(to_jsonb(c) ORDER BY c.id),'[]'::jsonb) FROM publication_namespace_claim c),
					'reservations', (SELECT coalesce(jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id,r.position_id,r.generation),'[]'::jsonb) FROM publication_namespace_reservation r),
					'current', (SELECT coalesce(jsonb_agg(to_jsonb(p) ORDER BY p.position_id),'[]'::jsonb) FROM track_publication p),
					'operations', (SELECT coalesce(jsonb_agg(to_jsonb(o) ORDER BY o.id),'[]'::jsonb) FROM operation o),
					'cleanup', (SELECT coalesce(jsonb_agg(to_jsonb(c) ORDER BY to_jsonb(c)::text),'[]'::jsonb) FROM obsolete_publication_output_cleanup c)
				)::text`).Scan(ctx, &value)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			before := snapshot()
			paths := []string{old.RelativePath, result.Observation.RelativePath}
			fileBefore := make([]string, len(paths))
			for i, path := range paths {
				data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
				if err != nil {
					t.Fatal(err)
				}
				fileBefore[i] = string(data)
			}
			conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding)
			if after := snapshot(); after != before {
				t.Fatalf("binding-only merge changed publication authority:\nbefore %s\nafter  %s", before, after)
			}
			for i, path := range paths {
				data, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
				if readErr != nil || string(data) != fileBefore[i] {
					t.Fatalf("output %q changed: %q, %v", path, data, readErr)
				}
			}
			var bound bool
			if queryErr := f.db.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM provider_local_recording b JOIN provider_recording r ON r.id=b.provider_recording_id
				WHERE b.provider_id=? AND b.local_recording_id=? AND r.provider_key=?
			)`, provider.ProviderID, owner, merge.TargetMBID).
				Scan(ctx, &bound); queryErr != nil {
				t.Fatal(queryErr)
			}
			if err != nil || conflict != "" {
				t.Fatalf("binding-only merge with pending %s receipt: conflict=%q error=%v", endpoint, conflict, err)
			}
			if !bound {
				t.Fatal("target recording binding was not moved")
			}
			requested, dirty := readGenerations()
			if requested != baseline+1 || dirty != requested {
				t.Fatalf("merge requested=%d dirty=%d, want both %d", requested, dirty, baseline+1)
			}
			if conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding); err != nil || conflict != "" {
				t.Fatalf("replay merge: conflict=%q error=%v", conflict, err)
			}
			replayRequested, replayDirty := readGenerations()
			if replayRequested != requested || replayDirty != dirty {
				t.Fatalf("replay changed demand: before=(%d,%d) after=(%d,%d)", requested, dirty, replayRequested, replayDirty)
			}
			if after := snapshot(); after != before {
				t.Fatalf("merge replay changed publication authority:\nbefore %s\nafter  %s", before, after)
			}
			for i, path := range paths {
				data, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
				if readErr != nil || string(data) != fileBefore[i] {
					t.Fatalf("output %q changed after replay: %q, %v", path, data, readErr)
				}
			}
		})
	}
}
