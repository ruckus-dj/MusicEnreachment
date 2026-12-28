//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func newMatchingMoveRealMediaFixture(t *testing.T) analysisDispatchFixture {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("native ffmpeg unavailable: %v", err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skipf("native ffprobe unavailable: %v", err)
	}
	banner := func(path string) string {
		t.Helper()
		out, err := exec.Command(path, "-version").Output()
		if err != nil {
			t.Fatalf("read native tool version: %v", err)
		}
		fields := strings.Fields(string(out))
		if len(fields) < 3 || fields[1] != "version" {
			t.Fatalf("unexpected native tool banner: %s", out)
		}
		return fields[2]
	}
	version := banner(ffmpeg)
	if other := banner(ffprobe); version != other {
		t.Fatalf("native ffmpeg and ffprobe versions differ: %s, %s", version, other)
	}
	source, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(t.TempDir(), "source.flac")
	if err := os.WriteFile(temp, source, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(context.Background(), temp, map[string][]string{
		"ARTIST": {"Fixture Artist"}, "ALBUM": {"Fixture Album"}, "TITLE": {"Fixture Track"}, "TRACKNUMBER": {"1"},
	}, nil); err != nil {
		t.Fatalf("tag real FLAC fixture: %v", err)
	}
	source, err = os.ReadFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	fixture := newAnalysisDispatchFixtureWithMetadataBytes(t, source)
	ctx := context.Background()
	relative, err := tools.ManagedRelativePath(tools.PackageFFmpeg, version)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(fixture.toolsRoot, relative)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct{ path, name string }{{ffmpeg, "ffmpeg"}, {ffprobe, "ffprobe"}} {
		in, err := os.Open(entry.path)
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.OpenFile(filepath.Join(dir, analysisProbeExecutableName(t, entry.name)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
		if err != nil {
			_ = in.Close()
			t.Fatal(err)
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		_ = in.Close()
		if copyErr != nil || closeErr != nil {
			t.Fatalf("copy native %s: %v, %v", entry.name, copyErr, closeErr)
		}
	}
	versions, err := tools.NewLifecycle(nil).VerifyInstallation(ctx, fixture.toolsRoot, relative, tools.PackageFFmpeg, version, runtime.GOOS)
	if err != nil {
		t.Fatalf("verify real managed FFmpeg: %v", err)
	}
	canonical, err := tools.CanonicalPackageVersion(versions, tools.PackageFFmpeg, runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(versions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.ExecContext(ctx, `UPDATE tool_installation SET release_identity=?,relative_path=?,executable_verification_output=?::jsonb,version=?,verified_at=?,artifact_identities='{}'::jsonb WHERE id=?`,
		version, relative, string(encoded), canonical, time.Now().UTC(), fixture.installationID); err != nil {
		t.Fatal(err)
	}
	probeBanner, ok := tools.VerifiedExecutableVersion(versions, tools.PackageFFmpeg, "ffprobe", runtime.GOOS)
	if !ok {
		t.Fatal("verified installation lacks ffprobe version")
	}
	fixture.toolSelection = &persistence.SourceAnalysisToolSelection{
		PackageKind: "ffmpeg", InstallationID: fixture.installationID, RelativePath: relative,
		Executable: "ffprobe", Version: canonical, VersionBanner: probeBanner,
	}
	fixture.worker.WithPreparer(service.NewSourceAnalysisPreparer(service.SourceAnalysisPreparerConfig{
		ProbeExecutable: filepath.Join(dir, analysisProbeExecutableName(t, "ffprobe")),
		FFProbeVersion:  probeBanner,
		AnalysisPolicy:  persistence.SourceAnalysisPolicyVersion,
		ProbeResult:     persistence.MediaProbeResult{ID: uuid.New(), SizeBytes: fixture.work.SizeBytes},
		Cache:           fixture.inventory,
		MetadataReader:  metadata.Reader{},
	}))
	if err := fixture.settings.Set(ctx, settings.ActiveFFmpegInstallationKey, fixture.installationID.String()); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func TestMatchingLocalRecheckMoveFrozenPublicationAfterRestartPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("different path", func(t *testing.T) {
		t.Parallel()
		runLocalFallbackAndMusicBrainzRecovery(t, "different position", localRecheckProviderMoveRestart)
	})
	t.Run("same path", func(t *testing.T) {
		t.Parallel()
		runLocalFallbackAndMusicBrainzRecovery(t, "different position", localRecheckProviderSamePathRestart)
	})
}

type matchingMoveAdmissionProbe struct {
	*service.LibraryPublications
	fixture analysisDispatchFixture
}

func (probe matchingMoveAdmissionProbe) PrepareMatchingRecheckMovedPublication(ctx context.Context, snapshot persistence.MatchingRecheckMoveSnapshot) (persistence.PublicationAdmission, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Planning must not block a writer of publication settings. Keep the
	// existing value so this restart test can proceed with the same plan.
	key := settings.ActiveFFmpegInstallationKey
	if err := probe.fixture.settings.Set(probeCtx, key, snapshot.Settings[key]); err != nil {
		return persistence.PublicationAdmission{}, fmt.Errorf("write settings during matching move planning: %w", err)
	}
	// The predecessor is committed, so another transaction need not wait for
	// planning to finish to acquire the locks used by ordinary row writes.
	if _, err := probe.fixture.database.ExecContext(probeCtx, `SELECT id FROM release_track WHERE id=? FOR NO KEY UPDATE NOWAIT`, snapshot.Predecessor.PositionID); err != nil {
		return persistence.PublicationAdmission{}, fmt.Errorf("access predecessor during matching move planning: %w", err)
	}
	return probe.LibraryPublications.PrepareMatchingRecheckMovedPublication(ctx, snapshot)
}

// rebindMatchingRecheckRelease retargets the position's live MusicBrainz
// release binding and requests reconciliation. It returns the replacement
// release, the requested reconciliation generation, and the release key that
// was live before the rebind.
func rebindMatchingRecheckRelease(t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	position uuid.UUID,
) (replacement uuid.UUID, generation int64, priorKey string) {
	t.Helper()
	replacement = uuid.New()
	err := fixture.database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := persistence.AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var provider, old, local, epoch uuid.UUID
		if err := tx.NewRaw(`SELECT b.provider_id,b.provider_release_id,b.local_release_id,n.output_epoch
			FROM provider_local_release b JOIN release_track p ON p.release_id=b.local_release_id
			JOIN provider provider ON provider.id=b.provider_id AND provider.code='musicbrainz'
			CROSS JOIN publication_namespace_state n WHERE p.id=? AND n.singleton=true`, position).
			Scan(ctx, &provider, &old, &local, &epoch); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT provider_key FROM provider_release WHERE id=?`, old).Scan(ctx, &priorKey); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Changed release')`,
			replacement, provider, uuid.NewString()).Exec(ctx); err != nil {
			return err
		}
		if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
			return err
		}
		if err := bindingidentity.ProvisionEntity(ctx, tx, "release", provider, replacement); err != nil {
			return err
		}
		move := bindingidentity.MoveProvisionedSQL("release", "", `provider_id=? AND local_release_id=? AND provider_release_id=?`)
		if n, err := persistence.WriteCatalogBindingForTest(ctx, tx, "release", move, replacement, provider, local, old); err != nil || n != 1 {
			return fmt.Errorf("rebind release binding: rows=%d err=%v", n, err)
		}
		if err := fixture.setup.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"binding_change"}); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &generation)
	})
	if err != nil {
		t.Fatalf("rebind MusicBrainz release binding: %v", err)
	}
	return replacement, generation, priorKey
}

func verifyMatchingMoveRestart(t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	client persistence.RiverInserter, recheck, predecessor uuid.UUID, oldPath, oldHash string, samePath bool,
) {
	t.Helper()
	db := fixture.database
	var operation, position, candidate uuid.UUID
	var job int64
	var frozenText string
	if err := db.NewRaw(`SELECT m.operation_id,m.position_id,m.candidate_generation,o.river_job_id,a.frozen_inputs::text
		FROM matching_local_recheck_publication m JOIN operation o ON o.id=m.operation_id
		JOIN track_publication_attempt a ON a.operation_id=o.id
		WHERE m.recheck_id=? AND m.predecessor_position_id=? AND m.same_path=?`,
		recheck, predecessor, samePath).Scan(ctx, &operation, &position, &candidate, &job, &frozenText); err != nil {
		t.Fatalf("read moved publication handoff: %v", err)
	}
	frozen, err := persistence.DecodePublicationInputs([]byte(frozenText))
	if err != nil || len(frozen.DesiredTags) == 0 {
		t.Fatalf("decode frozen provider projection: %+v, %v", frozen.DesiredTags, err)
	}
	replacement, generation, priorKey := rebindMatchingRecheckRelease(t, ctx, fixture, position)
	var frozenAfter, liveKey string
	if err := db.NewRaw(`SELECT a.frozen_inputs::text,r.provider_key FROM track_publication_attempt a
		JOIN release_track p ON p.id=a.position_id JOIN provider_local_release b ON b.local_release_id=p.release_id
		JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
		WHERE a.operation_id=? AND b.provider_release_id=?`, operation, replacement).Scan(ctx, &frozenAfter, &liveKey); err != nil ||
		frozenAfter != frozenText || liveKey == "" || liveKey == priorKey {
		t.Fatalf("binding change must preserve frozen projection and diverge from prior key %q: live=%q err=%v", priorKey, liveKey, err)
	}
	commands, err := service.NewPublicationJobCommands(1<<20, 64<<10)
	if err != nil {
		t.Fatalf("create native publication commands: %v", err)
	}
	restarted := persistence.NewSetupManagerRepository(db)
	restarted.SetRiverInserter(client)
	executor := service.NewPublicationExecutor(restarted, fixture.registry,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH},
		publication.NewCoordinator(), uuid.New(), commands).WithPreparedCandidateInserter(client)
	worker := NewPublicationWorker(executor, nil)
	deliver := func(id int64, queue string) {
		t.Helper()
		setMatchingRiverJobRunning(t, ctx, db, id)
		if err := worker.Work(ctx, &river.Job[publication.TrackArgs]{
			JobRow: &rivertype.JobRow{ID: id, Attempt: 1, Queue: queue},
			Args:   publication.TrackArgs{OperationID: operation},
		}); err != nil {
			t.Fatalf("deliver %s after restart: %v", queue, err)
		}
	}
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND ownership->'identity'->>'sha256'=?)
		AND NOT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)`, predecessor, oldHash, position).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("predecessor not retained through asset handoff: %v, %v", retained, err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("predecessor file missing before install: %v", err)
	}
	deliver(job, publication.Queue)
	if samePath {
		var transferred bool
		if err := db.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)
			AND NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
			AND EXISTS(SELECT 1 FROM publication_namespace_claim c
				JOIN publication_namespace_reservation n ON n.namespace_claim_id=c.id
				WHERE c.node_kind='file' AND c.owner_position_id=? AND n.position_id=? AND n.generation=?)`,
			predecessor, recheck, position, position, candidate).Scan(ctx, &transferred); err != nil || !transferred {
			t.Fatalf("same-path predecessor and claim not transferred: %v, %v", transferred, err)
		}
	} else if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND ownership->'identity'->>'sha256'=?)
		AND EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)`, predecessor, oldHash, recheck).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("predecessor not retained until finalizer: %v, %v", retained, err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("predecessor file missing before finalizer: %v", err)
	}
	var relative string
	if err := db.NewRaw(`SELECT relative_path FROM track_publication WHERE position_id=? AND generation=?
		AND (metadata_provider_id,metadata_release_id,metadata_track_id)=(?,?,?) AND metadata_release_id<>?`,
		position, candidate, frozen.MetadataSource.ProviderID, frozen.MetadataSource.EditionID, frozen.MetadataSource.ProviderTrackID, replacement).Scan(ctx, &relative); err != nil {
		t.Fatalf("exact destination CURRENT missing: %v", err)
	}
	root, ok, err := fixture.registry.GetOutputDirectory(ctx)
	if err != nil || !ok {
		t.Fatalf("read output root: %v", err)
	}
	destination := filepath.Join(root, filepath.FromSlash(relative))
	if (destination == oldPath) != samePath {
		t.Fatalf("unexpected move from %q to %q", oldPath, destination)
	}
	capture, err := (metadata.Reader{}).Read(ctx, destination, metadata.ReadRequest{})
	if err != nil {
		t.Fatalf("read moved output: %v", err)
	}
	for key, expected := range frozen.DesiredTags {
		if !slices.Equal(capture.Tags[key], expected) {
			t.Fatalf("frozen tag %s=%q, want %q", key, capture.Tags[key], expected)
		}
	}
	var survives bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_reconciliation_request r
		JOIN publication_reconciliation_dirty_scope d ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id
		WHERE r.position_id=? AND r.requested_generation=? AND r.reconciled_generation<r.requested_generation
		AND d.scope='binding_change' AND d.generation=?)
		AND EXISTS(SELECT 1 FROM provider_local_release b JOIN release_track p ON p.release_id=b.local_release_id
			WHERE p.id=? AND b.provider_release_id=?)`, position, generation, generation, position, replacement).Scan(ctx, &survives); err != nil || !survives {
		t.Fatalf("newer binding-change demand lost: %v, %v", survives, err)
	}
}
