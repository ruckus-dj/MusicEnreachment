//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestSourceScanPrunesOnlyAffectedVariantsWithPostgreSQL(t *testing.T) {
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
	if mediaVariantExists(t, ctx, db, missing) {
		t.Fatal("the scan left an unreferenced digestless variant from its own root")
	}
	if !mediaVariantExists(t, ctx, db, durable) || !mediaVariantExists(t, ctx, db, unrelated) {
		t.Fatal("the scan removed a durable SHA cache or an unrelated orphan")
	}
}

func TestSourceEnumerationPrunesLinkedLocationWhileOtherRootIsLockedPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pruning-root")
	foreign := createInventoryRoot(t, ctx, inventory, "/srv/pruning-other-root")
	first := newSourceScanOperation(t, ctx, db, root, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, first.ID, first.Attempt, *first.RiverJobID, []persistence.SourceScanCandidateInput{
		enumerationCandidate("missing.flac", 5, probeMtime()),
	}); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(first, root, nil)); err != nil {
		t.Fatal(err)
	}
	variant := insertAssociationCleanupVariant(t, ctx, db, false)
	if _, err := db.ExecContext(ctx, `UPDATE source_location SET media_variant_id=? WHERE source_root_id=?`, variant, root.ID); err != nil {
		t.Fatal(err)
	}
	setOperationState(t, ctx, db, first.ID, "succeeded")
	second := newSourceScanOperation(t, ctx, db, root, "running")

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(?,?)`, int32(0x4d545256), int32(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, `SELECT id FROM source_root WHERE id=? FOR UPDATE`, foreign.ID); err != nil {
		t.Fatal(err)
	}
	pruneCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := inventory.ApplySourceEnumeration(pruneCtx, enumerationApply(second, root, nil)); err != nil {
		t.Fatalf("pruning an affected variant blocked on unrelated root: %v", err)
	}
	if count, err := inventory.CountSourceLocations(ctx, root.ID); err != nil || count != 0 {
		t.Fatalf("pruned root location count=%d, err=%v", count, err)
	}
	if mediaVariantExists(t, ctx, db, variant) {
		t.Fatal("pruning left the orphaned variant")
	}
}

func TestSourceRootPrunesOnlyResultsFromRemovedReferencesWithPostgreSQL(t *testing.T) {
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
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"})
	otherWork := normalizedWork(t, ctx, inventory, foreign, otherLocation, false,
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
		ID: metadataID, WinningResultID: metadataID, ObservedTags: json.RawMessage(`{}`),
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
	if err := deleteInventoryRoot(ctx, inventory, root.ID); err != nil {
		t.Fatal(err)
	}
	var fingerprint, metadata bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE id=?),
		EXISTS(SELECT 1 FROM media_metadata_result WHERE id=?)`, fingerprintID, metadataID).Scan(ctx, &fingerprint, &metadata); err != nil {
		t.Fatal(err)
	}
	if !fingerprint || metadata {
		t.Fatalf("shared fingerprint exists=%v, orphaned metadata exists=%v", fingerprint, metadata)
	}
	if err := deleteInventoryRoot(ctx, inventory, foreign.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE id=?)`, fingerprintID).Scan(ctx, &fingerprint); err != nil || fingerprint {
		t.Fatalf("fingerprint after last selection is gone: exists=%v err=%v", fingerprint, err)
	}
}

func TestSourceRootPruningRechecksCrossRootVariantReferenceWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pruned-variant-root")
	foreign := createInventoryRoot(t, ctx, inventory, "/srv/foreign-variant-root")
	variant := insertAssociationCleanupVariant(t, ctx, db, false)
	unrelated := insertAssociationCleanupVariant(t, ctx, db, false)
	insertAssociationCleanupLocation(t, ctx, db, root.ID, "gone.flac", variant)
	trackID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?, 'Shared source')`, trackID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO track_source
		(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
		VALUES (?,?,?,true,true,'manual','{}')`, uuid.New(), trackID, variant); err != nil {
		t.Fatal(err)
	}

	err := runQueryRace(t, ctx, db,
		fmt.Sprintf(`SELECT id FROM media_variant WHERE id='%s' FOR KEY SHARE`, variant),
		"SELECT id FROM media_variant WHERE id=ANY",
		func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO source_location
				(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
				VALUES (?,?,'survives.flac',123,now(),1,'audio',?)`, uuid.New(), foreign.ID, variant)
			return err
		},
		func(ctx context.Context) error { return deleteInventoryRoot(ctx, inventory, root.ID) })
	if err != nil {
		t.Fatal(err)
	}
	assertTrackSourceCount(t, ctx, db, variant, 1)
	if !mediaVariantExists(t, ctx, db, variant) || !mediaVariantExists(t, ctx, db, unrelated) {
		t.Fatal("the deletion removed a newly referenced variant or an unrelated orphan")
	}
}

func TestSourceRootPruningDoesNotExcludeUnrelatedRootWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pruned-independent-root")
	foreign := createInventoryRoot(t, ctx, inventory, "/srv/foreign-independent-root")
	variant := insertAssociationCleanupVariant(t, ctx, db, false)
	insertAssociationCleanupLocation(t, ctx, db, root.ID, "gone.flac", variant)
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
	pruneCtx, cancel := context.WithTimeout(ctx, analysisRaceTimeout)
	defer cancel()
	if err := deleteInventoryRoot(pruneCtx, inventory, root.ID); err != nil {
		t.Fatalf("ordinary root deletion blocked behind unrelated work: %v", err)
	}
	if mediaVariantExists(t, ctx, db, variant) {
		t.Fatal("ordinary root deletion left the orphaned variant")
	}
}

func TestSourceEnumerationRechecksVariantAfterConcurrentAttachmentPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pruned-scan-root")
	foreign := createInventoryRoot(t, ctx, inventory, "/srv/foreign-scan-root")
	variant := insertAssociationCleanupVariant(t, ctx, db, false)
	insertAssociationCleanupLocation(t, ctx, db, root.ID, "gone.flac", variant)
	scan := newSourceScanOperation(t, ctx, db, root, "running")

	err := runQueryRace(t, ctx, db,
		fmt.Sprintf(`SELECT id FROM media_variant WHERE id='%s' FOR KEY SHARE`, variant),
		"SELECT id FROM media_variant WHERE id=ANY",
		func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO source_location
				(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
				VALUES (?,?,'survives.flac',123,now(),1,'audio',?)`, uuid.New(), foreign.ID, variant)
			return err
		},
		func(ctx context.Context) error {
			return inventory.ApplySourceEnumeration(ctx, enumerationApply(scan, root, nil))
		})
	if err != nil {
		t.Fatal(err)
	}
	if count, err := inventory.CountSourceLocations(ctx, root.ID); err != nil || count != 0 {
		t.Fatalf("pruned root location count=%d, err=%v", count, err)
	}
	if !mediaVariantExists(t, ctx, db, variant) {
		t.Fatal("the scan pruned a concurrently attached variant")
	}
}
