//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestSourceVersionRoundTripPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(database)
	root := createInventoryRoot(t, ctx, inventory, canonicalAnalysisRootPath(t, "versions"))
	const path = "track.flac"
	base := time.Date(2026, 9, 2, 8, 30, 0, 123456000, time.UTC)

	var locationID, workID uuid.UUID
	for _, step := range []struct {
		name        string
		stamp       time.Time
		wantMtime   time.Time
		size        int64
		wantNewWork bool
	}{
		{"initial", base.Add(789 * time.Nanosecond).In(time.FixedZone("fixture", 3600)), base, 5, true},
		{"same microsecond", base.Add(100 * time.Nanosecond), base, 5, false},
		{"next microsecond", base.Add(1789 * time.Nanosecond), base.Add(time.Microsecond), 5, true},
		{"different size", base.Add(1100 * time.Nanosecond), base.Add(time.Microsecond), 6, true},
	} {
		t.Run(step.name, func(t *testing.T) {
			scan := newSourceScanOperation(t, ctx, database, root, "running")
			if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, []persistence.SourceScanCandidateInput{
				enumerationCandidate(path, step.size, step.stamp),
			}); err != nil {
				t.Fatal(err)
			}
			var stored time.Time
			if err := database.NewRaw(`SELECT mtime FROM source_scan_candidate WHERE operation_id=? AND relative_path=?`,
				scan.ID, path).Scan(ctx, &stored); err != nil {
				t.Fatal(err)
			}
			if !stored.Equal(step.wantMtime) {
				t.Fatalf("candidate mtime = %s, want truncated %s", stored, step.wantMtime)
			}
			if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(scan, root, nil)); err != nil {
				t.Fatal(err)
			}
			location := readLocation(t, ctx, database, root.ID, path)
			if locationID != uuid.Nil && location.ID != locationID {
				t.Fatalf("same path changed location ID: %s -> %s", locationID, location.ID)
			}
			var work persistence.SourceAnalysisWork
			if err := database.NewRaw(`SELECT * FROM source_analysis_work WHERE current_location_id=?`,
				location.ID).Scan(ctx, &work); err != nil {
				t.Fatal(err)
			}
			if !location.Mtime.Equal(step.wantMtime) || !work.Mtime.Equal(step.wantMtime) ||
				!fileversion.Same(step.size, step.stamp, location.SizeBytes, location.Mtime) ||
				!fileversion.Same(step.size, step.stamp, work.SizeBytes, work.Mtime) {
				t.Fatalf("versions differ: observed=(%d, %s), location=(%d, %s), work=(%d, %s)",
					step.size, step.stamp, location.SizeBytes, location.Mtime, work.SizeBytes, work.Mtime)
			}
			if (work.ID != workID) != step.wantNewWork {
				t.Fatalf("work ID = %s, previous %s, expected replacement %t", work.ID, workID, step.wantNewWork)
			}
			locationID, workID = location.ID, work.ID
			setOperationState(t, ctx, database, scan.ID, "succeeded")
		})
	}

	// Perform real walks as well: ObserveChangedSourceFile detaches before
	// ApplySourceEnumeration, unlike directly supplied candidate lists.
	scanner := service.NewSourceScan(inventory)
	file := filepath.Join(root.ConfiguredPath, path)
	for index, content := range []string{"a", "bb", "a", "", "ccc", ""} {
		if content == "" {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		scan := newSourceScanOperation(t, ctx, database, root, "running")
		scopes, err := scanner.EnumerateObserved(ctx, service.SourceScanRequest{
			OperationID: scan.ID, RootID: root.ID, ExpectedConfiguredPath: root.ConfiguredPath,
			ExpectedAttempt: scan.Attempt, ExpectedJobID: *scan.RiverJobID,
		}, nil)
		if err != nil || len(scopes) != 0 {
			t.Fatalf("walk %d: scopes=%v err=%v", index, scopes, err)
		}
		if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(scan, root, nil)); err != nil {
			t.Fatal(err)
		}
		if err := inventory.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "finished", ""); err != nil {
			t.Fatal(err)
		}
		want := 1
		if content == "" {
			want = 0
		}
		var works, steps int
		if err := database.NewRaw(`SELECT (SELECT count(*) FROM source_analysis_work),
			(SELECT count(*) FROM source_analysis_step)`).Scan(ctx, &works, &steps); err != nil || works != want || steps != 4*want {
			t.Fatalf("walk %d: works=%d steps=%d err=%v", index, works, steps, err)
		}
		if _, _, _, err := inventory.GetSourceAnalysisInputSnapshot(ctx, workID); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
			t.Fatalf("walk %d: previous work was not stale: %v", index, err)
		}
		if want != 0 {
			if err := database.NewRaw(`SELECT id FROM source_analysis_work WHERE current_location_id IS NOT NULL`).Scan(ctx, &workID); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestApplySourceEnumerationPreservesSelectionsAcrossPathLossAndSHA256ReturnPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(database)
	root := createInventoryRoot(t, ctx, inventory, canonicalAnalysisRootPath(t, "enumeration-return"))
	mtime := probeMtime()
	first := newSourceScanOperation(t, ctx, database, root, "running")
	paths := []string{"sha-missing.flac", "digestless-missing.flac", "shared-missing.flac", "shared-survivor.flac"}
	candidates := make([]persistence.SourceScanCandidateInput, 0, len(paths))
	for _, path := range paths {
		candidates = append(candidates, enumerationCandidate(path, 123, mtime))
	}
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, first.ID, first.Attempt, *first.RiverJobID, candidates); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(first, root, nil)); err != nil {
		t.Fatal(err)
	}
	shaVariant := insertAssociationCleanupVariant(t, ctx, database)
	alternateVariant := insertAssociationCleanupVariant(t, ctx, database)
	sharedVariant := insertAssociationCleanupVariant(t, ctx, database)
	variants := map[string]domain.MediaVariantID{
		paths[0]: shaVariant, paths[1]: alternateVariant,
		paths[2]: sharedVariant, paths[3]: sharedVariant,
	}
	for path, variantID := range variants {
		location := readLocation(t, ctx, database, root.ID, path)
		if _, err := database.ExecContext(ctx, `UPDATE source_location SET media_variant_id=? WHERE id=?`, variantID, location.ID); err != nil {
			t.Fatal(err)
		}
	}
	links := make(map[domain.MediaVariantID]uuid.UUID)
	for _, variantID := range []domain.MediaVariantID{shaVariant, alternateVariant, sharedVariant} {
		trackID := uuid.New()
		if _, err := database.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?, 'Enumeration association')`, trackID); err != nil {
			t.Fatal(err)
		}
		association := &persistence.TrackSource{ID: uuid.New(), TrackID: trackID, MediaVariantID: variantID,
			Selected: true, Compatible: true, DecisionMethod: "manual", Metadata: json.RawMessage(`{}`)}
		links[variantID] = association.ID
		if _, err := database.NewInsert().Model(association).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setOperationState(t, ctx, database, first.ID, "succeeded")

	position, epoch, published := uuid.New(), uuid.New(), uuid.New()
	if _, err := database.ExecContext(ctx, `WITH album AS (
		INSERT INTO local_release(id,title) VALUES (?,'Published') RETURNING id
	), medium AS (
		INSERT INTO release_medium(release_id,medium) SELECT id,0 FROM album RETURNING release_id
	), slot AS (
		INSERT INTO release_track(id,release_id,track_id,position,medium,displayed_number)
		SELECT ?,release_id,track_id,0,0,'1' FROM medium CROSS JOIN track_source WHERE track_source.id=? RETURNING id
	)
	INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
	SELECT ?,?,id,?,?,'published.flac','{}','{}','{}','{}',1,now() FROM slot`, uuid.New(), position, links[shaVariant], shaVariant, insertProbeRow(t, ctx, database, 123, uuid.New(), &shaVariant), epoch, published); err != nil {
		t.Fatal(err)
	}
	partial := newSourceScanOperation(t, ctx, database, root, "running")
	scopes := []persistence.SourceEnumerationScope{{Kind: "file", RelativePath: paths[1]}}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(partial, root, scopes)); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := database.NewRaw(`SELECT scan_generation FROM source_root WHERE id=?`, root.ID).Scan(ctx, &generation); err != nil || generation != 1 {
		t.Fatalf("incomplete scan generation = %d, %v", generation, err)
	}
	for path, id := range variants {
		got := readLocation(t, ctx, database, root.ID, path)
		if got.MediaVariantID == nil || *got.MediaVariantID != id {
			t.Fatalf("incomplete scan changed %s: %+v", path, got)
		}
	}
	setOperationState(t, ctx, database, partial.ID, "failed")

	foreignRoot := createInventoryRoot(t, ctx, inventory, "/srv/enumeration-association-cleanup-foreign")
	foreignSeed := newSourceScanOperation(t, ctx, database, foreignRoot, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, foreignSeed.ID, foreignSeed.Attempt, *foreignSeed.RiverJobID, []persistence.SourceScanCandidateInput{
		enumerationCandidate(paths[0], 123, mtime),
	}); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(foreignSeed, foreignRoot, nil)); err != nil {
		t.Fatalf("apply foreign enumeration: %v", err)
	}
	setOperationState(t, ctx, database, foreignSeed.ID, "succeeded")
	foreignLocation := readLocation(t, ctx, database, foreignRoot.ID, paths[0])
	foreignLive := newSourceScanOperation(t, ctx, database, foreignRoot, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, foreignLive.ID, foreignLive.Attempt, *foreignLive.RiverJobID, []persistence.SourceScanCandidateInput{
		enumerationCandidate(paths[0], 123, mtime),
	}); err != nil {
		t.Fatal(err)
	}
	survivor := readLocation(t, ctx, database, root.ID, paths[3])

	second := newSourceScanOperation(t, ctx, database, root, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, second.ID, second.Attempt, *second.RiverJobID, []persistence.SourceScanCandidateInput{
		enumerationCandidate(paths[3], 123, mtime),
	}); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(second, root, nil)); err != nil {
		t.Fatal(err)
	}
	var current bool
	if err := database.NewRaw(`SELECT epoch=? AND generation=? AND relative_path='published.flac'
		FROM track_publication WHERE position_id=?`, epoch, published, position).Scan(ctx, &current); err != nil || !current {
		t.Fatalf("CURRENT changed after path loss: %v, %v", current, err)
	}
	for variant, link := range links {
		var selected bool
		if err := database.NewRaw(`SELECT selected AND decision_method='manual' FROM track_source
			WHERE id=? AND media_variant_id=?`, link, variant).Scan(ctx, &selected); err != nil || !selected {
			t.Fatalf("manual selection %s after path loss = %v, %v", link, selected, err)
		}
	}
	if count, err := inventory.CountSourceLocations(ctx, root.ID); err != nil || count != 1 {
		t.Fatalf("complete scan locations = %d, %v, want only survivor", count, err)
	}
	if foreignAfter := readLocation(t, ctx, database, foreignRoot.ID, paths[0]); foreignAfter.ID != foreignLocation.ID {
		t.Fatalf("foreign location %q identity changed: %s -> %s", paths[0], foreignLocation.ID, foreignAfter.ID)
	}
	if survivorAfter := readLocation(t, ctx, database, root.ID, paths[3]); survivorAfter.ID != survivor.ID {
		t.Fatalf("surviving location %q identity changed: %s -> %s", paths[3], survivor.ID, survivorAfter.ID)
	}
	assertCandidateCount(t, ctx, database, foreignLive.ID, 1)
	setOperationState(t, ctx, database, second.ID, "succeeded")

	back := newSourceScanOperation(t, ctx, database, root, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, back.ID, back.Attempt, *back.RiverJobID, candidates); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(back, root, nil)); err != nil {
		t.Fatal(err)
	}
	setOperationState(t, ctx, database, back.ID, "succeeded")
	for _, path := range paths[:3] {
		if got := readLocation(t, ctx, database, root.ID, path); got.MediaVariantID != nil {
			t.Fatalf("path alone restored a variant: %+v", got)
		}
	}
	returned := readLocation(t, ctx, database, root.ID, paths[0])
	var work persistence.SourceAnalysisWork
	if err := database.NewSelect().Model(&work).Where("current_location_id=?", returned.ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	original, err := inventory.GetSourceMediaVariant(ctx, shaVariant)
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := inventory.FailPendingSourceAnalysisStep(ctx, root.ID, work.ID, persistence.SourceStepSHA256, "Digest read failed."); err != nil || !failed {
		t.Fatalf("fail returned file hash: %v, %v", failed, err)
	}
	if got := readLocation(t, ctx, database, root.ID, paths[0]); got.MediaVariantID != nil {
		t.Fatal("failed hash restored the old variant")
	}
	if err := database.NewRaw(`SELECT epoch=? AND generation=? AND relative_path='published.flac' AND actual_audio='{}'::jsonb
 FROM track_publication WHERE position_id=?`, epoch, published, position).Scan(ctx, &current); err != nil || !current {
		t.Fatalf("CURRENT changed after hash failure: %v, %v", current, err)
	}
	step := string(persistence.SourceStepSHA256)
	op := normalizedOperation(t, root, returned, &work, persistence.SourceAnalysisModeSingleStep, &work.ID, &step, false, false, nil)
	admitAndRunNormalizedAnalysis(t, ctx, database, inventory, openScanEnqueueRiver(t, database), op)
	attempt, err := inventory.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{
		WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID, Step: persistence.SourceStepSHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := inventory.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{
		WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID,
		StepAttempt: attempt, SHA256: original.ID[:],
		CalculatedAt: time.Now().UTC(), Algorithm: "SHA-256",
	})
	if err != nil || canonical.ID != shaVariant {
		t.Fatalf("returned SHA-256 resolved to %+v, %v", canonical, err)
	}
	var restored uuid.UUID
	if err := database.NewRaw(`SELECT s.id FROM source_location l JOIN track_source s USING (media_variant_id)
		WHERE l.id=? AND s.selected AND s.decision_method='manual'`, returned.ID).Scan(ctx, &restored); err != nil || restored != links[shaVariant] {
		t.Fatalf("returned file selection = %s, %v", restored, err)
	}
}

func TestApplySourceEnumerationChangedFileDoesNotInheritVariantOrCleanItsAssociationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(database)
	root := createInventoryRoot(t, ctx, inventory, "/srv/enumeration-changed-association")
	mtime := probeMtime()
	first := newSourceScanOperation(t, ctx, database, root, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, first.ID, first.Attempt, *first.RiverJobID, []persistence.SourceScanCandidateInput{enumerationCandidate("changed.flac", 5, mtime)}); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(first, root, nil)); err != nil {
		t.Fatal(err)
	}
	location := readLocation(t, ctx, database, root.ID, "changed.flac")
	variantID := insertAssociationCleanupVariant(t, ctx, database)
	if _, err := database.ExecContext(ctx, `UPDATE source_location SET media_variant_id=? WHERE id=?`, variantID, location.ID); err != nil {
		t.Fatal(err)
	}
	trackID := uuid.New()
	if _, err := database.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?, 'Changed source association')`, trackID); err != nil {
		t.Fatal(err)
	}
	association := &persistence.TrackSource{ID: uuid.New(), TrackID: trackID, MediaVariantID: variantID,
		Selected: true, Compatible: true, DecisionMethod: "manual", Metadata: json.RawMessage(`{}`)}
	if _, err := database.NewInsert().Model(association).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	setOperationState(t, ctx, database, first.ID, "succeeded")

	second := newSourceScanOperation(t, ctx, database, root, "running")
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, second.ID, second.Attempt, *second.RiverJobID, []persistence.SourceScanCandidateInput{enumerationCandidate("changed.flac", 6, mtime.Add(time.Second))}); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(second, root, nil)); err != nil {
		t.Fatal(err)
	}
	changed := readLocation(t, ctx, database, root.ID, "changed.flac")
	if changed.ID != location.ID || changed.MediaVariantID != nil || changed.ProbeStatus != persistence.SourceProbeStatusNotAnalyzed {
		t.Fatalf("changed file retained old identity or analysis: %+v", changed)
	}
	assertTrackSourceCount(t, ctx, database, variantID, 1)
}

func enumerationCandidate(path string, size int64, mtime time.Time) persistence.SourceScanCandidateInput {
	return persistence.SourceScanCandidateInput{RelativePath: path, SizeBytes: size, Mtime: mtime}
}

func enumerationApply(operation *persistence.Operation, root *persistence.SourceRoot, scopes []persistence.SourceEnumerationScope) persistence.SourceEnumerationApply {
	return persistence.SourceEnumerationApply{
		OperationID: operation.ID, ExpectedConfiguredPath: root.ConfiguredPath, ExpectedAttempt: operation.Attempt,
		ExpectedJobID: *operation.RiverJobID, Scopes: scopes,
		FailureSafeError: "The source directory could not be read completely. The previous inventory is unchanged.",
	}
}
