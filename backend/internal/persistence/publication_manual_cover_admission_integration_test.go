//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestReleaseCoverBatchOrdersGatesBeforePositionAndIncludesConcurrentFirstPublication(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	releaseID, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	position := positions[0]
	coverGeneration := uuid.New()
	image := releaseCoverPNG(t)
	coverRepository := NewLibraryRepository(db)
	pending, err := coverRepository.SetPendingReleaseCover(ctx, releaseID, 1, coverGeneration, image, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(image)
	if err := SavePublicationCoverDerivativeReady(ctx, db, digest[:], image); err != nil {
		t.Fatal(err)
	}
	repo := NewSetupManagerRepository(db)
	repo.SetPublicationMatchingScorer(func(IncomingGroupingCapture, PublicationProviderTagContext) (*float64, error) {
		return nil, nil
	})
	versions, ffmpegBanner, ffprobeBanner := publicationFFmpegVersionFixture()
	installationID, verified := uuid.New(), time.Now()
	const toolVersion = "ffmpeg 7.0 + ffprobe 7.0"
	installPath := filepath.Join("ffmpeg", "cover-batch")
	if err := repo.CreateInstallation(ctx, &ToolInstallation{
		ID: installationID, PackageKind: "ffmpeg", PlatformGOOS: runtime.GOOS, PlatformGOARCH: runtime.GOARCH,
		SourceName: "fixture", ReleaseIdentity: "cover-batch", RelativePath: installPath, State: "ready",
		Version: toolVersion, ExecutableVerificationOutput: versions, ArtifactIdentities: json.RawMessage(`{}`), VerifiedAt: &verified,
	}); err != nil {
		t.Fatal(err)
	}
	tools := []SourceAnalysisToolSelection{
		{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: filepath.ToSlash(installPath), Executable: "ffmpeg", Version: toolVersion, VersionBanner: ffmpegBanner},
		{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: filepath.ToSlash(installPath), Executable: "ffprobe", Version: toolVersion, VersionBanner: ffprobeBanner},
	}
	// Simulate a first installer owning its position but not having published
	// or locked cover yet. It pins the epoch in shared mode as ordinary
	// installers do. The batch must reach the position wait with the source
	// and provider-config gates already acquired.
	installer, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	if err := AcquireOutputAdmissionGate(ctx, installer); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.ExecContext(ctx, `SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, position); err != nil {
		t.Fatal(err)
	}
	batchDone := make(chan error, 1)
	go func() {
		batch, err := repo.AdmitReleaseCoverApply(ctx, ReleaseCoverApplyAdmission{
			ReleaseID: releaseID, ExpectedEpoch: epoch, ExpectedRevision: pending.Revision,
			ExpectedPendingGeneration: coverGeneration, Tools: tools,
		}, new(publicationAdmissionInserter))
		if err == nil && (batch.SelectedGeneration != coverGeneration || len(batch.Operations) != 1 || batch.Operations[0].PositionID != position) {
			err = fmt.Errorf("unexpected batch after concurrent first publication: %+v", batch)
		}
		batchDone <- err
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, batchDone)
	var sourceAvailable, configAvailable bool
	if err := installer.NewRaw(`SELECT pg_try_advisory_xact_lock(?,?),pg_try_advisory_xact_lock(hashtext(?))`,
		toolsCoordinationNamespace, sourceFingerprintMutationGateKey, "musicbrainz-config").Scan(ctx, &sourceAvailable, &configAvailable); err != nil {
		t.Fatal(err)
	}
	if sourceAvailable || configAvailable {
		t.Fatalf("batch waited before taking an admission gate: source available=%t config available=%t", sourceAvailable, configAvailable)
	}
	if _, err := installer.ExecContext(ctx, `SELECT id FROM local_release WHERE id=? FOR KEY SHARE NOWAIT`, releaseID); err != nil {
		t.Fatalf("batch fenced release before the installer could take its cover FK lock: %v", err)
	}
	if current, err := lockFirstAudioCoverSelection(ctx, installer, PublicationAttemptCoverInput{ReleaseID: releaseID, State: "absent"}); err != nil || !current {
		t.Fatalf("batch did not wait for unpublished position before cover: current=%t error=%v", current, err)
	}
	rewrite := publicationInputsFixture(t, "rewrite").Rewrite
	ownership := mustPublicationJSON(PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: rewrite.Ownership})
	audio := mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: rewrite.AudioFacts})
	const path = "first.flac"
	if _, err := installer.ExecContext(ctx, `INSERT INTO track_publication
		(position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		VALUES (?,?,?,?,?,?,'{"version":1,"tags":{"TITLE":["First"]}}','{}',1,now())`,
		position, epoch, rewrite.CurrentGeneration, path, string(ownership), string(audio)); err != nil {
		t.Fatal(err)
	}
	if err := reservePublicationNamespace(ctx, installer, PublicationAdmission{
		PositionID: position, ExpectedEpoch: epoch, CandidateGeneration: rewrite.CurrentGeneration,
		NamespaceManifest: []PublicationNamespaceNode{{CanonicalKey: path, RelativePath: path, NodeKind: "file"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := installer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-batchDone; err != nil {
		t.Fatal(err)
	}
}
