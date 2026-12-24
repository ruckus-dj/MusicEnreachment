//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationNamespaceReservationsConcurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)

	request := func(position uuid.UUID, path string) PublicationAdmission {
		var manifest []PublicationNamespaceNode
		for p := parentPath(path); p != ""; p = parentPath(p) {
			manifest = append(manifest, PublicationNamespaceNode{CanonicalKey: p, RelativePath: p, NodeKind: "dir", DirectoryScope: p})
		}
		manifest = append(manifest, PublicationNamespaceNode{CanonicalKey: path, RelativePath: path, NodeKind: "file"})
		return PublicationAdmission{PositionID: position, ExpectedEpoch: epoch, CandidateGeneration: uuid.New(), NamespaceManifest: manifest}
	}
	reserve := func(ctx context.Context, req PublicationAdmission) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return reservePublicationNamespace(ctx, tx, req)
		})
	}
	plan := func(req PublicationAdmission) PublicationAdmission {
		t.Helper()
		claims, err := readPublicationNamespaceClaims(ctx, db, epoch)
		if err != nil {
			t.Fatal(err)
		}
		req.NamespacePlan = CapturePublicationNamespacePlan(req.NamespaceManifest, claims)
		return req
	}

	t.Run("exact path cannot be inserted under another key", func(t *testing.T) {
		first := request(positions[0], "exact-path.flac")
		if err := reserve(ctx, first); err != nil {
			t.Fatal(err)
		}
		other := request(positions[1], "exact-path.flac")
		other.NamespaceManifest[0].CanonicalKey = "another-key.flac"
		if err := reserve(ctx, other); !errors.Is(err, ErrPublicationNamespaceChanged) {
			t.Fatalf("reserve already claimed exact path using another key: %v", err)
		}
	})

	t.Run("native plans in unrelated established parents do not wait", func(t *testing.T) {
		for _, path := range []string{"left/already.flac", "right/already.flac"} {
			if err := reserve(ctx, request(positions[0], path)); err != nil {
				t.Fatal(err)
			}
		}
		left, right := plan(request(positions[0], "left/new.flac")), plan(request(positions[1], "right/new.flac"))
		tx, _ := beginPublicationNamespaceBlocker(t, ctx, db)
		if err := reservePublicationNamespace(ctx, tx, left); err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := reserve(waitCtx, right); err != nil {
			t.Fatalf("independent parent could not reserve: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("native plan loses parent CAS after waiting for a creator", func(t *testing.T) {
		if err := reserve(ctx, plan(request(positions[0], "cas/already.flac"))); err != nil {
			t.Fatal(err)
		}
		first := plan(request(positions[0], "cas/one.flac"))
		second := plan(request(positions[1], "cas/ONE.flac"))
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		if err := reservePublicationNamespace(ctx, tx, first); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- reserve(ctx, second) }()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrPublicationNamespaceChanged) ||
			PublicationAdmissionConflictReason(err) != "namespace_sibling_revision_cas" {
			t.Fatalf("reserve with a stale revision after waiting: %v", err)
		}
		third := plan(request(positions[0], "cas/three.flac"))
		blocker, _ := beginPublicationNamespaceBlocker(t, ctx, db)
		if err := reservePublicationNamespace(ctx, blocker, third); err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := reserve(waitCtx, second); !errors.Is(err, ErrPublicationNamespaceChanged) ||
			PublicationAdmissionConflictReason(err) != "namespace_sibling_set_changed" {
			t.Fatalf("already stale sibling set should not wait for a parent writer: %v", err)
		}
		if err := blocker.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("native plan never recreates or substitutes an observed key", func(t *testing.T) {
		first := request(positions[0], "planned-retirement.flac")
		if err := reserve(ctx, first); err != nil {
			t.Fatal(err)
		}
		stale := plan(request(positions[0], "planned-retirement.flac"))
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return releaseUninstalledPublicationNamespaceTx(ctx, tx, &TrackPublicationAttempt{
				Epoch: epoch, PositionID: first.PositionID, CandidateGeneration: first.CandidateGeneration,
			})
		}); err != nil {
			t.Fatal(err)
		}
		if err := reserve(ctx, stale); !errors.Is(err, ErrPublicationNamespaceChanged) ||
			PublicationAdmissionConflictReason(err) != "namespace_claim_identity_changed" {
			t.Fatalf("stale plan after retirement: %v", err)
		}
		if err := reserve(ctx, plan(request(positions[0], "planned-retirement.flac"))); err != nil {
			t.Fatalf("fresh plan after retirement: %v", err)
		}
		if err := reserve(ctx, plan(request(positions[1], "planned-retirement.flac"))); !errors.Is(err, ErrPublicationAdmissionConflict) ||
			errors.Is(err, ErrPublicationNamespaceChanged) || PublicationAdmissionConflictReason(err) != "namespace_claim_owner_mismatch" {
			t.Fatalf("reserve established claim with another owner: %v", err)
		}
		if err := reserve(ctx, stale); !errors.Is(err, ErrPublicationNamespaceChanged) {
			t.Fatalf("stale plan after replacement: %v", err)
		}
	})

	t.Run("established directory permits independent files", func(t *testing.T) {
		if err := reserve(ctx, request(positions[0], "established/seed.flac")); err != nil {
			t.Fatal(err)
		}
		tx, _ := beginPublicationNamespaceBlocker(t, ctx, db)
		if err := reservePublicationNamespace(ctx, tx, request(positions[0], "established/a.flac")); err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := reserve(waitCtx, request(positions[1], "established/b.flac")); err != nil {
			t.Fatalf("independent file did not reserve while first transaction held its locks: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	for _, tt := range []struct {
		name, first, second string
		conflict            bool
	}{
		{name: "missing directory reused", first: "new/a.flac", second: "new/b.flac"},
		{name: "same missing file", first: "collision.flac", second: "collision.flac", conflict: true},
		{name: "file first", first: "prefix-file", second: "prefix-file/child", conflict: true},
		{name: "directory first", first: "prefix-dir/child", second: "prefix-dir", conflict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
			if err := reservePublicationNamespace(ctx, tx, request(positions[0], tt.first)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- reserve(ctx, request(positions[1], tt.second)) }()
			waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			err := <-done
			if (tt.conflict && !errors.Is(err, ErrPublicationAdmissionConflict)) || (!tt.conflict && err != nil) {
				t.Fatalf("reserve after concurrent creation: %v (want conflict: %t)", err, tt.conflict)
			}
		})
	}

	t.Run("directory scope cannot change on reuse", func(t *testing.T) {
		if err := reserve(ctx, request(positions[0], "scoped/first.flac")); err != nil {
			t.Fatal(err)
		}
		next := request(positions[1], "scoped/next.flac")
		next.NamespaceManifest[0].DirectoryScope = "different owner scope"
		if err := reserve(ctx, next); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("reserve with a different directory scope: %v", err)
		}
	})

	t.Run("owner transfer wins before reservation", func(t *testing.T) {
		if err := reserve(ctx, request(positions[0], "transferred.flac")); err != nil {
			t.Fatal(err)
		}
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		if _, err := tx.ExecContext(ctx, `UPDATE publication_namespace_claim SET owner_position_id=?
			WHERE epoch=? AND canonical_key='transferred.flac'`, positions[1], epoch); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- reserve(ctx, request(positions[0], "transferred.flac")) }()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) ||
			PublicationAdmissionConflictReason(err) != "namespace_claim_owner_mismatch" {
			t.Fatalf("old owner reserved re-bound claim: %v", err)
		}
	})

	t.Run("cleanup authority wins before reservation", func(t *testing.T) {
		const path = "cleanup-owned.flac"
		original := request(positions[0], path)
		if err := reserve(ctx, original); err != nil {
			t.Fatal(err)
		}
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		var claimID uuid.UUID
		// Model cleanup admission's existing claim fence and durable authority.
		if err := tx.NewRaw(`SELECT id FROM publication_namespace_claim
			WHERE epoch=? AND canonical_key=? FOR UPDATE`, epoch, path).Scan(ctx, &claimID); err != nil {
			t.Fatal(err)
		}
		operationID := uuid.New()
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,?,'queued','queued',jsonb_build_object('operation_id',?::text))`,
			operationID, ObsoletePublicationOutputCleanupOperationKind, operationID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO obsolete_publication_output_cleanup
			(operation_id,epoch,position_id,generation,relative_path,native_path,namespace_claim_id,file_size,modified_at,state)
			VALUES (?,?,?,?,?,?,?,0,now(),'queued')`,
			operationID, epoch, original.PositionID, original.CandidateGeneration, path, "/music/"+path, claimID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- reserve(ctx, request(original.PositionID, path)) }()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) ||
			PublicationAdmissionConflictReason(err) != "namespace_file_cleanup_owns_claim" {
			t.Fatalf("reserved a file after cleanup took ownership: %v", err)
		}
		var retained int
		if err := db.NewRaw(`SELECT count(*) FROM publication_namespace_reservation WHERE namespace_claim_id=?`,
			claimID).Scan(ctx, &retained); err != nil {
			t.Fatal(err)
		}
		if retained != 1 {
			t.Fatalf("cleanup-owned claim has %d reservations, want 1", retained)
		}
	})

	t.Run("old descendant prevents conflicting file", func(t *testing.T) {
		old := request(positions[0], "orphan/child.flac")
		if err := reserve(ctx, old); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM publication_namespace_reservation WHERE namespace_claim_id=
			(SELECT id FROM publication_namespace_claim WHERE epoch=? AND canonical_key='orphan')`, epoch); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM publication_namespace_claim WHERE epoch=? AND canonical_key='orphan'`, epoch); err != nil {
			t.Fatal(err)
		}
		if err := reserve(ctx, request(positions[1], "orphan")); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("retaining only the descendant did not protect its prefix: %v", err)
		}
	})

	t.Run("rechecks a claim retired while waiting", func(t *testing.T) {
		original := request(positions[0], "retiring/old.flac")
		if err := reserve(ctx, original); err != nil {
			t.Fatal(err)
		}
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		attempt := &TrackPublicationAttempt{Epoch: epoch, PositionID: original.PositionID, CandidateGeneration: original.CandidateGeneration}
		if err := releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt); err != nil {
			t.Fatal(err)
		}
		next := request(positions[1], "retiring/new.flac")
		done := make(chan error, 1)
		go func() { done <- reserve(ctx, next) }()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("reserve after retirement: %v", err)
		}
		var paths string
		if err := db.NewRaw(`SELECT string_agg(canonical_key,',' ORDER BY canonical_key)
			FROM publication_namespace_claim WHERE epoch=? AND starts_with(canonical_key,'retiring')`, epoch).Scan(ctx, &paths); err != nil {
			t.Fatal(err)
		}
		if paths != "retiring,retiring/new.flac" {
			t.Fatalf("retirement/recreation left unexpected paths: %s", paths)
		}
	})

	t.Run("replaces a retired file with a directory", func(t *testing.T) {
		original := request(positions[0], "retiring-file")
		if err := reserve(ctx, original); err != nil {
			t.Fatal(err)
		}
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		attempt := &TrackPublicationAttempt{Epoch: epoch, PositionID: original.PositionID, CandidateGeneration: original.CandidateGeneration}
		if err := releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- reserve(ctx, request(positions[1], "retiring-file/new.flac")) }()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("reserve a directory at a retired file path: %v", err)
		}
	})

	t.Run("retirement preserves concurrent shared directory reservation", func(t *testing.T) {
		original := request(positions[0], "shared-retire/old.flac")
		if err := reserve(ctx, original); err != nil {
			t.Fatal(err)
		}
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		next := request(positions[1], "shared-retire/new.flac")
		if err := reservePublicationNamespace(ctx, tx, next); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				attempt := &TrackPublicationAttempt{Epoch: epoch, PositionID: original.PositionID, CandidateGeneration: original.CandidateGeneration}
				return releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt)
			})
		}()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("retirement after reuse: %v", err)
		}
		var retained int
		if err := db.NewRaw(`SELECT count(*) FROM publication_namespace_reservation WHERE generation=?`, next.CandidateGeneration).Scan(ctx, &retained); err != nil {
			t.Fatal(err)
		}
		if retained != 2 {
			t.Fatalf("retirement left %d of 2 new reservations", retained)
		}
		var revision int64
		if err := db.NewRaw(`SELECT release_revision FROM publication_namespace_claim
			WHERE epoch=? AND canonical_key='shared-retire'`, epoch).Scan(ctx, &revision); err != nil {
			t.Fatal(err)
		}
		if revision != 1 {
			t.Fatalf("shared claim release revision = %d, want 1", revision)
		}
	})

	t.Run("a retained directory remains reusable during a return", func(t *testing.T) {
		first := request(positions[0], "retained-return/first.flac")
		if err := reserve(ctx, first); err != nil {
			t.Fatal(err)
		}
		if err := reserve(ctx, request(positions[1], "retained-return/second.flac")); err != nil {
			t.Fatal(err)
		}
		tx, _ := beginPublicationNamespaceBlocker(t, ctx, db)
		if err := releaseUninstalledPublicationNamespaceTx(ctx, tx, &TrackPublicationAttempt{
			Epoch: epoch, PositionID: first.PositionID, CandidateGeneration: first.CandidateGeneration,
		}); err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := reserve(waitCtx, request(positions[1], "retained-return/third.flac")); err != nil {
			t.Fatalf("independent file did not reserve while a return retained the directory: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("concurrent final returns retire their shared directory", func(t *testing.T) {
		first := request(positions[0], "last-return/first.flac")
		second := request(positions[1], "last-return/second.flac")
		for _, req := range []PublicationAdmission{first, second} {
			if err := reserve(ctx, req); err != nil {
				t.Fatal(err)
			}
		}
		release := func(tx bun.Tx, req PublicationAdmission) error {
			return releaseUninstalledPublicationNamespaceTx(ctx, tx, &TrackPublicationAttempt{
				Epoch: epoch, PositionID: req.PositionID, CandidateGeneration: req.CandidateGeneration,
			})
		}
		tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
		if err := release(tx, first); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error { return release(tx, second) })
		}()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var remaining int
		if err := db.NewRaw(`SELECT count(*) FROM publication_namespace_claim
			WHERE epoch=? AND (canonical_key='last-return' OR starts_with(canonical_key,'last-return/'))`,
			epoch).Scan(ctx, &remaining); err != nil {
			t.Fatal(err)
		}
		if remaining != 0 {
			t.Fatalf("%d claims remain after both returns", remaining)
		}
	})
}

func TestUnpublishedReconciliationRejectsConcurrentCurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	release, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	// Model pending generations left behind by retired first attempts.
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_reconciliation_request
		(output_epoch,position_id,requested_generation) VALUES (?,?,1),(?,?,1)`,
		epoch, positions[0], epoch, positions[1]); err != nil {
		t.Fatal(err)
	}
	repo := NewSetupManagerRepository(db)
	first, err := repo.ReadPendingPublicationUpdate(ctx, epoch, positions[0])
	if err != nil || first == nil {
		t.Fatalf("read first pending update: %v, %v", first, err)
	}
	second, err := repo.ReadPendingPublicationUpdate(ctx, epoch, positions[1])
	if err != nil || second == nil {
		t.Fatalf("read second pending update: %v, %v", second, err)
	}
	tx, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	if _, err := tx.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'first.flac','{}','{}','{}','{}',1,now())`, positions[0], epoch, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if err := advancePublicationCurrent(ctx, tx, positions[0]); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		acked, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, release, *first)
		if acked {
			err = errors.New("acknowledged unpublished after CURRENT appeared")
		}
		done <- err
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
	waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if acked, err := repo.AcknowledgePublicationReconciliationUnpublished(waitCtx, release, *second); err != nil || !acked {
		t.Fatalf("independent position was not acknowledged: %t, %v", acked, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func seedPublicationNamespaceConcurrency(t *testing.T, ctx context.Context, db *bun.DB) (uuid.UUID, []uuid.UUID, uuid.UUID) {
	t.Helper()
	release := uuid.New()
	positions := []uuid.UUID{uuid.New(), uuid.New()}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'namespace concurrency')`, release); err != nil {
			return err
		}
		for i, position := range positions {
			track := uuid.New()
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'Track')`, track); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,?) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, position, release, track, i); err != nil {
				return err
			}
			if i == 0 {
				if err := seedRecordingCreditBaselineTx(ctx, tx, position, track, "Track", "Namespace artist"); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	return release, positions, epoch
}

func beginPublicationNamespaceBlocker(t *testing.T, ctx context.Context, db *bun.DB) (bun.Tx, int) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var pid int
	if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

func waitForPublicationNamespaceBlocker(t *testing.T, ctx context.Context, db *bun.DB, pid int, done <-chan error) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
		)`, pid).Scan(waitCtx, &blocked); err != nil {
			t.Fatalf("inspect publication namespace wait: %v", err)
		}
		if blocked {
			return
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("publication namespace contender did not wait")
		case err := <-done:
			t.Fatalf("publication namespace contender completed before blocker: %v", err)
		case <-ticker.C:
		}
	}
}
