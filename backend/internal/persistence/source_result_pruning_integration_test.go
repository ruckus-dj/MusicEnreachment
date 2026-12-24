//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestSourceScanReplayPreservesUnassignedVariantsWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/affected-variant-scan")
	missing := insertAssociationCleanupVariant(t, ctx, db, false)
	durable := insertAssociationCleanupVariant(t, ctx, db, true)
	unrelated := insertAssociationCleanupVariant(t, ctx, db, false)
	insertAssociationCleanupLocation(t, ctx, db, root.ID, "missing.flac", missing)
	insertAssociationCleanupLocation(t, ctx, db, root.ID, "durable.flac", durable)
	if _, err := db.ExecContext(ctx, `UPDATE source_root SET scan_generation=1 WHERE id=?`, root.ID); err != nil {
		t.Fatal(err)
	}
	scan := newSourceScanOperation(t, ctx, db, root, "running")

	apply := enumerationApply(scan, root, nil)
	for range 2 {
		if err := inventory.ApplySourceEnumeration(ctx, apply); err != nil {
			t.Fatal(err)
		}
	}
	var generation int64
	if err := db.NewRaw(`SELECT scan_generation FROM source_root WHERE id=?`, root.ID).Scan(ctx, &generation); err != nil || generation != 2 {
		t.Fatalf("replayed scan generation = %d, %v", generation, err)
	}
	if !mediaVariantExists(t, ctx, db, missing) {
		t.Fatal("the scan deleted an unassigned digestless variant from its own root")
	}
	if !mediaVariantExists(t, ctx, db, durable) || !mediaVariantExists(t, ctx, db, unrelated) {
		t.Fatal("the scan removed a durable SHA cache or an unrelated orphan")
	}
}

func TestSourcePathLossDuringConcurrentAttachmentPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"scan", "delete root"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			inventory := persistence.NewSourceInventoryRepository(db)
			root := createInventoryRoot(t, ctx, inventory, "/srv/pruned-independent-root")
			foreign := createInventoryRoot(t, ctx, inventory, "/srv/foreign-independent-root")
			variant := insertAssociationCleanupVariant(t, ctx, db, false)
			location := insertAnalysisLocation(t, ctx, db, root.ID, "gone.flac", 123, probeMtime())
			linkLocationVariant(t, ctx, db, location.ID, variant)
			unrelated := insertAssociationCleanupVariant(t, ctx, db, false)
			trackID := uuid.New()
			if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?, 'Shared source')`, trackID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO track_source
				(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
				VALUES (?,?,?,true,true,'manual','{}')`, uuid.New(), trackID, variant); err != nil {
				t.Fatal(err)
			}
			var scan *persistence.Operation
			if action == "scan" {
				establishInventory(t, ctx, db, root)
				normalizedWork(t, ctx, inventory, root, location, false,
					persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"})
				scan = newSourceScanOperation(t, ctx, db, root, "running")
			}
			holder, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }()
			for _, key := range []int{3, 4, 94017} {
				if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(1297371734, ?)`, key); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := holder.ExecContext(ctx, `SELECT id FROM source_root WHERE id=? FOR UPDATE`, foreign.ID); err != nil {
				t.Fatal(err)
			}
			// The other root's new path is still invisible to the deleting transaction.
			if _, err := holder.ExecContext(ctx, `INSERT INTO source_location
				(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
				VALUES (?,?,'survives.flac',123,now(),1,'audio',?)`, uuid.New(), foreign.ID, variant); err != nil {
				t.Fatal(err)
			}
			pruneCtx, cancel := context.WithTimeout(ctx, analysisRaceTimeout)
			defer cancel()
			if scan != nil {
				if err := inventory.ApplySourceEnumeration(pruneCtx, enumerationApply(scan, root, nil)); err != nil {
					t.Fatal(err)
				}
				if count, err := inventory.CountSourceLocations(ctx, root.ID); err != nil || count != 0 {
					t.Fatalf("missing location count=%d, err=%v", count, err)
				}
			} else if err := deleteInventoryRoot(pruneCtx, inventory, root.ID); err != nil {
				t.Fatalf("ordinary root deletion blocked behind unrelated work: %v", err)
			}
			if err := holder.Commit(); err != nil {
				t.Fatal(err)
			}
			if got := readLocation(t, ctx, db, foreign.ID, "survives.flac"); got.MediaVariantID == nil || *got.MediaVariantID != variant || !mediaVariantExists(t, ctx, db, variant) {
				t.Fatalf("concurrent attachment lost: %+v", got)
			}
			assertTrackSourceCount(t, ctx, db, variant, 1)
			if !mediaVariantExists(t, ctx, db, unrelated) {
				t.Fatal("lost unrelated variant")
			}
		})
	}
}

func TestSourceRootRetainsUnassignedAnalysisWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pruned-work-results")
	foreign := createInventoryRoot(t, ctx, inventory, "/srv/retained-work-results")
	oldLocation := insertAnalysisLocation(t, ctx, db, root.ID, "old.flac", 123, probeMtime())
	otherLocation := insertAnalysisLocation(t, ctx, db, foreign.ID, "retained.flac", 123, probeMtime())
	establishInventory(t, ctx, db, root)
	establishInventory(t, ctx, db, foreign)
	oldWork := normalizedWork(t, ctx, inventory, root, oldLocation, false,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"})
	otherWork := normalizedWork(t, ctx, inventory, foreign, otherLocation, false,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"})

	fingerprintID := uuid.New()
	if _, err := db.NewInsert().Model(&persistence.SourceFingerprintResult{
		ID: fingerprintID, WinningResultID: fingerprintID, FPCalcVersion: "1.5.1", VersionBanner: "fpcalc version 1.5.1",
		AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "111,222", ReportedDuration: 12,
		CalculatedAt: time.Now().UTC(), AppliedOperationID: uuid.New(), ParserContractVersion: 1,
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	metadataID := uuid.New()
	if _, err := db.NewInsert().Model(&persistence.SourceMetadataResult{
		ID: metadataID, WinningResultID: metadataID, ObservedTags: json.RawMessage(`{"ARTIST":["original"]}`),
		Provenance: json.RawMessage(`{}`), ObservedAt: time.Now().UTC(), AppliedOperationID: uuid.New(),
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',
		success_fingerprint_result_id=?,success_reuse_origin='executed' WHERE work_id IN (?,?) AND step='fingerprint'`,
		fingerprintID, oldWork.ID, otherWork.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',
		success_metadata_result_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='metadata'`,
		metadataID, oldWork.ID); err != nil {
		t.Fatal(err)
	}
	probeID := insertMediaVariantRow(t, ctx, db, oldLocation.SizeBytes, uuid.New())
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',
		success_probe_variant_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='probe'`,
		probeID, oldWork.ID); err != nil {
		t.Fatal(err)
	}
	partial := insertMediaVariantRow(t, ctx, db, otherLocation.SizeBytes, uuid.New())
	linkLocationVariant(t, ctx, db, otherLocation.ID, partial)
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',
		success_probe_variant_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='probe'`,
		partial, otherWork.ID); err != nil {
		t.Fatal(err)
	}
	variantID := insertAssociationCleanupVariant(t, ctx, db, false)
	if _, err := db.ExecContext(ctx, `INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`,
		oldWork.ID, variantID); err != nil {
		t.Fatal(err)
	}
	linkLocationVariant(t, ctx, db, oldLocation.ID, variantID)

	// The second work shares the fingerprint. Neither work nor any result ID
	// should be needed to read the detached variant after either deletion.
	for _, rootID := range []uuid.UUID{root.ID, foreign.ID} {
		if err := deleteInventoryRoot(ctx, inventory, rootID); err != nil {
			t.Fatal(err)
		}
		var artist, fingerprint, probeVersion string
		if err := db.NewRaw(`SELECT metadata.observed_tags->'ARTIST'->>0, fingerprint.fingerprint, probe.ffprobe_version
			FROM media_variant variant
			JOIN media_metadata_result metadata ON metadata.id=variant.retained_metadata_result_id
			JOIN media_fingerprint_result fingerprint ON fingerprint.id=variant.retained_fingerprint_result_id
			JOIN media_variant probe ON probe.id=variant.retained_probe_variant_id
			WHERE variant.id=? AND variant.source_sha256 IS NULL`, variantID).
			Scan(ctx, &artist, &fingerprint, &probeVersion); err != nil {
			t.Fatalf("read variant %s after deleting root %s: %v", variantID, rootID, err)
		}
		if artist != "original" || fingerprint != "111,222" || probeVersion != "7.1" {
			t.Fatalf("retained artist=%q fingerprint=%q probe version=%q", artist, fingerprint, probeVersion)
		}
	}
	var retained uuid.UUID
	if err := db.NewRaw(`SELECT retained_fingerprint_result_id FROM media_variant WHERE id=?`, partial).Scan(ctx, &retained); err != nil || retained != fingerprintID {
		t.Fatalf("partial analysis before readiness: fingerprint=%s, err=%v", retained, err)
	}
}
