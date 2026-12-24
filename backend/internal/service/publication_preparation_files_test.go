//go:build darwin || linux || windows

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"image/color"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPreparedPublicationFilesBeforeHandoff(t *testing.T) {
	const candidate = "candidate.m4a"
	commandErr := errors.New("native command did not report success")
	for _, tt := range []struct {
		name                string
		stop                string
		unknown, ambiguous  bool
		wantAbort, wantKeep bool
	}{
		{name: "cancel immediately after successful native creation", stop: "build", wantAbort: true},
		{name: "cancel immediately after successful cover and tags write", stop: "cover", wantAbort: true},
		{name: "changed candidate", stop: "changed", wantKeep: true},
		{name: "foreign leaf blocks marker-only abort", stop: "foreign", wantKeep: true},
		{name: "failed native no-clobber command never confers ownership", stop: "failed", wantKeep: true},
		{name: "unknown command quiescence", stop: "failed", unknown: true, wantKeep: true},
		{name: "ambiguous handoff never aborts", stop: "cover", ambiguous: true, wantKeep: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			staging := testPublicationStaging(t)
			id := uuid.New()
			work, err := staging.reserve(ctx, publicationStagingReceipts{}, id.String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				retainedPublicationStagingLeases.Delete(work.lease)
				_ = work.lease.Close()
				_ = work.dir.Close()
			})
			files := &preparedPublicationFiles{
				work: work, candidateName: candidate, scratch: make(map[string]fs.FileInfo),
			}
			marker := filepath.Join(work.absolute, publicationStagingWriterLock)
			info, err := work.lease.Stat(ctx)
			if err != nil {
				t.Fatal(err)
			}
			stamp, ok := fileversion.Observe(info)
			if !ok {
				t.Fatal("writer marker did not have a stamp")
			}
			journal := &workspaceCleanupTestJournal{
				t: t, dir: work.absolute, mark: marker,
				row: persistence.PublicationWorkspaceCleanupRow{
					Workspace: persistence.PublicationWorkspace{
						ID: id, RootPath: filepath.Dir(filepath.Dir(staging.absolute)),
						RelativePath: path.Join(publicationStagingTechnicalDir, publicationStagingDir, work.name),
					},
					Kind:      persistence.PublicationWorkspacePrepared,
					Phase:     persistence.PublicationWorkspaceCleanupPhasePending,
					Bootstrap: persistence.PublicationWorkspaceBootstrap{DirectoryCreated: true, Marker: &stamp},
				},
			}
			store := &preparedFilesAbortStore{journal: journal}
			input := preparedFilesAudioInput(t)
			source := filepath.Join(work.absolute, simplePublicationPrivateInputName)
			if err := copyHeldPublicationSource(ctx, input.Audio, source, files.recordScratchCopy(ctx, source)); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(work.absolute, candidate)
			commands := newSimplePublicationTrackingRunner(preparedFilesCommand(func(_ context.Context, args ...string) (PublicationCommandResult, error) {
				if args[len(args)-1] != output {
					t.Fatalf("unexpected output argument %q", args[len(args)-1])
				}
				if tt.stop == "failed" {
					writeWorkspaceCleanupFile(t, output, "unowned candidate")
					cancel()
					return PublicationCommandResult{QuiescenceEstablished: !tt.unknown}, commandErr
				}
				if err := copyCurrentPublication("../integrations/metadata/testdata/eg.m4a", output); err != nil {
					t.Fatal(err)
				}
				if tt.stop == "build" {
					cancel()
				}
				return PublicationCommandResult{QuiescenceEstablished: true}, nil
			}))
			var wantContents []byte
			validator := preparedFilesValidator(func(ctx context.Context, filename string) error {
				switch tt.stop {
				case "changed":
					writeWorkspaceCleanupFile(t, filename, "foreign contents with a changed version")
				case "foreign":
					writeWorkspaceCleanupFile(t, filepath.Join(work.absolute, "foreign"), "foreign contents")
				}
				wantContents, err = os.ReadFile(filename)
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				return ctx.Err()
			})
			cover := audioUpgradeImage(t, "image/png", color.RGBA{R: 220, A: 255})
			digest := sha256.Sum256(cover)
			generation := uuid.New()
			writer := preparedFilesCoverWriter{afterWrite: func() {
				if tt.stop == "cover" {
					cancel()
				}
			}}
			preparation := PublicationSimplePreparation{
				Commands: commands, FFmpegPath: "pinned ffmpeg", Validator: validator,
				Metadata: writer, MetadataReader: metadata.Reader{}, PrivateAudioInput: true,
				preparedFiles: files, AudioCandidateLimit: publicationStagingAudioBytes,
				PreparedLyrics: &persistence.PublicationPreparedLyrics{Source: "none"},
				CoverInput: &persistence.PublicationAttemptCoverInput{
					State: "value", Generation: &generation, SHA256: digest[:],
					Derivative: persistence.PublicationCoverDerivative{
						State: persistence.PublicationCoverDerivativeReady, Bytes: cover, Size: int64(len(cover)), SHA256: digest[:],
					},
				},
			}
			_, prepareErr := preparation.Prepare(ctx, input, source, work.absolute, output)
			wantErr := error(context.Canceled)
			if tt.stop == "failed" {
				wantErr = commandErr
				wantContents = []byte("unowned candidate")
			}
			if !errors.Is(prepareErr, wantErr) {
				t.Fatalf("prepare returned %v, want %v", prepareErr, wantErr)
			}
			_, heldBefore := retainedPublicationStagingLeases.Load(work.lease)
			receipt := persistence.PublicationPreparedCandidate{OutputPath: filepath.Dir(filepath.Dir(work.staging.absolute)), DirectoryName: work.name}
			err = files.finish(ctx, store, persistence.PublicationDeliveryGuard{}, receipt, !tt.ambiguous, commands.QuiescenceUnknown())
			if (err != nil) != (tt.wantKeep && !tt.unknown && !tt.ambiguous) {
				t.Fatalf("finish returned %v", err)
			}
			if store.marked != tt.wantAbort || journal.retired != tt.wantAbort {
				t.Fatalf("marker-only abort = %t, retired = %t; want %t", store.marked, journal.retired, tt.wantAbort)
			}
			_, heldAfter := retainedPublicationStagingLeases.Load(work.lease)
			if heldBefore || heldAfter != tt.unknown {
				t.Fatalf("writer retention before=%t after=%t, want after=%t", heldBefore, heldAfter, tt.unknown)
			}
			assertWorkspaceCleanupName(t, marker, tt.wantKeep)
			assertWorkspaceCleanupName(t, output, tt.wantKeep)
			assertWorkspaceCleanupName(t, filepath.Join(work.absolute, "foreign"), tt.stop == "foreign")
			assertWorkspaceCleanupName(t, source, tt.unknown || tt.ambiguous || tt.stop == "foreign" || tt.stop == "failed")
			baseline := filepath.Join(work.absolute, "cover-baseline.mp3")
			assertWorkspaceCleanupName(t, baseline, tt.ambiguous || tt.stop == "foreign")
			if tt.wantKeep && wantContents != nil {
				got, err := os.ReadFile(output)
				if err != nil || string(got) != string(wantContents) {
					t.Fatalf("preserved candidate = %q, %v; want %q", got, err, wantContents)
				}
			}
		})
	}
}

func TestPreparedCandidateFailedEditCustody(t *testing.T) {
	ctx := t.Context()
	staging := testPublicationStaging(t)
	work, err := staging.reserve(ctx, publicationStagingReceipts{}, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(work.dir.Close(), work.lease.Close()); err != nil {
			t.Error(err)
		}
	})
	files := &preparedPublicationFiles{work: work, candidateName: "candidate.m4a"}
	preparation := PublicationSimplePreparation{preparedFiles: files}
	filename := filepath.Join(work.absolute, files.candidateName)
	writeWorkspaceCleanupFile(t, filename, "audio")
	if err := preparation.rememberCreatedCandidate(ctx, filename); err != nil {
		t.Fatal(err)
	}
	created := files.candidate
	changed := created.ModTime().Add(-time.Hour)
	if err := os.Chtimes(filename, changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := files.measureCopy(ctx, filename, created); err == nil {
		t.Fatal("accepted same-size copy with different mtime")
	}
	if err := os.Chtimes(filename, created.ModTime(), created.ModTime()); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("optional lyrics failed after editing tags")
	err = preparation.modifyCandidate(ctx, filename, func() error {
		if err := os.WriteFile(filename, []byte("partially edited"), 0600); err != nil {
			t.Fatal(err)
		}
		return writeErr
	})
	if !errors.Is(err, writeErr) {
		t.Fatal(err)
	}
	if err := preparation.removeCandidateForRebuild(ctx, filename); err != nil {
		t.Fatal(err)
	}
	assertWorkspaceCleanupName(t, filename, false)
}

func preparedFilesAudioInput(t *testing.T) persistence.PublicationInputs {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const relative = "track.mp3"
	info := writeWorkspaceCleanupFile(t, filepath.Join(root, relative), "held source")
	_, pinned, _ := pinnedToolFixture(t, true)
	lossless, duration, channels := false, 1.0, 2
	tags := map[string][]string{"TITLE": {"Candidate title"}, "ARTIST": {"Candidate artist"}}
	variantID := publicationFixtureDigest(t, filepath.Join(root, relative))
	return persistence.PublicationInputs{
		Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind: "audio", Format: publication.AudioFormatM4A, DesiredTags: tags, Tools: pinned,
		InitialLyrics: &persistence.PublicationInitialLyricsInput{ExpectedMetadataRevision: 7},
		Audio: &persistence.PublicationAudioInput{
			WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(), MediaVariantID: variantID, ProbeResultID: uuid.New(),
			ConfiguredRootPath: root, InventoryRootPath: root, RelativePath: relative,
			SizeBytes: info.SizeBytes, MTime: info.MTime, AnalysisPolicyVersion: 1, FFProbeVersion: "test",
			AudioFacts: persistence.PersistedAudioFacts{
				Codec: "mp3", Lossless: &lossless, Container: "mp3", Channels: &channels, SupportedSourceContainer: true,
			},
			AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
				Tags: tags, DurationSeconds: &duration, MetadataResultID: uuid.New(), WinningResultID: uuid.New(),
			},
		},
	}
}

type preparedFilesCommand func(context.Context, ...string) (PublicationCommandResult, error)

func (run preparedFilesCommand) Run(ctx context.Context, _ string, args ...string) (PublicationCommandResult, error) {
	return run(ctx, args...)
}

type preparedFilesValidator func(context.Context, string) error

func (validate preparedFilesValidator) Validate(ctx context.Context, name string, _ persistence.PublicationInputs) (PublicationStageObservation, error) {
	return PublicationStageObservation{}, validate(ctx, name)
}

func (validate preparedFilesValidator) ValidateFirstAudioCover(ctx context.Context, name string, in persistence.PublicationInputs, _ persistence.PublicationCoverOutcome) (PublicationStageObservation, error) {
	return validate.Validate(ctx, name, in)
}

type preparedFilesCoverWriter struct {
	metadata.Writer
	afterWrite func()
}

func (writer preparedFilesCoverWriter) WriteWithOptionalAssets(ctx context.Context, filename string, tags map[string][]string, cover *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	result, err := writer.Writer.WriteWithOptionalAssets(ctx, filename, tags, cover)
	if err == nil && result.CoverStatus == metadata.OptionalCoverVerified {
		writer.afterWrite()
		return result, nil
	}
	return result, errors.Join(err, errors.New("test cover was not verified"))
}

type preparedFilesAbortStore struct {
	publicationStagingReceipts
	publicationWorkspaceCleanupRepository
	journal *workspaceCleanupTestJournal
	marked  bool
}

func (store *preparedFilesAbortStore) MarkPreparedPublicationWorkspaceAborted(ctx context.Context, _ persistence.PublicationDeliveryGuard, receipt persistence.PublicationPreparedCandidate) error {
	if receipt.FileName != "" || receipt.Result.InstalledOwnership.Identity != (persistence.PublicationFileIdentity{}) {
		return errors.New("expected marker-only abort")
	}
	if receipt.OutputPath != store.journal.row.Workspace.RootPath || receipt.DirectoryName != store.journal.row.Workspace.ID.String() {
		return errors.New("abort did not match the reserved workspace")
	}
	store.marked = true
	return ctx.Err()
}

func (store *preparedFilesAbortStore) WithPublicationWorkspaceCleanup(ctx context.Context, workspace persistence.PublicationWorkspace, clean func(context.Context, persistence.PublicationWorkspaceCleanupRow, persistence.PublicationWorkspaceCleanupJournal) error) (bool, error) {
	if !store.marked || workspace != store.journal.row.Workspace {
		return false, errors.New("cleaning before marker-only abort or wrong workspace")
	}
	return true, clean(ctx, store.journal.row, store.journal)
}
