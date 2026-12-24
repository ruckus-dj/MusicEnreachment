//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReleaseCoverBatchIncludesConcurrentFirstPublicationWithoutLockingDemand(t *testing.T) {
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
	promoting, publish := make(chan struct{}), make(chan struct{})
	barrier := &publicationInstallWriteBarrier{match: "UPDATE release_publication_cover SET revision=revision+1", before: func() {
		close(promoting)
		select {
		case <-publish:
		case <-ctx.Done():
		}
	}}
	repo := NewSetupManagerRepository(db.WithQueryHook(barrier))
	repo.SetPublicationMatchingScorer(func(IncomingGroupingCapture, PublicationProviderTagContext) (*float64, error) {
		return nil, nil
	})
	tools := seedCoverAdmissionTools(t, ctx, repo)
	// Simulate a first installer that reached the selected-cover check before
	// apply. Its CURRENT must be included after the real cover write wins.
	installer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = installer.Rollback() }()
	if current, err := checkFirstAudioCoverSelection(ctx, installer, PublicationAttemptCoverInput{ReleaseID: releaseID, State: "absent"}); err != nil || !current {
		t.Fatalf("first installer lost old cover selection: current=%t error=%v", current, err)
	}
	enqueued, resume := make(chan struct{}), make(chan struct{})
	inserter := &pausedFirstInserter{beforeReturn: func(ctx context.Context) error {
		close(enqueued)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	batchDone := make(chan error, 1)
	go func() {
		batch, err := repo.AdmitReleaseCoverApply(ctx, ReleaseCoverApplyAdmission{
			ReleaseID: releaseID, ExpectedEpoch: epoch, ExpectedRevision: pending.Revision,
			ExpectedPendingGeneration: coverGeneration, Tools: tools,
		}, inserter)
		if err == nil && (batch.SelectedGeneration != coverGeneration || len(batch.Operations) != 1 || batch.Operations[0].PositionID != position) {
			err = fmt.Errorf("unexpected batch after concurrent first publication: %+v", batch)
		}
		batchDone <- err
	}()
	select {
	case <-promoting:
	case err := <-batchDone:
		t.Fatalf("batch returned before cover promotion: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	rewrite := publicationInputsFixture(t, "rewrite").Rewrite
	ownership := mustPublicationJSON(PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: rewrite.Ownership})
	audio := mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: rewrite.AudioFacts})
	const path = "first.flac"
	if _, err := installer.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,?,?,?,'{"version":1,"tags":{"TITLE":["First"]}}','{}',1,now())`,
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
	close(publish)
	select {
	case <-enqueued:
	case err := <-batchDone:
		t.Fatalf("batch completed before enqueue pause: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	producer, cancelProducer := context.WithTimeout(ctx, 3*time.Second)
	defer cancelProducer()
	if err := db.RunInTx(producer, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, positions, []string{"metadata"})
	}); err != nil {
		t.Fatalf("reconciliation producer waited on cover batch: %v", err)
	}
	close(resume)
	if err := <-batchDone; err != nil {
		t.Fatal(err)
	}
	var selected uuid.UUID
	if err := db.NewRaw(`SELECT generation FROM publication_attempt_cover_input WHERE position_id=?`, position).Scan(ctx, &selected); err != nil || selected != coverGeneration {
		t.Fatalf("batch cover receipt generation = %s, %v; want %s", selected, err, coverGeneration)
	}
	var owners int
	if err := db.NewRaw(`SELECT count(*) FROM publication_owner_revision WHERE position_id IN (SELECT id FROM release_track WHERE release_id=?)`, releaseID).Scan(ctx, &owners); err != nil || owners != 1 {
		t.Fatalf("batch left ownership outside the published set: count=%d, error=%v", owners, err)
	}
}

func TestReleaseCoverRetryRejectsChangedSnapshotWithoutLeavingOwnership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, repo, _, _ := prepareManualLyricsCommitFixture(t)
	db, position := f.db, f.guard.ExpectedPositionID
	if _, err := db.ExecContext(ctx, releasePublicationAttemptSQL, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	var releaseID uuid.UUID
	var ownerRevision int64
	if err := db.NewRaw(`SELECT t.release_id,r.revision FROM release_track t JOIN publication_owner_revision r ON r.position_id=t.id WHERE t.id=?`, position).
		Scan(ctx, &releaseID, &ownerRevision); err != nil {
		t.Fatal(err)
	}
	releaseCovers := NewLibraryRepository(db)
	generation, draft := uuid.New(), uuid.New()
	image := releaseCoverPNG(t)
	pending, err := releaseCovers.SetPendingReleaseCover(ctx, releaseID, 1, generation, image, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	selected, err := releaseCovers.ApplyPendingReleaseCover(ctx, releaseID, pending.Revision, generation)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(image)
	if err := SavePublicationCoverDerivativeReady(ctx, db, digest[:], image); err != nil {
		t.Fatal(err)
	}
	inserter := &pausedFirstInserter{beforeReturn: func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err := releaseCovers.SetPendingReleaseCover(ctx, releaseID, selected.Revision, draft, image, "image/png")
		return err
	}}
	batch, err := repo.AdmitReleaseCoverRetry(ctx, ReleaseCoverRetryAdmission{
		ReleaseID: releaseID, ExpectedEpoch: f.guard.Epoch, ExpectedRevision: selected.Revision,
		ExpectedSelectedGeneration: generation, Tools: seedCoverAdmissionTools(t, ctx, repo),
	}, inserter)
	if !errors.Is(err, ErrReleaseCoverConflict) || len(batch.Operations) != 0 || inserter.id == 0 {
		t.Fatalf("retry after concurrent draft = %+v, %v; want rolled-back admission", batch, err)
	}
	cover, err := releaseCovers.ReadReleaseCover(ctx, releaseID)
	if err != nil || !sameOptionalUUID(cover.SelectedGeneration, &generation) || !sameOptionalUUID(cover.PendingGeneration, &draft) {
		t.Fatalf("retry changed cover selection or lost draft: %+v, %v", cover, err)
	}
	var gotRevision int64
	var attempt, job bool
	if err := db.NewRaw(`SELECT revision, EXISTS (SELECT FROM track_publication_attempt WHERE position_id=?), EXISTS (SELECT FROM river_job WHERE id=?)
		FROM publication_owner_revision WHERE position_id=?`, position, inserter.id, position).Scan(ctx, &gotRevision, &attempt, &job); err != nil {
		t.Fatal(err)
	}
	if gotRevision != ownerRevision || attempt || job {
		t.Fatalf("rejected retry left ownership: revision=%d, want %d; attempt=%t river_job=%t", gotRevision, ownerRevision, attempt, job)
	}
}

func seedCoverAdmissionTools(t *testing.T, ctx context.Context, repo *SetupManagerRepository) []SourceAnalysisToolSelection {
	t.Helper()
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
	return []SourceAnalysisToolSelection{
		{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: filepath.ToSlash(installPath), Executable: "ffmpeg", Version: toolVersion, VersionBanner: ffmpegBanner},
		{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: filepath.ToSlash(installPath), Executable: "ffprobe", Version: toolVersion, VersionBanner: ffprobeBanner},
	}
}

const releasePublicationAttemptSQL = `WITH released AS (
	DELETE FROM track_publication_attempt WHERE operation_id=? RETURNING position_id
) ` + advanceReleasedOwnersSQL
