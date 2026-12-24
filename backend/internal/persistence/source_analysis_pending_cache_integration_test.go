//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func runReusePendingSourceAnalysisCache(t *testing.T, database *bun.DB, ctx context.Context) {
	t.Helper()
	repository := persistence.NewSourceInventoryRepository(database)
	openScanEnqueueRiver(t, database)
	fixtureRoot := mustFixturePath(t, t.TempDir())
	root := createInventoryRoot(t, ctx, repository, filepath.Join(fixtureRoot, "pending-cache"))
	location := insertAnalysisLocation(t, ctx, database, root.ID, "album/track.flac", 4096, probeMtime())
	establishInventory(t, ctx, database, root)
	work := normalizedWork(t, ctx, repository, root, location,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
	)
	retain := func(step persistence.SourceStepName, rerun bool) {
		t.Helper()
		stepName := string(step)
		input := persistence.SourceAnalysisOperationSnapshot{
			Mode: persistence.SourceAnalysisModeSingleStep, WorkIDs: []uuid.UUID{work.ID},
			TargetWorkID: &work.ID, TargetStep: &stepName, RerunTarget: &rerun,
		}
		raw, err := persistence.ProjectSourceAnalysisStepSnapshot(input, work.ID, step)
		if err != nil {
			t.Fatalf("project retained %s intent: %v", step, err)
		}
		if _, err := database.NewRaw(`UPDATE source_analysis_step SET input_snapshot=?::jsonb WHERE work_id=? AND step=?`,
			string(raw), work.ID, step).Exec(ctx); err != nil {
			t.Fatalf("retain %s intent: %v", step, err)
		}
	}
	retain(persistence.SourceStepProbe, false)
	retain(persistence.SourceStepFingerprint, true)

	digest, _ := hex.DecodeString("7a00000000000000000000000000000000000000000000000000000000000000")
	originalOperation := uuid.New()
	shaVariantID := uuid.New()
	probeVariantID := shaVariantID
	inspected := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := database.NewRaw(`INSERT INTO media_variant
		(id,size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id)
		VALUES (?,?,?,?,'SHA-256',?)`, shaVariantID, location.SizeBytes, digest, inspected, originalOperation).Exec(ctx); err != nil {
		t.Fatalf("insert current digest variant: %v", err)
	}
	if _, err := database.NewRaw(`UPDATE source_location SET media_variant_id=? WHERE id=?`, shaVariantID, location.ID).Exec(ctx); err != nil {
		t.Fatalf("select canonical digest variant: %v", err)
	}
	if _, err := database.NewRaw(`UPDATE source_analysis_step SET state='failed',safe_error='hash failed',success_sha_variant_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='sha256'`, shaVariantID, work.ID).Exec(ctx); err != nil {
		t.Fatalf("select current SHA step result: %v", err)
	}
	if _, err := database.NewRaw(`UPDATE source_location SET probe_status='not_analyzed' WHERE id=?`, location.ID).Exec(ctx); err != nil {
		t.Fatalf("reset probe status before cache reuse: %v", err)
	}
	platform := settings.Platform{GOOS: "darwin", GOARCH: "arm64"}
	originalInstallation := insertAnalysisInstallation(t, ctx, database, "pending-cache-original")
	replacement := insertAnalysisInstallation(t, ctx, database, "pending-cache-replacement")
	if _, err := database.NewRaw(`UPDATE tool_installation SET version=?, executable_verification_output=?::jsonb WHERE id=?`,
		canonicalVerifiedFixtureVersion(t, tools.PackageFFmpeg, "8.0"),
		string(verifiedExecutableVersionMetadata(t, tools.PackageFFmpeg, platform.GOOS, "8.0")), replacement).Exec(ctx); err != nil {
		t.Fatalf("record the replacement's verified version: %v", err)
	}
	setActiveAnalysisFFmpeg(t, ctx, database, originalInstallation)
	probeVersion := "ffprobe version 7.1.2"
	analysisPolicy, audioStreams := persistence.SourceAnalysisPolicyVersion, 1
	probeVariant := &persistence.SourceMediaVariant{
		ID: shaVariantID, AnalysisPolicyVersion: &analysisPolicy, FFProbeVersion: &probeVersion,
		FFProbeJSON: json.RawMessage(`{"format":{"format_name":"flac"}}`), ObservedTags: json.RawMessage(`{}`),
		InspectedAt: &inspected, AppliedOperationID: &originalOperation, AudioStreamCount: &audioStreams,
	}
	if _, err := database.NewUpdate().Model(probeVariant).
		Column("analysis_policy_version", "ffprobe_version", "ffprobe_json", "observed_tags", "inspected_at", "applied_operation_id", "audio_stream_count").
		WherePK().Exec(ctx); err != nil {
		t.Fatalf("promote canonical SHA identity with cached probe metadata: %v", err)
	}
	if _, err := database.NewRaw(`INSERT INTO media_probe_cache(source_sha256,ffprobe_version,ffprobe_version_sha256,analysis_policy_version,result_id)
		VALUES(?,?,sha256(convert_to(?, 'UTF8')),?,?)`, digest, probeVersion, probeVersion, analysisPolicy, probeVariantID).Exec(ctx); err != nil {
		t.Fatalf("register promoted canonical probe cache result: %v", err)
	}
	lookedUp, hit, err := repository.LookupSourceProbe(ctx, [sha256.Size]byte(digest), probeVersion, analysisPolicy)
	if err != nil || !hit || lookedUp == nil || lookedUp.ID != probeVariantID {
		t.Fatalf("lookup active probe cache = %+v, %t, %v; want %s", lookedUp, hit, err, probeVariantID)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(ctx, root.ID, work.ID, persistence.SourceStepProbe, lookedUp.ID, probeVersion, platform); err != nil || reused {
		t.Fatalf("reused stale SHA selection after failure: %t, %v", reused, err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',safe_error=NULL WHERE work_id=? AND step='sha256'`, work.ID); err != nil {
		t.Fatal(err)
	}
	// Commit a new active installation after the cache lookup and while the
	// reuse transaction is waiting on the same package lock as activation.
	err = runQueryRace(t, ctx, database,
		"SELECT pg_advisory_xact_lock(1297371734, 101)", "pg_advisory_xact_lock_shared(1297371734, 101)",
		func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name=?`,
				replacement.String(), settings.ActiveFFmpegInstallationKey).Exec(ctx)
			return err
		},
		func(ctx context.Context) error {
			reused, err := repository.ReusePendingSourceAnalysisCache(
				ctx, root.ID, work.ID, persistence.SourceStepProbe, lookedUp.ID, probeVersion, platform,
			)
			if reused {
				t.Error("selected an obsolete probe cache result after activation changed")
			}
			return err
		})
	if !errors.Is(err, persistence.ErrPendingSourceProbeVersionChanged) {
		t.Fatalf("reuse after changing active installation = %v, want pending cache version mismatch", err)
	}
	var cleanPending bool
	if err := database.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM source_analysis_step s JOIN source_location l ON l.id=?
		WHERE s.work_id=? AND s.step='probe' AND s.state='pending' AND s.safe_error IS NULL
		AND s.success_probe_variant_id IS NULL AND l.probe_status='not_analyzed'
	)`, location.ID, work.ID).Scan(ctx, &cleanPending); err != nil || !cleanPending {
		t.Fatalf("probe left pending without obsolete artifacts = %t, %v", cleanPending, err)
	}
	setActiveAnalysisFFmpeg(t, ctx, database, originalInstallation)
	move := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
		InputSnapshot: mustFixtureJSON(t, struct {
			SchemaVersion int    `json:"schema_version"`
			OldRoot       string `json:"old_root"`
			NewRoot       string `json:"new_root"`
		}{1, filepath.Join(fixtureRoot, "tools-old"), filepath.Join(fixtureRoot, "tools-new")}),
	}
	if err := persistence.NewSetupManagerRepository(database).CreateOperation(ctx, move); err != nil {
		t.Fatalf("create active tools-root move: %v", err)
	}

	var jobsBefore int
	if err := database.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &jobsBefore); err != nil {
		t.Fatalf("count baseline River jobs before cache reuse: %v", err)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepProbe, probeVariantID, "ffprobe 7.0", platform,
	); !errors.Is(err, persistence.ErrPendingSourceProbeVersionChanged) || reused {
		t.Fatalf("reuse retained probe under an incompatible banner = %t, %v; want pending version mismatch", reused, err)
	}
	for i := 0; i < 2; i++ {
		reused, err := repository.ReusePendingSourceAnalysisCache(
			ctx, root.ID, work.ID, persistence.SourceStepProbe, probeVariantID, probeVersion, platform,
		)
		if err != nil {
			t.Fatalf("reuse cached probe (attempt %d): %v", i, err)
		}
		if reused != (i == 0) {
			t.Fatalf("reuse cached probe (attempt %d) = %t; want %t", i, reused, i == 0)
		}
	}
	var probeState, fpState, origin string
	var selected uuid.UUID
	var lastOperation *uuid.UUID
	if err := database.NewRaw(`SELECT state,success_probe_variant_id,success_reuse_origin,last_operation_id FROM source_analysis_step WHERE work_id=? AND step='probe'`, work.ID).
		Scan(ctx, &probeState, &selected, &origin, &lastOperation); err != nil {
		t.Fatalf("read selected probe: %v", err)
	}
	if probeState != "succeeded" || selected != probeVariantID || origin != "sha256" || lastOperation != nil {
		t.Fatalf("probe selection = state %q, id %s, origin %q, last operation %v", probeState, selected, origin, lastOperation)
	}
	var probeStatus string
	if err := database.NewRaw(`SELECT probe_status FROM source_location WHERE id=?`, location.ID).Scan(ctx, &probeStatus); err != nil || probeStatus != "audio" {
		t.Fatalf("probe status after cache reuse = %q, %v; want audio", probeStatus, err)
	}
	var retainedProvenance uuid.UUID
	var retainedInspection time.Time
	if err := database.NewRaw(`SELECT applied_operation_id,inspected_at FROM media_variant WHERE id=?`, probeVariantID).Scan(ctx, &retainedProvenance, &retainedInspection); err != nil || retainedProvenance != originalOperation || !retainedInspection.Equal(inspected) {
		t.Fatalf("cached result provenance = %s inspected=%s, %v; want original operation %s and inspection %s", retainedProvenance, retainedInspection, err, originalOperation, inspected)
	}
	var retainedSHA []byte
	var retainedSHACalculated time.Time
	var retainedSHAAlgorithm string
	var retainedSHAOperation uuid.UUID
	if err := database.NewRaw(`SELECT source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id FROM media_variant WHERE id=?`, shaVariantID).
		Scan(ctx, &retainedSHA, &retainedSHACalculated, &retainedSHAAlgorithm, &retainedSHAOperation); err != nil {
		t.Fatalf("read immutable canonical SHA provenance: %v", err)
	}
	if !bytes.Equal(retainedSHA, digest) || !retainedSHACalculated.Equal(inspected) || retainedSHAAlgorithm != "SHA-256" || retainedSHAOperation != originalOperation {
		t.Fatalf("canonical SHA identity changed during probe cache fixture: digest=%x calculated=%s algorithm=%q operation=%s", retainedSHA, retainedSHACalculated, retainedSHAAlgorithm, retainedSHAOperation)
	}
	if err := database.NewRaw(`SELECT state FROM source_analysis_step WHERE work_id=? AND step='fingerprint'`, work.ID).Scan(ctx, &fpState); err != nil {
		t.Fatalf("read independent fingerprint step: %v", err)
	}
	if fpState != "pending" {
		t.Fatalf("fingerprint state = %q; want pending", fpState)
	}
	fingerprintID, foreignID := uuid.New(), uuid.New()
	foreignVariant := insertAssociationCleanupVariant(t, ctx, database, true)
	if _, err := database.NewRaw(`INSERT INTO media_fingerprint_result
		(id, fpcalc_version, version_banner, algorithm_namespace, algorithm_id, fingerprint,
		 reported_duration, calculated_at, applied_operation_id, parser_contract_version, source_sha256, winning_result_id)
		VALUES (?, '1.4.0', 'fpcalc version 1.4.0', 'chromaprint', 1, 'cached-fingerprint', 1, ?, ?, 1, ?, ?),
		(?, '1.4.0', 'fpcalc version 1.4.0', 'chromaprint', 1, 'other-fingerprint', 1, ?, ?, 1,
		 (SELECT source_sha256 FROM media_variant WHERE id=?), ?)`,
		fingerprintID, inspected, originalOperation, digest, fingerprintID,
		foreignID, inspected, originalOperation, foreignVariant, foreignID).Exec(ctx); err != nil {
		t.Fatalf("insert canonical fingerprint cache: %v", err)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepFingerprint, fingerprintID, "", settings.Platform{},
	); err != nil || reused {
		t.Fatalf("reuse valid fingerprint for explicit rerun = %t, %v; want false without error", reused, err)
	}
	retain(persistence.SourceStepFingerprint, false)
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepFingerprint, foreignID, "", settings.Platform{},
	); err != nil || reused {
		t.Fatalf("reuse fingerprint for another SHA-256 = %t, %v; want false without error", reused, err)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepFingerprint, uuid.New(), "", settings.Platform{},
	); err != nil || reused {
		t.Fatalf("reuse missing fingerprint cache = %t, %v; want false without error", reused, err)
	}
	if _, err := database.NewRaw(`UPDATE source_location SET size_bytes=size_bytes+1 WHERE id=?`, location.ID).Exec(ctx); err != nil {
		t.Fatalf("change current location stat: %v", err)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepFingerprint, fingerprintID, "", settings.Platform{},
	); err != nil || reused {
		t.Fatalf("reuse after current stat changed = %t, %v; want false without error", reused, err)
	}
	if _, err := database.NewRaw(`UPDATE source_location SET size_bytes=? WHERE id=?`, location.SizeBytes, location.ID).Exec(ctx); err != nil {
		t.Fatalf("restore current location stat: %v", err)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepFingerprint, fingerprintID, "", settings.Platform{},
	); err != nil || !reused {
		t.Fatalf("reuse valid retained fingerprint with no fpcalc version argument = %t, %v; want true", reused, err)
	}
	if err := database.NewRaw(`SELECT state,success_fingerprint_result_id,success_reuse_origin
		FROM source_analysis_step WHERE work_id=? AND step='fingerprint'`, work.ID).Scan(ctx, &fpState, &selected, &origin); err != nil {
		t.Fatalf("read selected fingerprint: %v", err)
	}
	if fpState != "succeeded" || selected != fingerprintID || origin != "sha256" {
		t.Fatalf("fingerprint selection = state %q, id %s, origin %q", fpState, selected, origin)
	}
	var canonicalID uuid.UUID
	if err := database.NewRaw(`SELECT media_variant_id FROM source_location WHERE id=?`, location.ID).Scan(ctx, &canonicalID); err != nil || canonicalID != shaVariantID {
		t.Fatalf("canonical location SHA identity = %s, %v; want %s", canonicalID, err, shaVariantID)
	}
	var jobs, workHolds, toolHolds, executions int
	if err := database.NewRaw(`SELECT
		(SELECT count(*) FROM river_job),
		(SELECT count(*) FROM operation_source_work_hold),
		(SELECT count(*) FROM operation_tool_read_hold),
		(SELECT count(*) FROM source_analysis_step WHERE work_id=? AND execution_operation_id IS NOT NULL)`, work.ID).
		Scan(ctx, &jobs, &workHolds, &toolHolds, &executions); err != nil {
		t.Fatalf("check cache reuse side effects: %v", err)
	}
	if jobs != jobsBefore || workHolds != 0 || toolHolds != 0 || executions != 0 {
		t.Fatalf("cache reuse created jobs, holds or execution attribution: %d, %d, %d, %d", jobs, workHolds, toolHolds, executions)
	}

	// A failed target is not an implicit retry target, even when its cache entry
	// and digest remain valid.
	if _, err := database.NewRaw(`UPDATE source_analysis_step SET state='failed',safe_error='prior failure' WHERE work_id=? AND step='probe'`, work.ID).Exec(ctx); err != nil {
		t.Fatalf("mark probe failed: %v", err)
	}
	if reused, err := repository.ReusePendingSourceAnalysisCache(
		ctx, root.ID, work.ID, persistence.SourceStepProbe, probeVariantID, probeVersion, platform,
	); err != nil || reused {
		t.Fatalf("reuse failed probe = %t, %v; want false without error", reused, err)
	}
	if _, err := database.NewRaw(`DELETE FROM operation WHERE id=?`, move.ID).Exec(ctx); err != nil {
		t.Fatalf("retire fixture tools move %s: %v", move.ID, err)
	}

	scan := newSourceScanOperation(t, ctx, database, root, "running")
	candidate := enumerationCandidate(location.RelativePath, location.SizeBytes, location.Mtime)
	if err := repository.AppendSourceScanCandidatesForDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, []persistence.SourceScanCandidateInput{candidate}); err != nil {
		t.Fatal(err)
	}
	if err := repository.ApplySourceEnumeration(ctx, enumerationApply(scan, root, nil)); err != nil {
		t.Fatal(err)
	}
	if err := repository.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "finished", ""); err != nil {
		t.Fatal(err)
	}
	var preserved bool
	if err := database.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM source_analysis_work w
		JOIN source_analysis_step s ON s.work_id=w.id AND s.step='fingerprint'
		JOIN source_location l ON l.id=w.current_location_id
		WHERE w.id=? AND l.id=? AND l.media_variant_id=? AND s.state='succeeded' AND s.success_fingerprint_result_id=?
	)`, work.ID, location.ID, shaVariantID, fingerprintID).Scan(ctx, &preserved); err != nil || !preserved {
		t.Fatalf("unchanged rescan lost the selected fingerprint: preserved=%t err=%v", preserved, err)
	}
}
