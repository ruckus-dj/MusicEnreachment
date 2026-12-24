//go:build integration

package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"go.senan.xyz/taglib"
)

const audioUpgradeCrashChildExitCode = 73

type publicationRecoveryCallbackCounts struct {
	AudioTranscodes int `json:"audio_transcodes"`
	MetadataWrites  int `json:"metadata_writes"`
}

type countedPublicationCommandRunner struct {
	runner PublicationCommandRunner
	counts *publicationRecoveryCallbackCounts
}

func (runner *countedPublicationCommandRunner) Run(ctx context.Context, executable string, args ...string) (PublicationCommandResult, error) {
	if strings.HasPrefix(strings.ToLower(filepath.Base(executable)), "ffmpeg") {
		versionQuery := len(args) == 1 && args[0] == "-version"
		if !versionQuery {
			runner.counts.AudioTranscodes++
		}
	}
	return runner.runner.Run(ctx, executable, args...)
}

func (runner *countedPublicationCommandRunner) RunFile(ctx context.Context, request tools.FileCommandRequest) (PublicationCommandResult, error) {
	fileRunner, ok := runner.runner.(PublicationFileCommandRunner)
	if !ok {
		return unavailablePublicationCommand()
	}
	return fileRunner.RunFile(ctx, request)
}

type countedPublicationMetadataWriter struct {
	metadata.Writer
	counts *publicationRecoveryCallbackCounts
}

func (writer countedPublicationMetadataWriter) Write(ctx context.Context, filename string, tags map[string][]string, cover *metadata.Cover) (metadata.WriteResult, error) {
	writer.counts.MetadataWrites++
	return writer.Writer.Write(ctx, filename, tags, cover)
}

func (writer countedPublicationMetadataWriter) WriteWithOptionalAssets(ctx context.Context, filename string, tags map[string][]string, cover *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	writer.counts.MetadataWrites++
	return writer.Writer.WriteWithOptionalAssets(ctx, filename, tags, cover)
}

type audioUpgradeCrashRepository struct {
	*persistence.SetupManagerRepository
	callbackFile string
	counts       *publicationRecoveryCallbackCounts
}

func (repository *audioUpgradeCrashRepository) CommitPublicationResult(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult) (bool, error) {
	callbacks, err := json.Marshal(repository.counts)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(repository.callbackFile, callbacks, 0o600); err != nil {
		return false, err
	}
	os.Exit(audioUpgradeCrashChildExitCode)
	return false, nil
}

func (repository *audioUpgradeCrashRepository) FinishOrdinaryPublicationInstall(
	ctx context.Context, guard persistence.PublicationDeliveryGuard, _ uuid.UUID,
) (bool, error) {
	return repository.CommitPublicationResult(ctx, guard, persistence.PublicationResult{})
}

func TestAudioUpgradePublicationCrashChild(t *testing.T) {
	selected := false
	for _, argument := range os.Args {
		if argument == "-test.run=^TestAudioUpgradePublicationCrashChild$" {
			selected = true
			break
		}
	}
	if !selected {
		return
	}
	var request struct {
		URL          string
		OperationID  string
		Stamp        deliverydiagnostic.ExecutionStamp
		CallbackFile string
	}
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		t.Fatal(err)
	}
	operationID, err := uuid.Parse(request.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(request.URL))), pgdialect.New())
	defer db.Close()
	repository := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	commands, err := NewPublicationJobCommands(4<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	callbacks := &publicationRecoveryCallbackCounts{}
	crashRepository := &audioUpgradeCrashRepository{SetupManagerRepository: repository, callbackFile: request.CallbackFile, counts: callbacks}
	executor := newPublicationExecutor(crashRepository, registry, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), &countedPublicationCommandRunner{runner: commands, counts: callbacks})
	executor.metadata = countedPublicationMetadataWriter{counts: callbacks}
	ctx := deliverydiagnostic.WithExecutionStamp(t.Context(), request.Stamp)
	if err := executor.ExecutePublicationDelivery(ctx, operationID, request.Stamp.JobID, request.Stamp.Attempt); err != nil {
		t.Fatalf("execute child publication until crash boundary: %v", err)
	}
	t.Fatal("child publication unexpectedly returned before crash boundary")
}

func runAudioUpgradeCrashChild(t *testing.T, db *bun.DB, operationID uuid.UUID, stamp deliverydiagnostic.ExecutionStamp, callbackFile string) {
	t.Helper()
	request, err := json.Marshal(struct {
		URL          string
		OperationID  string
		Stamp        deliverydiagnostic.ExecutionStamp
		CallbackFile string
	}{URL: testpostgres.URL(t, db), OperationID: operationID.String(), Stamp: stamp, CallbackFile: callbackFile})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestAudioUpgradePublicationCrashChild$", "-test.count=1")
	command.Stdin = strings.NewReader(string(request))
	output, err := command.CombinedOutput()
	exitError, exited := err.(*exec.ExitError)
	if !exited || exitError.ExitCode() != audioUpgradeCrashChildExitCode {
		t.Fatalf("audio-upgrade child crash boundary exit=%v output=%s", err, output)
	}
}

// This test deliberately starts with the existing publication-source fixture,
// but replaces its test-only source and tool rows before the first admission.
// The initial publication, reconciliation, audio-upgrade admission, candidate
// validation, installation, and settlement all use the production services.
func TestAudioUpgradeReconciliationPreservesRealMultiImageCurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	testAudioUpgradeRealMultiImageCurrentPostgreSQL(t, false)
}

func TestPreparedAudioUpgradeChangedExtensionPostgreSQL(t *testing.T) {
	t.Parallel()
	testAudioUpgradeRealMultiImageCurrentPostgreSQL(t, true)
}

func testAudioUpgradeRealMultiImageCurrentPostgreSQL(t *testing.T, changedExtension bool) {
	ffmpegFromPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("native ffmpeg integration not executed: ffmpeg is unavailable: %v", err)
	}
	ffprobeFromPath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skipf("native ffmpeg integration not executed: ffprobe is unavailable: %v", err)
	}
	if err := requireRegularExecutable(ffmpegFromPath); err != nil {
		t.Skipf("native ffmpeg integration not executed: %v", err)
	}
	if err := requireRegularExecutable(ffprobeFromPath); err != nil {
		t.Skipf("native ffmpeg integration not executed: %v", err)
	}

	var fixtureReleaseID, fixturePositionID, fixtureTrackID uuid.UUID
	var installationID uuid.UUID
	var managedFFmpeg, managedFFprobe, ffprobeBanner string
	var settingsRoot, outputRoot string
	var lifecycleVersions map[string]string
	beforeAdmission := func(ctx context.Context, db *bun.DB, _ *persistence.SetupManagerRepository, releaseID uuid.UUID) {
		fixtureReleaseID = releaseID
		settingsRepo := persistence.NewSettingsRepository(db)
		registry := settings.New(settingsRepo, nil)
		runtimeSettings, err := registry.ReadRuntimeSettings(ctx)
		if err != nil {
			t.Fatalf("read publication fixture settings: %v", err)
		}
		settingsRoot, outputRoot = runtimeSettings.ToolsDirectory, runtimeSettings.OutputDirectory
		if settingsRoot == "" || outputRoot == "" {
			t.Fatal("fixture did not configure managed tool and output roots")
		}
		if err := db.NewRaw(`SELECT id,track_id FROM release_track WHERE release_id=?`, releaseID).Scan(ctx, &fixturePositionID, &fixtureTrackID); err != nil {
			t.Fatal(err)
		}
		if err := settingsRepo.SetMany(ctx, map[string]string{
			settings.PublicationFormatKey:        string(publication.AudioFormatSource),
			settings.PublicationPathTemplateKey:  "Track.{EXT}",
			settings.PublicationRemoveSourcesKey: "false",
			settings.LRCLIBEnabledKey:            "false",
		}); err != nil {
			t.Fatalf("configure real-media publication fixture: %v", err)
		}

		// The shared fixture already created a tool-installation row. Replace its
		// executable files and facts now, before PreviewFirst/AdmitFirst freezes it.
		if err := db.NewRaw(`SELECT id FROM tool_installation WHERE package_kind='ffmpeg' AND state='ready' LIMIT 1`).Scan(ctx, &installationID); err != nil {
			t.Fatalf("find fixture ffmpeg installation: %v", err)
		}
		_, version, err := verifiedBanner(ffmpegFromPath)
		if err != nil {
			t.Fatalf("query PATH ffmpeg version: %v", err)
		}
		_, ffprobeVersion, err := verifiedBanner(ffprobeFromPath)
		if err != nil {
			t.Fatalf("query PATH ffprobe version: %v", err)
		}
		if version != ffprobeVersion {
			t.Fatalf("PATH ffmpeg/ffprobe version identities differ: %q vs %q", version, ffprobeVersion)
		}
		relative, err := tools.ManagedRelativePath(tools.PackageFFmpeg, version)
		if err != nil {
			t.Fatal(err)
		}
		managedDir := filepath.Join(settingsRoot, relative)
		if err := os.MkdirAll(managedDir, 0o755); err != nil {
			t.Fatalf("create managed tool directory: %v", err)
		}
		managedFFmpeg = filepath.Join(managedDir, executableName("ffmpeg"))
		managedFFprobe = filepath.Join(managedDir, executableName("ffprobe"))
		copyRealExecutable(t, ffmpegFromPath, managedFFmpeg)
		copyRealExecutable(t, ffprobeFromPath, managedFFprobe)
		lifecycleVersions, err = tools.NewLifecycle(nil).VerifyInstallation(ctx, settingsRoot, relative, tools.PackageFFmpeg, version, runtime.GOOS)
		if err != nil {
			t.Fatalf("verify copied managed ffmpeg installation: %v", err)
		}
		canonicalVersion, err := tools.CanonicalPackageVersion(lifecycleVersions, tools.PackageFFmpeg, runtime.GOOS)
		if err != nil {
			t.Fatalf("derive canonical version from fresh managed verification: %v", err)
		}
		versionsJSON, err := json.Marshal(lifecycleVersions)
		if err != nil {
			t.Fatal(err)
		}
		verifiedAt := time.Now().UTC()
		if _, err := db.ExecContext(ctx, `UPDATE tool_installation SET release_identity=?,relative_path=?,executable_verification_output=?::jsonb,version=?,verified_at=?,artifact_identities='{}'::jsonb WHERE id=?`, version, relative, string(versionsJSON), canonicalVersion, verifiedAt, installationID); err != nil {
			t.Fatalf("record actual managed executable verification: %v", err)
		}
		if err := settingsRepo.Set(ctx, settings.ActiveFFmpegInstallationKey, installationID.String()); err != nil {
			t.Fatalf("select verified ffmpeg installation: %v", err)
		}
		if err := registry.SetLRCLIBEnabled(ctx, false); err != nil {
			t.Fatalf("disable external lyrics lookup: %v", err)
		}

		var rootPath, relativePath string
		var variantID domain.MediaVariantID
		var workID uuid.UUID
		var locationID uuid.UUID
		var scanOperationID uuid.UUID
		if err := db.NewRaw(`SELECT r.configured_path,l.relative_path,l.media_variant_id,w.id,w.location_id,w.origin_scan_operation_id
			FROM source_root r JOIN source_location l ON l.source_root_id=r.id
			JOIN source_analysis_work w ON w.current_location_id=l.id
			WHERE l.media_variant_id IS NOT NULL LIMIT 1`).Scan(ctx, &rootPath, &relativePath, &variantID, &workID, &locationID, &scanOperationID); err != nil {
			t.Fatalf("read source fixture identity: %v", err)
		}
		primarySource := filepath.Join(rootPath, filepath.FromSlash(relativePath))
		ffprobeBanner, _, err = verifiedBanner(managedFFprobe)
		if err != nil {
			t.Fatalf("query managed ffprobe version: %v", err)
		}
		if err := generateSineFLAC(ctx, managedFFmpeg, primarySource, 22050, 16); err != nil {
			t.Fatalf("generate actual low-quality FLAC source: %v", err)
		}
		if _, err := (metadata.Writer{}).Write(ctx, primarySource, map[string][]string{
			"TITLE": {"Published track"}, "ARTIST": {"Artist"}, "ALBUM": {"Real media reconciliation"},
		}, nil); err != nil {
			t.Fatalf("write fixture source tags: %v", err)
		}
		probe, err := probeRealFile(ctx, managedFFprobe, primarySource)
		if err != nil {
			t.Fatalf("probe actual low-quality FLAC: %v", err)
		}
		capture, err := (metadata.Reader{}).Read(ctx, primarySource, metadata.ReadRequest{CoverInspection: true})
		if err != nil {
			t.Fatalf("read actual source tags: %v", err)
		}
		info, err := os.Stat(primarySource)
		if err != nil {
			t.Fatal(err)
		}
		primaryBytes, err := os.ReadFile(primarySource)
		if err != nil {
			t.Fatal(err)
		}
		primaryID := domain.MediaVariantID(sha256.Sum256(primaryBytes))
		if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,?,now(),'SHA-256')`, primaryID, info.Size()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `WITH relink AS (UPDATE track_source SET media_variant_id=? WHERE media_variant_id=?),
 identity AS (UPDATE source_work_variant_identity SET media_variant_id=? WHERE work_id=?)
 UPDATE media_probe_result SET source_sha256=?,size_bytes=?,ffprobe_version=?,ffprobe_json=?::jsonb,observed_tags=?::jsonb,inspected_at=?,applied_operation_id=?,audio_stream_count=1
			WHERE id=(SELECT success_probe_result_id FROM source_analysis_step WHERE work_id=? AND step='probe')`,
			primaryID, variantID, primaryID, workID, primaryID, info.Size(), ffprobeBanner, string(probe), mustJSONText(t, capture.Tags), info.ModTime().UTC(), scanOperationID, workID); err != nil {
			t.Fatalf("refresh real low-quality probe facts before admission: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE source_location SET media_variant_id=?,size_bytes=?,mtime=?,probe_status='audio' WHERE id=?`, primaryID, info.Size(), info.ModTime().UTC(), locationID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE source_analysis_work SET size_bytes=?,mtime=? WHERE id=?`, info.Size(), info.ModTime().UTC(), workID); err != nil {
			t.Fatal(err)
		}
	}

	var upgradeSource string
	var higherVariantID domain.MediaVariantID
	var expectedHigherProbe []byte
	var expectedArtwork metadata.ArtworkSnapshot
	var expectedTags map[string][]string
	var originalPrimary []byte
	var originalHigher []byte
	var originalHigherModTime time.Time
	var originalCurrentAudio persistence.PersistedAudioFacts
	var committedGeneration uuid.UUID
	var binariesForDelivery toolsManagedExecutables
	preparationCommands, err := NewPublicationJobCommands(4<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	scenario := publicationDeliveryScenario{
		beforeAdmission:     beforeAdmission,
		preparationCommands: preparationCommands,
		run: func(ctx, deliveryCtx context.Context, db *bun.DB, repository *persistence.SetupManagerRepository, _ *PublicationExecutor, operationID uuid.UUID, firstJob int64, source, output, target string, _ []byte) {
			settingsRepo := persistence.NewSettingsRepository(db)
			registry := settings.New(settingsRepo, nil)
			binariesForDelivery = toolsManagedExecutables{ffmpeg: managedFFmpeg, ffprobe: managedFFprobe}
			commands, err := NewPublicationJobCommands(4<<20, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			executor := NewPublicationExecutor(repository, registry, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), commands)
			if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, firstJob, 1); err != nil {
				t.Fatalf("execute initial publication with managed real tools: %v", err)
			}
			attempt, err := repository.ReadPublicationAttempt(ctx, operationID)
			if err != nil || attempt != nil {
				t.Fatalf("initial publication attempt did not settle: %+v, %v", attempt, err)
			}
			destination := filepath.Join(output, filepath.FromSlash(target))
			baselineContext, err := repository.ReadLibraryPublicationContext(ctx, fixtureReleaseID, fixturePositionID)
			if err != nil || baselineContext == nil || baselineContext.Current == nil {
				t.Fatalf("read initial actual CURRENT audio: %+v, %v", baselineContext, err)
			}
			originalCurrentAudio = baselineContext.Current.Audio.Facts
			originalPrimary, err = os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}

			// Establish pre-existing CURRENT-only metadata/artwork, then refresh its
			// witnessed filesystem/metadata facts before reconciliation admission.
			currentCapture, err := (metadata.Reader{}).Read(ctx, destination, metadata.ReadRequest{CoverInspection: true})
			if err != nil {
				t.Fatal(err)
			}
			currentCapture.Tags["LYRICS"] = []string{"[00:00.00]Real CURRENT lyrics\n"}
			if _, err := (metadata.Writer{}).Write(ctx, destination, currentCapture.Tags, nil); err != nil {
				t.Fatalf("write pre-existing CURRENT lyrics: %v", err)
			}
			images := []metadata.ArtworkSnapshotImage{
				{Index: 0, Type: "Front Cover", Description: "retained front", MIME: "image/jpeg", Data: audioUpgradeImage(t, "image/jpeg", colorRGBA(220, 30, 30))},
				{Index: 1, Type: "Back Cover", Description: "retained back", MIME: "image/png", Data: audioUpgradeImage(t, "image/png", colorRGBA(30, 30, 220))},
			}
			for _, image := range images {
				if err := taglib.WriteImageOptions(destination, image.Data, image.Index, image.Type, image.Description, image.MIME); err != nil {
					t.Fatalf("write pre-existing CURRENT artwork %d: %v", image.Index, err)
				}
			}
			currentCapture, err = (metadata.Reader{}).Read(ctx, destination, metadata.ReadRequest{CoverInspection: true, LimitSourceCover: false})
			if err != nil {
				t.Fatal(err)
			}
			currentArtwork, err := metadata.ReadArtworkSnapshot(ctx, destination)
			if err != nil {
				t.Fatal(err)
			}
			if len(currentArtwork.Images) != 2 {
				t.Fatalf("pre-existing CURRENT artwork count=%d, want two", len(currentArtwork.Images))
			}
			expectedArtwork = currentArtwork
			expectedTags = currentCapture.Tags
			assets, err := ObservePublicationAssets(currentCapture)
			if err != nil {
				t.Fatalf("observe pre-existing CURRENT artwork: %v", err)
			}
			currentInfo, err := os.Stat(destination)
			if err != nil {
				t.Fatal(err)
			}
			currentBytes, err := os.ReadFile(destination)
			if err != nil {
				t.Fatal(err)
			}
			currentHash := sha256.Sum256(currentBytes)
			size, mtime := currentInfo.Size(), currentInfo.ModTime().UnixMicro()
			currentIdentity := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(currentHash[:])}
			// Update only the physical/metadata witnesses for this intentionally
			// prepared pre-existing CURRENT. Actual audio remains the captured output.
			if _, err := db.ExecContext(ctx, `UPDATE track_publication SET ownership=?::jsonb,actual_metadata=?::jsonb,actual_assets=?::jsonb WHERE position_id=?`,
				mustJSONText(t, persistence.PublicationCurrentOwnership{Version: persistence.PublicationCurrentOwnershipVersion, Identity: currentIdentity}),
				mustJSONText(t, persistence.PublicationCommitMetadata{Version: 1, Tags: currentCapture.Tags}), mustJSONText(t, assets), fixturePositionID); err != nil {
				t.Fatalf("seed witnessed pre-existing CURRENT metadata/artwork: %v", err)
			}

			// Add a second fully-provenanced source with actual higher-quality media.
			var rootID uuid.UUID
			var rootPath string
			if err := db.NewRaw(`SELECT id,configured_path FROM source_root LIMIT 1`).Scan(ctx, &rootID, &rootPath); err != nil {
				t.Fatal(err)
			}
			upgradeSource = filepath.Join(rootPath, "higher.flac")
			if err := generateSineFLAC(ctx, binariesForDelivery.ffmpeg, upgradeSource, 48000, 24); err != nil {
				t.Fatalf("generate actual higher-quality FLAC source: %v", err)
			}
			if _, err := (metadata.Writer{}).Write(ctx, upgradeSource, map[string][]string{
				"TITLE": {"Published track"}, "ARTIST": {"Artist"}, "ALBUM": {"Real media reconciliation"},
			}, nil); err != nil {
				t.Fatal(err)
			}
			expectedHigherProbe, err = probeRealFile(ctx, binariesForDelivery.ffprobe, upgradeSource)
			if err != nil {
				t.Fatalf("probe actual higher-quality source: %v", err)
			}
			higherCapture, err := (metadata.Reader{}).Read(ctx, upgradeSource, metadata.ReadRequest{Properties: true})
			if err != nil {
				t.Fatal(err)
			}
			higherInfo, err := os.Stat(upgradeSource)
			if err != nil {
				t.Fatal(err)
			}
			originalHigherModTime = higherInfo.ModTime()
			originalHigher, err = os.ReadFile(upgradeSource)
			if err != nil {
				t.Fatal(err)
			}
			var sourceRootID, scanOperation uuid.UUID
			var configured, inventory string
			if err := db.NewRaw(`SELECT id,configured_path,inventory_path FROM source_root LIMIT 1`).Scan(ctx, &sourceRootID, &configured, &inventory); err != nil {
				t.Fatal(err)
			}
			if err := db.NewRaw(`SELECT origin_scan_operation_id FROM source_analysis_work LIMIT 1`).Scan(ctx, &scanOperation); err != nil {
				t.Fatal(err)
			}
			higherVariantID = sha256.Sum256(originalHigher)
			higherLocationID, higherWorkID := uuid.New(), uuid.New()
			if err := insertRealSourceFacts(ctx, db, rootID, configured, inventory, "higher.flac", higherVariantID, higherLocationID, higherWorkID, scanOperation,
				int64(higherInfo.Size()), higherInfo.ModTime().UTC(), string(expectedHigherProbe), ffprobeBanner, higherCapture); err != nil {
				t.Fatalf("insert actual higher-quality source evidence: %v", err)
			}
			metadataResultID := uuid.New()
			metadataTags, err := json.Marshal(higherCapture.Tags)
			if err != nil {
				t.Fatal(err)
			}
			metadataProvenance, err := json.Marshal(higherCapture.Provenance)
			if err != nil {
				t.Fatal(err)
			}
			metadataProperties, err := json.Marshal(higherCapture.Properties)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO media_metadata_result(id,observed_tags,provenance,properties,observed_at,winning_result_id,applied_operation_id) VALUES (?,?::jsonb,?::jsonb,?::jsonb,?,?,?)`,
				metadataResultID, string(metadataTags), string(metadataProvenance), string(metadataProperties), higherInfo.ModTime().UTC(), metadataResultID, scanOperation); err != nil {
				t.Fatalf("insert actual higher-source metadata capture: %v", err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_step(work_id,step,state,success_metadata_result_id,success_reuse_origin) VALUES (?,'metadata','succeeded',?,'executed')`, higherWorkID, metadataResultID); err != nil {
				t.Fatalf("record successful higher-source metadata analysis: %v", err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin,metadata,source_metadata_result_id) VALUES (?,?,?,false,true,'automatic','matching','{}'::jsonb,?)`, uuid.New(), fixtureTrackID, higherVariantID, metadataResultID); err != nil {
				t.Fatalf("associate higher-quality source: %v", err)
			}

			// Request a direct pending update and let LibraryPublications build and
			// freeze its own input witness without a generic reconciliation job.
			var epoch uuid.UUID
			if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
				t.Fatal(err)
			}
			positionID := fixturePositionID
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return repository.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{positionID}, []string{"audio"})
			}); err != nil {
				t.Fatalf("request real publication reconciliation: %v", err)
			}
			inserter, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
			if err != nil {
				t.Fatalf("create River inserter: %v", err)
			}
			repository.SetRiverInserter(inserter)
			reconciliationService := NewLibraryPublications(repository, registry, inserter, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}).
				WithPublicationCoordinator(publication.NewCoordinator()).WithPublicationCommands(commands)
			if err := reconciliationService.ApplyPendingPublicationChanges(ctx, epoch, positionID); err != nil {
				t.Fatalf("apply real pending publication changes: %v", err)
			}
			var genericOperations, genericJobs int
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM operation WHERE kind='publication_reconcile_v1'),
				(SELECT count(*) FROM river_job WHERE kind='publication_reconcile_v1')`).Scan(ctx, &genericOperations, &genericJobs); err != nil || genericOperations != 0 || genericJobs != 0 {
				t.Fatalf("generic reconciliation operations=%d jobs=%d err=%v", genericOperations, genericJobs, err)
			}
			var upgradeAttempt persistence.TrackPublicationAttempt
			if err := db.NewSelect().Model(&upgradeAttempt).Where("position_id=?", positionID).Scan(ctx); err != nil {
				t.Fatalf("read reconciliation-admitted upgrade attempt: %v", err)
			}
			if upgradeAttempt.OperationID == uuid.Nil {
				t.Fatal("reconciliation did not admit an audio upgrade attempt")
			}
			frozen, err := persistence.DecodePublicationInputs(upgradeAttempt.FrozenInputs)
			if err != nil {
				t.Fatal(err)
			}
			if frozen.Audio == nil || frozen.Audio.MediaVariantID != higherVariantID || frozen.AudioUpgrade == nil || len(frozen.AudioUpgrade.Current.ArtworkInventory) != 2 {
				t.Fatalf("reconciliation froze unexpected source/CURRENT witness: %+v", frozen)
			}
			// A repeated request arriving while the upgrade is queued must survive
			// without starting another preparation for this position.
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return repository.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{positionID}, []string{"audio"})
			}); err != nil {
				t.Fatal(err)
			}
			if err := reconciliationService.ApplyPendingPublicationChanges(ctx, epoch, positionID); err != nil {
				t.Fatalf("recheck queued upgrade: %v", err)
			}
			var retainedAttempt uuid.UUID
			if err := db.NewRaw(`SELECT operation_id FROM track_publication_attempt WHERE position_id=?`, positionID).Scan(ctx, &retainedAttempt); err != nil || retainedAttempt != upgradeAttempt.OperationID {
				t.Fatalf("queued upgrade replaced or duplicated: %v, %v", retainedAttempt, err)
			}
			// A new saved analysis result for the same source version can
			// refine source-only encoder tags without changing the grant.
			const freshEncoder = "Reanalysed source after the upgrade was admitted"
			freshMetadata := uuid.New()
			if _, err := db.ExecContext(ctx, `INSERT INTO media_metadata_result
				(id,observed_tags,provenance,properties,observed_at,winning_result_id,applied_operation_id)
				SELECT ?,jsonb_set(observed_tags,'{ENCODEDBY}',jsonb_build_array(?::text)),provenance,properties,now(),?,applied_operation_id
				FROM media_metadata_result WHERE id=?`, freshMetadata, freshEncoder, freshMetadata, metadataResultID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET success_metadata_result_id=? WHERE work_id=? AND step='metadata'`,
				freshMetadata, higherWorkID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE track_source SET source_metadata_result_id=? WHERE track_id=? AND media_variant_id=?`,
				freshMetadata, fixtureTrackID, higherVariantID); err != nil {
				t.Fatal(err)
			}
			upgradedTags := cloneTagMap(expectedTags)
			upgradedTags["ENCODEDBY"] = []string{freshEncoder}
			upgradeOperation := upgradeAttempt.OperationID
			upgradeOp, err := repository.GetOperation(ctx, upgradeOperation)
			if err != nil || upgradeOp == nil || upgradeOp.RiverJobID == nil {
				t.Fatalf("read admitted upgrade operation: %+v, %v", upgradeOp, err)
			}
			upgradeJob := *upgradeOp.RiverJobID
			crashCtx := startStampedPublicationTestDelivery(t, ctx, db, upgradeJob, 1)
			crashStamp, ok := deliverydiagnostic.ExecutionStampFromContext(crashCtx)
			if !ok {
				t.Fatal("crash fixture has no execution stamp")
			}
			callbackFile := filepath.Join(t.TempDir(), "audio-upgrade-crash-callbacks.json")
			runAudioUpgradeCrashChild(t, db, upgradeOperation, crashStamp, callbackFile)
			var callbacks publicationRecoveryCallbackCounts
			callbackBytes, err := os.ReadFile(callbackFile)
			if err != nil {
				t.Fatalf("read post-crash publication callback counts: %v", err)
			}
			if err := json.Unmarshal(callbackBytes, &callbacks); err != nil {
				t.Fatalf("decode post-crash publication callback counts: %v", err)
			}
			if callbacks.AudioTranscodes == 0 || callbacks.MetadataWrites == 0 {
				t.Fatalf("crash boundary did not exercise preparation callbacks: %+v", callbacks)
			}
			projected, err := repository.ReadPublicationAttempt(ctx, upgradeOperation)
			if err != nil || projected == nil || projected.ExecutionStart == nil || projected.ExecutionStart.NativeResult == nil ||
				projected.ExecutionStart.Inputs.Audio == nil ||
				projected.ExecutionStart.Inputs.Audio.AnalysedMetadata == nil ||
				projected.ExecutionStart.Inputs.Audio.AnalysedMetadata.MetadataResultID != freshMetadata ||
				projected.ExecutionStart.Inputs.Audio.MediaVariantID != higherVariantID {
				t.Fatalf("upgrade receipt did not pin the latest evidence for the same admitted source: %+v, %v", projected, err)
			}
			callbacksBeforeRecovery := callbacks
			var executionState string
			var executionBoot uuid.UUID
			if err := db.NewRaw(`SELECT state,boot_uuid FROM publication_execution_claim WHERE operation_id=?`, upgradeOperation).Scan(ctx, &executionState, &executionBoot); err != nil || executionState != "executing" || executionBoot == uuid.Nil {
				t.Fatalf("crashed delivery claim = %q/%s, %v; want retained executing claim", executionState, executionBoot, err)
			}
			interruptedTarget := filepath.Join(output, filepath.FromSlash(target))
			installedBeforeRecovery, err := (metadata.Reader{}).Read(ctx, interruptedTarget, metadata.ReadRequest{CoverInspection: true})
			if err != nil || !reflect.DeepEqual(installedBeforeRecovery.Tags, upgradedTags) {
				t.Fatalf("interrupted automatic-upgrade target = %#v, %v; want complete CURRENT tags", installedBeforeRecovery.Tags, err)
			}
			interruptedInfo, err := os.Stat(interruptedTarget)
			if err != nil {
				t.Fatalf("stat installed target before adoption: %v", err)
			}
			interruptedBytes, err := os.ReadFile(interruptedTarget)
			if err != nil {
				t.Fatalf("read installed target before adoption: %v", err)
			}
			higherBeforeRecovery, err := os.ReadFile(upgradeSource)
			if err != nil || !reflect.DeepEqual(higherBeforeRecovery, originalHigher) {
				t.Fatalf("higher-quality source changed before interruption recovery: %v", err)
			}
			if !reflect.DeepEqual(expectedHigherProbe, mustProbeAgain(t, ctx, binariesForDelivery.ffprobe, upgradeSource)) {
				t.Fatal("frozen higher source probe no longer matches its file before interruption recovery")
			}
			if err := os.Remove(upgradeSource); err != nil {
				t.Fatalf("make frozen automatic-upgrade source unavailable: %v", err)
			}
			association := projected.ExecutionStart.Inputs.Audio.ApprovedAssociationID
			if association == nil {
				t.Fatal("automatic upgrade did not retain the approved association")
			}
			if _, err := db.ExecContext(ctx, `UPDATE track_source SET selected=false WHERE id=?`, *association); err != nil {
				t.Fatal(err)
			}
			upgradeCtx := startStampedPublicationTestDelivery(t, ctx, db, upgradeJob, 2)
			recoveryCommands := &countedPublicationCommandRunner{runner: commands, counts: &callbacks}
			upgradeExecutor := NewPublicationExecutor(repository, registry, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), recoveryCommands)
			upgradeExecutor.metadata = countedPublicationMetadataWriter{counts: &callbacks}
			if err := upgradeExecutor.ExecutePublicationDelivery(upgradeCtx, upgradeOperation, upgradeJob, 2); err != nil {
				t.Fatalf("adopt interrupted real-media audio upgrade without its source: %v", err)
			}
			if callbacks != callbacksBeforeRecovery {
				t.Fatalf("interrupted-target adoption changed transcode/metadata-write callbacks: before=%+v after=%+v", callbacksBeforeRecovery, callbacks)
			}
			recoveredInfo, err := os.Stat(interruptedTarget)
			if err != nil || !samePublicationCandidateMeasurement(interruptedInfo, recoveredInfo) {
				t.Fatalf("interrupted-target adoption installed or changed the target: before=%v after=%v err=%v", interruptedInfo, recoveredInfo, err)
			}
			recoveredBytes, err := os.ReadFile(interruptedTarget)
			if err != nil || !reflect.DeepEqual(recoveredBytes, interruptedBytes) {
				t.Fatalf("interrupted-target adoption changed installed bytes: %v", err)
			}
			if _, err := os.Stat(upgradeSource); !os.IsNotExist(err) {
				t.Fatalf("audio-upgrade recovery unexpectedly recreated its unavailable source: %v", err)
			}
			if err := os.WriteFile(upgradeSource, originalHigher, 0o600); err != nil {
				t.Fatalf("restore higher-quality source for subsequent scenario: %v", err)
			}
			if err := os.Chtimes(upgradeSource, originalHigherModTime, originalHigherModTime); err != nil {
				t.Fatalf("restore higher-quality source observation for subsequent scenario: %v", err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE track_source SET selected=true WHERE id=?`, *association); err != nil {
				t.Fatal(err)
			}
			committedGeneration = upgradeAttempt.CandidateGeneration
			currentContext, err := repository.ReadLibraryPublicationContext(ctx, fixtureReleaseID, positionID)
			if err != nil || currentContext == nil || currentContext.Current == nil || currentContext.Current.Record.Generation != committedGeneration {
				t.Fatalf("read upgraded CURRENT: %+v, %v", currentContext, err)
			}
			if currentContext.Current.Audio.Facts.SampleRate == nil || *currentContext.Current.Audio.Facts.SampleRate != 48000 || currentContext.Current.Audio.Facts.BitDepth == nil || *currentContext.Current.Audio.Facts.BitDepth != 24 {
				t.Fatalf("upgraded audio facts = %+v, want actual 24-bit/48-kHz FLAC", currentContext.Current.Audio.Facts)
			}
			if publication.CompareQuality(audioUpgradeQualityCandidate(currentContext.Current.Audio.Facts), audioUpgradeQualityCandidate(originalCurrentAudio)) != publication.QualityBetter {
				t.Fatalf("actual upgraded audio is not strictly better: before=%+v after=%+v", originalCurrentAudio, currentContext.Current.Audio.Facts)
			}
			installed := filepath.Join(output, filepath.FromSlash(currentContext.Current.Record.RelativePath))
			if currentContext.Current.Record.RelativePath != target {
				t.Fatalf("audio upgrade changed target path %q to %q", target, currentContext.Current.Record.RelativePath)
			}
			finalCapture, err := (metadata.Reader{}).Read(ctx, installed, metadata.ReadRequest{CoverInspection: true, LimitSourceCover: false})
			if err != nil || !reflect.DeepEqual(finalCapture.Tags, upgradedTags) {
				t.Fatalf("upgraded publication tags/lyrics = %#v, want %#v (err=%v)", finalCapture.Tags, upgradedTags, err)
			}
			finalArtwork, err := metadata.ReadArtworkSnapshot(ctx, installed)
			if err != nil || !sameArtworkSnapshot(finalArtwork, expectedArtwork) {
				t.Fatalf("upgraded CURRENT artwork changed: inventory=%+v err=%v", finalArtwork.ArtworkInventory(), err)
			}
			settledOperation, err := repository.GetOperation(ctx, upgradeOperation)
			if err != nil || settledOperation == nil || settledOperation.State != "succeeded" {
				t.Fatalf("audio-upgrade operation did not succeed: %+v, %v", settledOperation, err)
			}
			for _, table := range []string{"track_publication_attempt", "publication_execution_claim", "publication_source_hold", "operation_tool_read_hold"} {
				var count int
				if err := db.NewRaw(`SELECT count(*) FROM `+table+` WHERE operation_id=?`, upgradeOperation).Scan(ctx, &count); err != nil || count != 0 {
					t.Fatalf("successful upgrade retained %s=%d, err=%v", table, count, err)
				}
			}
			primaryAfter, err := os.ReadFile(source)
			if err != nil || !reflect.DeepEqual(primaryAfter, originalPrimary) {
				t.Fatalf("original source changed during upgrade: %v", err)
			}
			// Explicitly republish the already-selected higher-quality source using a
			// changed extension/path template. Admission must retain the old CURRENT
			// as cleanup authority until the real delivery commits the new container.
			oldCurrent := currentContext.Current
			republishFormat := publication.AudioFormatMKA
			republishExtension := "mka"
			if changedExtension {
				republishFormat = publication.AudioFormatM4A
				republishExtension = "m4a"
			}
			if err := settingsRepo.SetMany(ctx, map[string]string{
				settings.PublicationFormatKey:       string(republishFormat),
				settings.PublicationPathTemplateKey: "Moved/current-inspection.{EXT}",
			}); err != nil {
				t.Fatalf("configure changed-path Matroska republish: %v", err)
			}
			republishService := NewLibraryPublications(repository, registry, inserter, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}).
				WithPublicationCoordinator(publication.NewCoordinator()).WithPublicationCommands(commands)
			republishPreview, err := republishService.PreviewSourceRepublishRetainingSelection(ctx, fixtureReleaseID, positionID, firstPublicationPreviewModeOrdinary)
			if err != nil || republishPreview.ConfirmationCapability == nil || republishPreview.ConfirmationCapability.Status != "ready" {
				t.Fatalf("preview changed-path selected-source republish: capability=%+v err=%v blockers=%v", republishPreview.ConfirmationCapability, err, republishPreview.Blockers)
			}
			if republishPreview.Current == nil || republishPreview.Current.Record.RelativePath != oldCurrent.Record.RelativePath || republishPreview.Current.Record.Generation != committedGeneration {
				t.Fatalf("republish preview lost old CURRENT: %+v", republishPreview.Current)
			}
			republishOperation, err := republishService.AdmitSourceRepublishRetainingSelection(ctx, fixtureReleaseID, positionID, SourceRepublishConfirmation{
				PreviewDigest: republishPreview.ContextDigest, ExpectedEpoch: republishPreview.Epoch,
				ExpectedGeneration: republishPreview.ConfirmationCapability.CurrentGeneration, Mode: firstPublicationPreviewModeOrdinary,
			})
			if err != nil {
				t.Fatalf("admit changed-path selected-source republish: %v", err)
			}
			republishAttempt, err := repository.ReadPublicationAttempt(ctx, republishOperation)
			if err != nil || republishAttempt == nil {
				t.Fatalf("read admitted changed-path attempt: %+v, %v", republishAttempt, err)
			}
			republishInputs, err := persistence.DecodePublicationInputs(republishAttempt.FrozenInputs)
			if err != nil || republishInputs.SourceRepublish == nil || republishInputs.SourceRepublish.Current.RelativePath != oldCurrent.Record.RelativePath || republishInputs.SourceRepublish.Current.Generation != committedGeneration {
				t.Fatalf("frozen source-republish CURRENT = %+v, err=%v", republishInputs.SourceRepublish, err)
			}
			republishOp, err := repository.GetOperation(ctx, republishOperation)
			if err != nil || republishOp == nil || republishOp.RiverJobID == nil {
				t.Fatalf("read changed-path republish operation: %+v, %v", republishOp, err)
			}
			republishJob := *republishOp.RiverJobID
			republishCtx := startStampedPublicationTestDelivery(t, ctx, db, republishJob, 1)
			if err := upgradeExecutor.ExecutePublicationDelivery(republishCtx, republishOperation, republishJob, 1); err != nil {
				t.Fatalf("execute real changed-path source republish: %v", err)
			}
			newContext, err := repository.ReadLibraryPublicationContext(ctx, fixtureReleaseID, positionID)
			if err != nil || newContext == nil || newContext.Current == nil {
				t.Fatalf("read republished CURRENT: %+v, %v", newContext, err)
			}
			if newContext.Current.Record.RelativePath != "Moved/current-inspection."+republishExtension || newContext.Current.Record.Generation == committedGeneration {
				t.Fatalf("republished CURRENT path/generation = %q/%s", newContext.Current.Record.RelativePath, newContext.Current.Record.Generation)
			}
			newPath := filepath.Join(output, filepath.FromSlash(newContext.Current.Record.RelativePath))
			newProbe, err := probeRealFile(ctx, managedFFprobe, newPath)
			if err != nil {
				t.Fatalf("ffprobe real Matroska republish: %v", err)
			}
			var probeDocument struct {
				Streams []struct {
					CodecType        string `json:"codec_type"`
					CodecName        string `json:"codec_name"`
					SampleRate       string `json:"sample_rate"`
					BitsPerRawSample string `json:"bits_per_raw_sample"`
				} `json:"streams"`
				Format struct {
					Name string `json:"format_name"`
				} `json:"format"`
			}
			expectedCodec, expectedContainer := "flac", "matroska"
			if changedExtension {
				expectedCodec, expectedContainer = "alac", "mp4"
			}
			if err := json.Unmarshal(newProbe, &probeDocument); err != nil || len(probeDocument.Streams) != 1 || probeDocument.Streams[0].CodecType != "audio" || probeDocument.Streams[0].CodecName != expectedCodec || probeDocument.Streams[0].SampleRate != "48000" || probeDocument.Streams[0].BitsPerRawSample != "24" || !strings.Contains(probeDocument.Format.Name, expectedContainer) {
				t.Fatalf("native Matroska/FLAC stream shape = %+v err=%v", probeDocument, err)
			}
			if _, err := os.Stat(destination); err != nil {
				t.Fatalf("old CURRENT disappeared before cleanup authority was consumed: %v", err)
			}
			var cleanupCount int
			if err := db.NewRaw(`SELECT count(*) FROM obsolete_publication_output_cleanup WHERE position_id=? AND relative_path=? AND generation=?`, positionID, oldCurrent.Record.RelativePath, committedGeneration).Scan(ctx, &cleanupCount); err != nil || cleanupCount != 1 {
				t.Fatalf("old CURRENT cleanup authority count=%d err=%v", cleanupCount, err)
			}

			if pending, err := repository.ReadPendingPublicationUpdate(ctx, epoch, positionID); err != nil || pending == nil {
				t.Fatalf("queued follow-up did not survive installation: %+v, %v", pending, err)
			}
			if err := reconciliationService.ApplyPendingPublicationChanges(ctx, epoch, positionID); err != nil {
				t.Fatalf("recheck installed audio: %v", err)
			}
			var duplicates int
			if err := db.NewRaw(`SELECT count(*) FROM track_publication_attempt WHERE position_id=?`, positionID).Scan(ctx, &duplicates); err != nil || duplicates != 0 {
				t.Fatalf("already-installed audio prepared again: attempts=%d, error=%v", duplicates, err)
			}
			if pending, err := repository.ReadPendingPublicationUpdate(ctx, epoch, positionID); err != nil || pending != nil {
				t.Fatalf("satisfied audio follow-up was not acknowledged: %+v, %v", pending, err)
			}

			// A manual matching result is a separate authority from the
			// reconciliation that produced our earlier CURRENT.
			beforeReceipt := newContext.Current
			if changedExtension {
				if err := settingsRepo.Set(ctx, settings.PublicationFormatKey, string(publication.AudioFormatSource)); err != nil {
					t.Fatal(err)
				}
			}
			beforeAuthority, err := repository.ReadPositionSourceAuthority(ctx, positionID)
			if err != nil || beforeAuthority == nil {
				t.Fatalf("read source authority before matching-receipt upgrade: %+v, %v", beforeAuthority, err)
			}
			beforeArtwork, err := metadata.ReadArtworkSnapshot(ctx, newPath)
			if err != nil {
				t.Fatal(err)
			}
			receiptLocation, receiptWork := uuid.New(), uuid.New()
			const receiptRelative = "confirmed-96k.flac"
			receiptNative := filepath.Join(configured, receiptRelative)
			if err := generateSineFLAC(ctx, managedFFmpeg, receiptNative, 96000, 24); err != nil {
				t.Fatal(err)
			}
			probe, err := probeRealFile(ctx, managedFFprobe, receiptNative)
			if err != nil {
				t.Fatal(err)
			}
			capture, err := (metadata.Reader{}).Read(ctx, receiptNative, metadata.ReadRequest{Properties: true})
			if err != nil {
				t.Fatal(err)
			}
			receiptBytes, err := os.ReadFile(receiptNative)
			if err != nil {
				t.Fatal(err)
			}
			receiptVariant := domain.MediaVariantID(sha256.Sum256(receiptBytes))
			info, err := os.Stat(receiptNative)
			if err != nil {
				t.Fatal(err)
			}
			if err := insertRealSourceFacts(ctx, db, rootID, configured, inventory, receiptRelative, receiptVariant, receiptLocation,
				receiptWork, scanOperation, info.Size(), sourceScanMtime(info.ModTime()), string(probe), ffprobeBanner, capture); err != nil {
				t.Fatalf("insert confirmed source evidence: %v", err)
			}
			if _, err := db.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
				VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), fixtureTrackID, receiptVariant).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			receipt := seedFirstPublicationMatchingReceipt(t, ctx, db, fixtureReleaseID, positionID, fixtureTrackID, receiptVariant, receiptWork)
			bound, err := repository.ReadReceiptBoundTrackSourceIDs(ctx, positionID)
			if _, excluded := bound[receipt.TrackSourceID]; err != nil || !excluded {
				t.Fatalf("manual confirmation must be excluded from automatic quality reconciliation: %v, %v", bound, err)
			}
			preview, err := republishService.PreviewFromMatchingReceipt(ctx, fixtureReleaseID, positionID, *receipt, nil)
			if err != nil || preview.ConfirmationCapability == nil || preview.ConfirmationCapability.Status != "ready" ||
				len(preview.SourceCandidates) != 1 || preview.SelectedSource == nil || preview.SelectedSource.AssociationID != receipt.TrackSourceID ||
				preview.SelectedSource.LocationID != receiptLocation || preview.SelectedSource.MediaVariantID != receiptVariant {
				t.Fatalf("preview confirmed higher-quality source: %+v, %v", preview, err)
			}
			choice := FirstPublicationSourceChoice{LocationID: receiptLocation, MediaVariantID: receiptVariant, StreamIndex: preview.SelectedSource.StreamIndex}
			if changedExtension {
				repeated, err := republishService.PreviewFromMatchingReceipt(ctx, fixtureReleaseID, positionID, *receipt, &choice)
				if err != nil || repeated.ConfirmationCapability == nil || repeated.ConfirmationCapability.Status != "ready" ||
					preview.ContextDigest == "" || repeated.ContextDigest != preview.ContextDigest ||
					strings.Join(repeated.ResolvedPathComponents, "/") != "Moved/current-inspection.flac" ||
					repeated.Current == nil || repeated.Current.Record.RelativePath != "Moved/current-inspection.m4a" ||
					repeated.Current.Record.Generation != beforeReceipt.Record.Generation {
					t.Fatalf("repeated preview must bind the same unreserved target and CURRENT: %+v, %v", repeated, err)
				}
			}
			op, err := republishService.AdmitFromMatchingReceipt(ctx, fixtureReleaseID, positionID, FirstPublicationConfirmation{
				ExpectedEpoch: preview.Epoch, ExpectedGeneration: &beforeReceipt.Record.Generation, PreviewDigest: preview.ContextDigest, Receipt: receipt,
				SourceChoice: &choice,
			})
			if err != nil {
				t.Fatalf("admit confirmed higher-quality source: %v", err)
			}
			if _, err := db.NewRaw(`DELETE FROM track_source WHERE id=?`, receipt.TrackSourceID).Exec(ctx); err == nil ||
				!strings.Contains(err.Error(), "publication_source_hold_receipt_pin_fkey") {
				t.Fatalf("expected the exact receipt pin foreign key to reject deletion: %v", err)
			}
			receiptOp, err := repository.GetOperation(ctx, op)
			if err != nil || receiptOp == nil || receiptOp.RiverJobID == nil {
				t.Fatalf("read receipt upgrade operation: %+v, %v", receiptOp, err)
			}
			// Production still routes upgrades serially. Force only this registered
			// TrackArgs delivery onto the preparation queue to exercise the dormant
			// preparation/installer handoff without changing production routing.
			var jobKind, jobQueue string
			if err := db.NewRaw(`SELECT kind,queue FROM river_job WHERE id=?`, *receiptOp.RiverJobID).Scan(ctx, &jobKind, &jobQueue); err != nil ||
				jobKind != (publication.TrackArgs{}).Kind() || jobQueue != publication.Queue {
				t.Fatalf("admitted upgrade River job = %q/%q, %v", jobKind, jobQueue, err)
			}
			if _, err := db.NewRaw(`UPDATE river_job SET queue=? WHERE id=?`, publication.PreparationQueue, *receiptOp.RiverJobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			receiptExecutor := NewPublicationExecutor(repository, registry, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), commands).
				WithPreparedCandidateInserter(inserter)
			prepareCtx := startStampedPublicationTestDelivery(t, ctx, db, *receiptOp.RiverJobID, 1)
			if err := receiptExecutor.ExecutePublicationPreparationDelivery(prepareCtx, op, *receiptOp.RiverJobID, 1); err != nil {
				t.Fatalf("prepare matching-receipt upgrade: %v", err)
			}
			prepared, err := repository.ReadPublicationAttempt(ctx, op)
			if err != nil || prepared == nil || prepared.PreparedCandidate == nil {
				t.Fatalf("read durable upgrade receipt: %+v, %v", prepared, err)
			}
			candidate := prepared.PreparedCandidate
			candidatePath := filepath.Join(output, publicationStagingTechnicalDir, publicationStagingDir, candidate.DirectoryName, candidate.FileName)
			candidateBytes, err := os.ReadFile(candidatePath)
			if err != nil {
				t.Fatal(err)
			}
			beforeInstall, err := os.ReadFile(newPath)
			if err != nil || reflect.DeepEqual(beforeInstall, candidateBytes) {
				t.Fatalf("preparation changed CURRENT or failed to upgrade bytes: %v", err)
			}
			installOp, err := repository.GetOperation(ctx, op)
			if err != nil || installOp == nil || installOp.RiverJobID == nil || *installOp.RiverJobID == *receiptOp.RiverJobID {
				t.Fatalf("read installer handoff: %+v, %v", installOp, err)
			}
			installJob := *installOp.RiverJobID
			installedPath := newPath
			expectedRelative := beforeReceipt.Record.RelativePath
			if changedExtension {
				expectedRelative = "Moved/current-inspection.flac"
				installedPath = filepath.Join(output, filepath.FromSlash(expectedRelative))
				if _, err := os.Lstat(installedPath); !os.IsNotExist(err) {
					t.Fatalf("changed-extension target must be absent before install: %v", err)
				}
			}
			if err := db.NewRaw(`SELECT kind,queue FROM river_job WHERE id=?`, installJob).Scan(ctx, &jobKind, &jobQueue); err != nil ||
				jobKind != (publication.TrackArgs{}).Kind() || jobQueue != publication.Queue {
				t.Fatalf("installer River job = %q/%q, %v", jobKind, jobQueue, err)
			}
			deliver := func(executor *PublicationExecutor, attempt int) error {
				t.Helper()
				installCtx := startStampedPublicationTestDelivery(t, ctx, db, installJob, attempt)
				return executor.ExecutePublicationDelivery(installCtx, op, installJob, attempt)
			}
			installAttempt := 1
			if !changedExtension {
				// A mismatched modification time revokes permission to replace
				// CURRENT even when the path and file size still match.
				info, err := os.Stat(newPath)
				if err != nil {
					t.Fatal(err)
				}
				writeCurrent := func(content []byte, mtime time.Time) {
					t.Helper()
					if err := os.WriteFile(newPath, content, info.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(newPath, mtime, mtime); err != nil {
						t.Fatal(err)
					}
				}
				stale := append([]byte(nil), beforeInstall...)
				stale[0] ^= 1
				writeCurrent(stale, info.ModTime().Add(2*time.Second))
				if err := deliver(receiptExecutor, installAttempt); err == nil || !strings.Contains(err.Error(), "current publication file version changed") {
					t.Fatalf("installer accepted a changed predecessor: %v", err)
				}
				preserved, err := os.ReadFile(newPath)
				if err != nil || !reflect.DeepEqual(stale, preserved) {
					t.Fatalf("refusing a stale predecessor must leave it untouched: %v", err)
				}
				writeCurrent(beforeInstall, info.ModTime())
				installAttempt++

				preparedInfo, err := os.Stat(candidatePath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(candidatePath, info.Size()); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(candidatePath, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				size, mtime := info.Size(), info.ModTime().UnixMicro()
				stamp := *candidate
				stamp.Result.Observation.Ownership.ExpectedSize = &size
				stamp.Result.InstalledOwnership.Identity.SizeBytes = &size
				stamp.Result.InstalledOwnership.Identity.MTime = &mtime
				writeReceipt := func(value persistence.PublicationPreparedCandidate) {
					t.Helper()
					raw, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.NewRaw(`UPDATE track_publication_attempt SET prepared_candidate=?::jsonb WHERE operation_id=?`, string(raw), op).Exec(ctx); err != nil {
						t.Fatal(err)
					}
				}
				writeReceipt(stamp)
				if err := deliver(receiptExecutor, installAttempt); err == nil || !strings.Contains(err.Error(), "cannot distinguish the prepared file from CURRENT") {
					t.Fatalf("same-stamp candidate was not rejected before replacement: %v", err)
				}
				if current, err := os.ReadFile(newPath); err != nil || !reflect.DeepEqual(current, beforeInstall) {
					t.Fatalf("same-stamp refusal altered CURRENT: %v", err)
				}
				if err := os.WriteFile(candidatePath, candidateBytes, preparedInfo.Mode().Perm()); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(candidatePath, preparedInfo.ModTime(), preparedInfo.ModTime()); err != nil {
					t.Fatal(err)
				}
				writeReceipt(*candidate)
				installAttempt++

				// Change only the bytes after the permit is committed. A fresh
				// replacement must still honor the recorded predecessor digest.
				receiptExecutor.repository = &interceptPreparedNativeRepository{
					SetupManagerRepository: repository,
					install: func(ctx context.Context, install func(context.Context) error) error {
						writeCurrent(stale, info.ModTime())
						changed, err := os.Stat(newPath)
						if err != nil || !samePublicationCandidateMeasurement(info, changed) {
							t.Fatalf("changed predecessor must retain its exact version: %v", err)
						}
						return install(ctx)
					},
				}
				if err := deliver(receiptExecutor, installAttempt); err == nil || !strings.Contains(err.Error(), "current publication checksum changed") {
					t.Fatalf("installer accepted a changed predecessor at the same version: %v", err)
				}
				if current, err := os.ReadFile(newPath); err != nil || !reflect.DeepEqual(current, stale) {
					t.Fatalf("checksum refusal altered CURRENT: %v", err)
				}
				if currentCandidate, err := os.ReadFile(candidatePath); err != nil || !reflect.DeepEqual(currentCandidate, candidateBytes) {
					t.Fatalf("checksum refusal consumed the prepared candidate: %v", err)
				}
				receiptExecutor.repository = repository
				writeCurrent(beforeInstall, info.ModTime())
				installAttempt++
			}
			if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_upgrade_settlement() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected upgrade settlement failure'; END $$;
				CREATE TRIGGER reject_upgrade_settlement BEFORE UPDATE ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_upgrade_settlement()`); err != nil {
				t.Fatal(err)
			}
			installErr := deliver(receiptExecutor, installAttempt)
			if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_upgrade_settlement ON track_publication; DROP FUNCTION reject_upgrade_settlement()`); err != nil {
				t.Fatal(err)
			}
			if installErr == nil || !strings.Contains(installErr.Error(), "injected upgrade settlement failure") {
				t.Fatalf("interrupt receipt publication after native replacement: %v", installErr)
			}
			installedBeforeRetry, err := os.ReadFile(installedPath)
			if err != nil || !reflect.DeepEqual(installedBeforeRetry, candidateBytes) {
				t.Fatalf("replacement does not contain prepared bytes: %v", err)
			}
			rolledBack, err := repository.ReadPublicationAttempt(ctx, op)
			if err != nil || rolledBack == nil || rolledBack.PreparedCandidate == nil {
				t.Fatalf("rollback consumed candidate receipt: %+v, %v", rolledBack, err)
			}
			reopenedRepository := persistence.NewSetupManagerRepository(db)
			reopenedRepository.SetRiverInserter(inserter)
			reopened := NewPublicationExecutor(reopenedRepository, registry, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), commands).
				WithPreparedCandidateInserter(inserter)
			// Make the input unavailable and remove its work/variant link after
			// the rename. The exact association remains pinned by the hold.
			offlinePath := receiptNative + ".offline"
			if err := os.Rename(receiptNative, offlinePath); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE source_root SET status='unavailable',safe_error='source is offline' WHERE id=?`, rootID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`DELETE FROM source_work_variant_identity WHERE work_id=? AND media_variant_id=?`, receiptWork, receiptVariant).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			retryAttempt := installAttempt + 1
			if changedExtension {
				// Identical contents do not authorize a final file with a
				// different modification time after the private leaf is gone.
				owned, err := os.Stat(installedPath)
				if err != nil {
					t.Fatal(err)
				}
				staleTime := owned.ModTime().Add(2 * time.Second)
				if err := os.Chtimes(installedPath, staleTime, staleTime); err != nil {
					t.Fatal(err)
				}
				if err := deliver(reopened, retryAttempt); err == nil || !strings.Contains(err.Error(), "reserved target does not match the prepared file") {
					t.Fatalf("recovery adopted a different file version: %v", err)
				}
				old, err := repository.ReadLibraryPublicationContext(ctx, fixtureReleaseID, positionID)
				if err != nil || old == nil || old.Current == nil || old.Current.Record.Generation != beforeReceipt.Record.Generation {
					t.Fatalf("refusing a foreign file must preserve CURRENT: %+v, %v", old, err)
				}
				if err := os.Chtimes(installedPath, owned.ModTime(), owned.ModTime()); err != nil {
					t.Fatal(err)
				}
				retryAttempt++
			}
			if err := deliver(reopened, retryAttempt); err != nil {
				t.Fatalf("recover installed matching-receipt audio: %v", err)
			}
			if err := os.Rename(offlinePath, receiptNative); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE source_root SET status='available',safe_error=NULL WHERE id=?`, rootID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if installedAfterRetry, err := os.ReadFile(installedPath); err != nil || !reflect.DeepEqual(installedAfterRetry, installedBeforeRetry) {
				t.Fatalf("receipt recovery mutated its installed artifact: %v", err)
			}
			settled, err := repository.ReadLibraryPublicationContext(ctx, fixtureReleaseID, positionID)
			// The receipt's new source has no saved encoder descriptions;
			// descriptions of the superseded source must not be copied.
			wantReceiptTags := publication.ProjectAudioUpgradeTags(beforeReceipt.Metadata.Tags, nil, publication.AudioCodecCopy)
			if err != nil || settled == nil || settled.Current == nil ||
				settled.Current.Record.Generation == beforeReceipt.Record.Generation || settled.Current.Record.RelativePath != expectedRelative ||
				publication.CompareQuality(audioUpgradeQualityCandidate(settled.Current.Audio.Facts), audioUpgradeQualityCandidate(beforeReceipt.Audio.Facts)) != publication.QualityBetter ||
				!reflect.DeepEqual(settled.Current.Metadata.Tags, wantReceiptTags) || !reflect.DeepEqual(settled.Current.Assets, beforeReceipt.Assets) {
				t.Fatalf("settled confirmed upgrade must retain CURRENT metadata and improve audio: %+v, %v", settled, err)
			}
			var ownership persistence.PublicationCurrentOwnership
			if err := json.Unmarshal(settled.Current.Record.Ownership, &ownership); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(installedBeforeRetry)
			if ownership.Identity.SHA256 != hex.EncodeToString(digest[:]) || ownership.Identity.SizeBytes == nil || *ownership.Identity.SizeBytes != int64(len(installedBeforeRetry)) {
				t.Fatalf("recovered ownership does not describe installed bytes: %+v", ownership)
			}
			if remaining, err := repository.ReadPublicationAttempt(ctx, op); err != nil || remaining != nil {
				t.Fatalf("settlement did not consume receipt: %+v, %v", remaining, err)
			}
			afterAuthority, err := repository.ReadPositionSourceAuthority(ctx, positionID)
			if err != nil || afterAuthority == nil || afterAuthority.Revision == beforeAuthority.Revision || afterAuthority.Mode != beforeAuthority.Mode ||
				afterAuthority.SourceLocationID != receiptLocation || afterAuthority.MediaVariantID != receiptVariant {
				t.Fatalf("settled authority must retain mode and bind the confirmed source: %+v, %v", afterAuthority, err)
			}
			if changedExtension {
				if oldBytes, err := os.ReadFile(newPath); err != nil || !reflect.DeepEqual(oldBytes, beforeInstall) {
					t.Fatalf("changed-extension upgrade altered old CURRENT before cleanup: %v", err)
				}
				var cleanupCount int
				if err := db.NewRaw(`SELECT count(*) FROM obsolete_publication_output_cleanup WHERE position_id=? AND relative_path=? AND generation=?`, positionID, beforeReceipt.Record.RelativePath, beforeReceipt.Record.Generation).Scan(ctx, &cleanupCount); err != nil || cleanupCount != 1 {
					t.Fatalf("changed-extension upgrade cleanup witness count=%d err=%v", cleanupCount, err)
				}
			}
			afterArtwork, err := metadata.ReadArtworkSnapshot(ctx, installedPath)
			if err != nil || !sameArtworkSnapshot(afterArtwork, beforeArtwork) {
				t.Fatalf("confirmed upgrade changed embedded artwork: %v", err)
			}
			var selected bool
			if err := db.NewRaw(`SELECT selected FROM track_source WHERE id=?`, receipt.TrackSourceID).Scan(ctx, &selected); err != nil || selected {
				t.Fatalf("confirmed upgrade changed global track-source selection: %v, %v", selected, err)
			}
			var held bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_source_hold WHERE operation_id=?)`, op).Scan(ctx, &held); err != nil || held {
				t.Fatalf("settled receipt retained its source hold: %v, %v", held, err)
			}
			if _, err := db.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, receiptWork, receiptVariant).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			unchanged, err := republishService.PreviewFromMatchingReceipt(ctx, fixtureReleaseID, positionID, *receipt, nil)
			if err != nil || unchanged.ConfirmationCapability == nil || unchanged.ConfirmationCapability.Status != "unchanged" {
				t.Fatalf("the same saved source must leave CURRENT unchanged: %+v, %v", unchanged, err)
			}
		},
	}
	testPublicationSourceExecution(t, scenario)
}

type toolsManagedExecutables struct{ ffmpeg, ffprobe string }

func requireRegularExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%q is not a regular executable", path)
	}
	return nil
}

func copyRealExecutable(t *testing.T, source, target string) {
	t.Helper()
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("PATH executable %q is not regular: %v", source, err)
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := output.ReadFrom(input); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
}

var ffmpegVersionIdentity = regexp.MustCompile(
	`(?i)^(?:ffmpeg|ffprobe)[ \t]+version[ \t]+n?([0-9]+\.[0-9]+(?:\.[0-9]+)?(?:[-+][0-9A-Za-z.-]+)?)(?:[ \t]|$)`,
)

func ffmpegIdentityFromBanner(banner string) string {
	firstLine, _, _ := strings.Cut(banner, "\n")
	match := ffmpegVersionIdentity.FindStringSubmatch(strings.TrimSpace(firstLine))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func TestFFmpegFixtureReadsExecutableIdentityNotCompilerVersion(t *testing.T) {
	t.Parallel()
	banner := "ffmpeg version 9.1 Copyright (c) 2000-2026 the FFmpeg developers\n" +
		"built with Apple clang version 21.0.0 (clang-2100.4.1.1)"
	if got := ffmpegIdentityFromBanner(banner); got != "9.1" {
		t.Fatalf("FFmpeg identity = %q, want %q", got, "9.1")
	}
}

func verifiedBanner(executable string) (banner, identity string, err error) {
	output, err := exec.Command(executable, "-version").CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("run %s -version: %w: %s", executable, err, strings.TrimSpace(string(output)))
	}
	banner = strings.TrimSpace(string(output))
	identity = ffmpegIdentityFromBanner(banner)
	if identity == "" {
		return "", "", fmt.Errorf("version banner has no semantic identity: %q", banner)
	}
	return banner, identity, nil
}

func executableName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func generateSineFLAC(ctx context.Context, ffmpeg, path string, sampleRate, depth int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary := path + ".generated.flac"
	sampleFormat := "s16"
	if depth == 24 {
		sampleFormat = "s32"
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-ac", "2", "-ar", fmt.Sprint(sampleRate), "-sample_fmt", sampleFormat, "-c:a", "flac", "-compression_level", "0", "-y", temporary}
	output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg sine generation: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

func probeRealFile(ctx context.Context, ffprobe, path string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_format", "-show_streams", "-of", "json", path).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ffprobe actual media: %w: %s", err, strings.TrimSpace(string(output)))
	}
	var document struct {
		Streams []json.RawMessage `json:"streams"`
		Format  json.RawMessage   `json:"format"`
	}
	if err := json.Unmarshal(output, &document); err != nil || len(document.Streams) == 0 || len(document.Format) == 0 {
		return nil, fmt.Errorf("ffprobe returned incomplete actual media facts: %w", err)
	}
	return output, nil
}

func mustJSONText(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func insertRealSourceFacts(ctx context.Context, db *bun.DB, rootID uuid.UUID, configured, inventory, relative string, variantID domain.MediaVariantID, locationID uuid.UUID, workID uuid.UUID, scanOperationID uuid.UUID, size int64, mtime time.Time, probe, ffprobeVersion string, capture metadata.Capture) error {
	probeID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,?,now(),'SHA-256')`, variantID, size); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,?, ?,1,?,?::jsonb,?::jsonb,?,?,1)`,
		variantID, probeID, size, ffprobeVersion, probe, mustJSONNoFatal(capture.Tags), mtime, scanOperationID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) SELECT ?,id,?,?,?,scan_generation,'audio',? FROM source_root WHERE id=?`,
		locationID, relative, size, mtime, variantID, rootID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id) VALUES (?,?,?,?,?,?,?, ?,?,?)`,
		workID, locationID, rootID, configured, inventory, relative, size, mtime, scanOperationID, locationID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, workID, probeID)
	return err
}

func mustJSONNoFatal(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func colorRGBA(r, g, b uint8) color.RGBA { return color.RGBA{R: r, G: g, B: b, A: 255} }

func sameArtworkSnapshot(actual, expected metadata.ArtworkSnapshot) bool {
	if len(actual.Images) != len(expected.Images) || !reflect.DeepEqual(actual.ArtworkInventory(), expected.ArtworkInventory()) {
		return false
	}
	for index := range actual.Images {
		a, e := actual.Images[index], expected.Images[index]
		if a.Index != e.Index || a.Type != e.Type || a.Description != e.Description || a.MIME != e.MIME || !reflect.DeepEqual(a.Data, e.Data) {
			return false
		}
	}
	return true
}

func mustProbeAgain(t *testing.T, ctx context.Context, ffprobe, path string) []byte {
	t.Helper()
	probe, err := probeRealFile(ctx, ffprobe, path)
	if err != nil {
		t.Fatal(err)
	}
	return probe
}
