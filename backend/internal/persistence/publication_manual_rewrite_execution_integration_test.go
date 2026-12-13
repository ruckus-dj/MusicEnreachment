//go:build integration

package persistence

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestManualRewriteStartReadsCurrentAndBindsRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, repository, admitted, observation := prepareManualLyricsCommitFixture(t)
	outputRoot := filepath.Join(t.TempDir(), "output")
	toolsRoot := filepath.Join(t.TempDir(), "tools")
	versions, ffmpegBanner, ffprobeBanner := publicationFFmpegVersionFixture()
	verified := time.Now().UTC()
	oldID, activeID := admitted.Tools[0].InstallationID, uuid.New()
	for _, id := range []uuid.UUID{oldID, activeID} {
		if err := repository.CreateInstallation(ctx, &ToolInstallation{
			ID: id, PackageKind: "ffmpeg", PlatformGOOS: runtime.GOOS, PlatformGOARCH: runtime.GOARCH,
			SourceName: "fixture", ReleaseIdentity: id.String(), RelativePath: filepath.FromSlash("ffmpeg/" + id.String()),
			State: "ready", ExecutableVerificationOutput: versions, Version: "ffmpeg 7.0 + ffprobe 7.0",
			ArtifactIdentities: []byte(`{}`), VerifiedAt: &verified,
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE operation SET tools_read_required=true WHERE id=?`, f.guard.OperationID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO operation_tool_read_hold(operation_id,installation_id) VALUES (?,?)`, f.guard.OperationID, oldID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('output_directory',?),('tools_directory',?),('active_ffmpeg_installation_id',?)
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, outputRoot, toolsRoot, activeID.String())
	exec(`UPDATE track_publication SET actual_metadata='{"version":1,"tags":{"TITLE":["current title"],"Lyrics":["old lyrics"]}}'::jsonb
		WHERE position_id=?`, f.guard.ExpectedPositionID)

	chooseTools := func(installation *ToolInstallation) ([]SourceAnalysisToolSelection, error) {
		if installation.ID != activeID {
			t.Fatalf("tool selection read %s, expected active %s", installation.ID, activeID)
		}
		path := filepath.ToSlash(installation.RelativePath)
		return []SourceAnalysisToolSelection{
			{PackageKind: "ffmpeg", InstallationID: installation.ID, RelativePath: path, Executable: "ffmpeg", Version: installation.Version, VersionBanner: ffmpegBanner},
			{PackageKind: "ffmpeg", InstallationID: installation.ID, RelativePath: path, Executable: "ffprobe", Version: installation.Version, VersionBanner: ffprobeBanner},
		}, nil
	}
	if _, err := repository.StartCurrentManualRewrite(ctx, f.guard, filepath.Join(outputRoot, "wrong"), chooseTools); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("start changed output root: %v", err)
	}
	start, err := repository.StartCurrentManualRewrite(ctx, f.guard, outputRoot, chooseTools)
	if err != nil || start == nil {
		t.Fatalf("start manual rewrite: %v / %v", start, err)
	}
	if start.OutputRoot != outputRoot || start.ToolsRoot != toolsRoot ||
		!reflect.DeepEqual(start.Inputs.DesiredTags, map[string][]string{"TITLE": {"current title"}}) ||
		!reflect.DeepEqual(start.Inputs.ManualLyrics, admitted.ManualLyrics) ||
		!reflect.DeepEqual(start.Inputs.Rewrite, admitted.Rewrite) {
		t.Fatalf("worker plan changed rewrite scope or retained stale facts: %+v", start)
	}
	input, valid, err := repository.PublicationManualLyricsPreparationInputs(ctx, f.guard)
	if err != nil || !valid || !reflect.DeepEqual(input, start.Inputs) {
		t.Fatalf("worker plan read = %+v, %v, %v", input, valid, err)
	}
	pinned, _, root, valid, err := repository.PublicationToolsForDelivery(ctx, f.guard)
	if err != nil || !valid || root != toolsRoot || !reflect.DeepEqual(pinned, start.Inputs.Tools) {
		t.Fatalf("worker tool pin = %+v, %q, %v, %v", pinned, root, valid, err)
	}
	result := PublicationResult{Observation: observation, InstalledOwnership: PublicationCurrentOwnership{
		Version:  PublicationCurrentOwnershipVersion,
		Identity: PublicationFileIdentity{SizeBytes: observation.Ownership.ExpectedSize, MTime: observation.Ownership.ExpectedMTime, SHA256: observation.PayloadSHA256},
	}}
	if committed, err := repository.CommitPublicationResult(ctx, f.guard, result); err != nil || committed {
		t.Fatalf("settled without rename evidence: %v, %v", committed, err)
	}
	evidence := result.InstalledOwnership.Identity
	evidence.SHA256 = strings.Repeat("a", 64)
	if err := repository.RecordCurrentManualRewriteCandidate(ctx, f.guard, evidence); err != nil {
		t.Fatalf("record exact candidate: %v", err)
	}
	if committed, err := repository.CommitPublicationResult(ctx, f.guard, result); err != nil || committed {
		t.Fatalf("settled unrelated rename evidence: %v, %v", committed, err)
	}
	result.Observation.PayloadSHA256 = evidence.SHA256
	result.Observation.ActualMetadata = mustJSON(PublicationCommitMetadata{Version: 1, Tags: map[string][]string{
		"TITLE": {"current title"}, "LYRICS": {admitted.ManualLyrics.Value},
	}})
	result.InstalledOwnership.Identity = evidence
	workspace, err := repository.RegisterPublicationWorkspace(ctx, f.guard, PublicationWorkspaceOrdinary, outputRoot)
	if err != nil {
		t.Fatal(err)
	}
	receipt := ordinaryPublicationInstallFixture(input, result.Observation, outputRoot)
	receipt.StagingName, receipt.Result = workspace.ID.String(), result
	exec(`UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, f.guard.ExpectedPositionID)
	if _, current, err := repository.PublicationManualLyricsPreparationInputs(ctx, f.guard); err != nil || current {
		t.Fatalf("accepted stale manual confirmation: %v, %v", current, err)
	}
	if permit, err := repository.BeginOrdinaryPublicationInstall(ctx, f.guard, input, receipt); permit != nil || !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale guarded install = %v, %v", permit, err)
	}
	attempt, err := repository.ReadPublicationAttempt(ctx, f.guard.OperationID)
	if err != nil || attempt == nil || attempt.ManualRewriteStart == nil ||
		!reflect.DeepEqual(attempt.ManualRewriteStart.Candidate, &evidence) {
		t.Fatalf("retained candidate evidence = %+v, %v", attempt, err)
	}
	exec(`UPDATE release_track SET metadata_revision=? WHERE id=?`, admitted.ManualLyrics.ExpectedMetadataRevision, f.guard.ExpectedPositionID)
	permit, err := repository.BeginOrdinaryPublicationInstall(ctx, f.guard, input, receipt)
	if err != nil || permit == nil {
		t.Fatalf("begin guarded install = %v, %v", permit, err)
	}
	guard := f.guard
	guard.OrdinaryInstallLeaseToken = permit.Token
	if committed, err := repository.FinishOrdinaryPublicationInstall(ctx, guard, permit.Token); err != nil || !committed {
		t.Fatalf("could not settle the exact recorded candidate: %v, %v", committed, err)
	}
}
