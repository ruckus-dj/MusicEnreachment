//go:build darwin || linux || windows

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type preparedRecoveryStore struct {
	scriptedPublicationExecutorRepository
	publicationCandidateStore // Other candidate methods are not used in recovery.
	pending                   uuid.UUID
	pendingErr                error
	settled                   bool
	callbacks                 int
	cleanupErr                error
	cleanupChecks             int
}

func (store *preparedRecoveryStore) PendingPreparedPublicationInstall(context.Context, persistence.PublicationDeliveryGuard) (uuid.UUID, error) {
	return store.pending, store.pendingErr
}

func (store *preparedRecoveryStore) PublicationPreparedDirectories(context.Context) (map[string]bool, error) {
	store.cleanupChecks++
	return nil, store.cleanupErr
}

func (store *preparedRecoveryStore) InstallPreparedPublicationCandidate(
	ctx context.Context,
	_ persistence.PublicationDeliveryGuard,
	result persistence.PublicationResult,
	install func(context.Context) error,
) (bool, error) {
	if !result.PreparedCandidateRecovery {
		return false, errors.New("install did not recognize the interrupted rename")
	}
	store.callbacks++
	if err := install(ctx); err != nil {
		return false, err
	}
	store.settled = true
	return true, nil
}

type preparedRecoverySyncFailure struct {
	sourcefs.OutputDirectory
	sourcefs.OutputMutation
	err error
}

func (dir preparedRecoverySyncFailure) SyncDirectory(context.Context) error { return dir.err }

type preparedRecoveryReadOnlyDirectory struct {
	sourcefs.OutputDirectory
	sourcefs.OutputDirectorySync
	reader sourcefs.OutputMutation
}

func (dir preparedRecoveryReadOnlyDirectory) OpenExistingRegular(ctx context.Context, name string) (sourcefs.RegularFile, error) {
	return dir.reader.OpenExistingRegular(ctx, name)
}

func (dir preparedRecoveryReadOnlyDirectory) RenameNoReplace(context.Context, sourcefs.OutputDirectory, string, sourcefs.OutputDirectory, string) error {
	return errors.New("recovery attempted to replay native installation")
}

func TestPreparedUnusedPermitAcceptsUnchangedStampOnlyPredecessor(t *testing.T) {
	ctx := t.Context()
	staging := testPublicationStaging(t)
	work, err := staging.reserve(ctx, publicationStagingReceipts{}, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = work.lease.Close()
		_ = work.dir.Close()
	})
	const private = "candidate.flac"
	const target = "track.flac"
	output := filepath.Dir(filepath.Dir(staging.absolute))
	for filename, content := range map[string]string{
		filepath.Join(work.absolute, private): "prepared candidate",
		filepath.Join(output, target):         "predecessor",
	} {
		if err := os.WriteFile(filename, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info, digest, err := observePublicationCandidate(ctx, work.dir, private, true)
	if err != nil {
		t.Fatal(err)
	}
	candidateSize, candidateMTime := info.Size(), info.ModTime().UnixMicro()
	receipt := persistence.PublicationPreparedCandidate{FileName: private, Result: persistence.PublicationResult{
		InstalledOwnership: persistence.PublicationCurrentOwnership{Identity: persistence.PublicationFileIdentity{
			SizeBytes: &candidateSize, MTime: &candidateMTime, SHA256: digest,
		}},
	}}
	info, err = os.Stat(filepath.Join(output, target))
	if err != nil {
		t.Fatal(err)
	}
	oldSize, oldMTime := info.Size(), info.ModTime().UnixMicro()
	predecessor := persistence.PublicationFileIdentity{SizeBytes: &oldSize, MTime: &oldMTime}
	if err := verifyPreparedInstallDidNotRun(ctx, work, &receipt, staging.root, target, true, predecessor); err != nil {
		t.Fatalf("unchanged stamp-only predecessor: %v", err)
	}
	// A guarded move can stop at Begin, or lose delivery after Begin but
	// before its callback creates the approved parent.
	const move = "Album/track.flac"
	nodes := []persistence.PublicationNamespaceNode{{RelativePath: "Album", NodeKind: "dir", DirectoryScope: "album"}}
	parent, err := walkPublicationTargetParent(ctx, staging.root, move, nodes, false)
	if err != nil || parent != nil {
		t.Fatalf("missing parent before permit: parent=%v err=%v", parent, err)
	}
	if err := verifyPreparedInstallDidNotRun(ctx, work, &receipt, staging.root, move, false, predecessor); err != nil {
		t.Fatalf("unused move permit with missing parent: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(output, "Album")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no destination directory before callback, got %v", err)
	}
}

func TestPreparedCandidateRecoveryRequiresExactDestinationVersionAndDigest(t *testing.T) {
	const candidateBytes = "candidate"
	const target = "track.flac"
	syncErr := errors.New("injected prepared recovery directory sync failure")
	pendingErr := errors.New("injected prepared permit read failure")
	for _, tt := range []struct {
		name        string
		changeBytes bool
		changeMTime bool
		noPermit    bool
		failSync    bool
		failPending bool
		failCleanup bool
		changedRoot bool
		noMutation  bool
	}{
		{name: "exact renamed candidate settles"},
		{name: "read-only recovery never invokes rename", noMutation: true},
		{name: "same version different bytes", changeBytes: true},
		{name: "same bytes stale version", changeMTime: true},
		{name: "exact target without permit is preserved", noPermit: true},
		{name: "sync failure preserves permit and target", failSync: true},
		{name: "cleanup failure leaves committed result successful", failCleanup: true},
		{name: "unreadable permit with candidate still private", failPending: true},
		{name: "configured root changed after opening", changedRoot: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			staging := testPublicationStaging(t)
			output := filepath.Dir(filepath.Dir(staging.absolute))
			work, err := staging.reserve(ctx, publicationStagingReceipts{}, uuid.NewString())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = work.lease.Close()
				_ = work.dir.Close()
			})
			const name = "candidate.flac"
			privatePath := filepath.Join(work.absolute, name)
			if err := os.WriteFile(privatePath, []byte(candidateBytes), 0o600); err != nil {
				t.Fatal(err)
			}
			epoch := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
			if err := os.Chtimes(privatePath, epoch, epoch); err != nil {
				t.Fatal(err)
			}
			info, digest, err := observePublicationCandidate(ctx, work.dir, name, true)
			if err != nil {
				t.Fatal(err)
			}
			size, mtime := info.Size(), info.ModTime().UnixMicro()
			attempt := &persistence.TrackPublicationAttempt{
				NamespaceManifest: []byte(`{"version":1,"nodes":[{"relative_path":"track.flac","canonical_key":"track.flac","node_kind":"file"}]}`),
				PreparedCandidate: &persistence.PublicationPreparedCandidate{
					OutputPath: output, DirectoryName: work.name, FileName: name,
					Result: persistence.PublicationResult{
						Observation: persistence.PublicationStageObservation{RelativePath: target},
						InstalledOwnership: persistence.PublicationCurrentOwnership{
							Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest},
						},
					},
				},
			}
			attempt.PreparedCandidate.InputsDigest = persistence.PublicationPreparedCandidateInputsDigest(attempt)
			destination := filepath.Join(output, target)
			observedPath := privatePath
			if !tt.failPending {
				if err := os.Rename(privatePath, destination); err != nil {
					t.Fatal(err)
				}
				observedPath = destination
			}
			wantBytes := candidateBytes
			if tt.changeBytes {
				wantBytes = "different"
				if err := os.WriteFile(destination, []byte(wantBytes), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			targetTime := info.ModTime()
			if tt.changeMTime {
				targetTime = targetTime.Add(2 * time.Second)
			}
			if tt.changeBytes || tt.changeMTime {
				if err := os.Chtimes(destination, targetTime, targetTime); err != nil {
					t.Fatal(err)
				}
			}
			targetInfo, err := os.Stat(observedPath)
			if err != nil {
				t.Fatal(err)
			}
			recorded := attempt.PreparedCandidate.Result.InstalledOwnership.Identity
			if matchesPreparedPublicationStamp(targetInfo, recorded) == tt.changeMTime {
				t.Fatalf("destination version = %d, %v; recorded = %d, %v", targetInfo.Size(), targetInfo.ModTime(),
					size, info.ModTime())
			}
			if err := work.lease.Close(); err != nil {
				t.Fatal(err)
			}
			install, err := openPreparedInstall(ctx, staging.root, output, attempt.PreparedCandidate)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = install.releaseInstallLease()
				_ = install.dir.Close()
				_ = install.staging.close()
			})

			store := &preparedRecoveryStore{pending: uuid.New()}
			if tt.noPermit {
				store.pending = uuid.Nil
			}
			if tt.failPending {
				store.pending = uuid.Nil
				store.pendingErr = pendingErr
			}
			if tt.failCleanup {
				store.cleanupErr = errors.New("injected cleanup failure")
			}
			if tt.failSync {
				install.dir = preparedRecoverySyncFailure{install.dir, install.dir.(sourcefs.OutputMutation),
					filedecision.WithKind(syncErr, filedecision.RefusedBeforeMutation)}
			}
			configured := output
			if tt.changedRoot {
				configured = t.TempDir()
			}
			executor := &PublicationExecutor{repository: store,
				registry: settings.New(newScriptedSettingsStore(map[string]string{settings.OutputDirectoryKey: configured}), nil)}
			root := staging.root
			if tt.noMutation {
				root = preparedRecoveryReadOnlyDirectory{root, root.(sourcefs.OutputDirectorySync), root.(sourcefs.OutputMutation)}
			}
			err = executor.installFirstPublicationCandidate(
				ctx,
				attempt,
				persistence.PublicationInputs{Audio: &persistence.PublicationAudioInput{}},
				persistence.PublicationDeliveryGuard{},
				output,
				root,
				install,
				func() {},
			)
			if tt.changeBytes || tt.changeMTime || tt.noPermit {
				var canceled *river.JobCancelError
				if !errors.As(err, &canceled) || store.settled || store.callbacks != 0 {
					t.Fatalf("recovery settled = %v, error = %v; want cancellation without settlement", store.settled, err)
				}
				if tt.noPermit && !errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
					t.Fatalf("unpermitted target recovery = %v; want unresolved installation", err)
				}
			} else if tt.failSync || tt.changedRoot {
				want := syncErr
				if tt.changedRoot {
					want = persistence.ErrPublicationAdmissionConflict
				}
				if !errors.Is(err, want) || store.settled || store.callbacks != 1 || store.pending == uuid.Nil {
					t.Fatalf("recovery failure = %v, callbacks=%d, settled=%t, permit=%s", err, store.callbacks, store.settled, store.pending)
				}
			} else if tt.failPending {
				if !errors.Is(err, pendingErr) || store.settled || store.callbacks != 0 {
					t.Fatalf("permit read failure = %v, callbacks=%d, settled=%t", err, store.callbacks, store.settled)
				}
				if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("permit read failure exposed a target: %v", err)
				}
			} else if err != nil || !store.settled || store.callbacks != 1 {
				t.Fatalf("recovery settled = %v, error = %v; want settlement", store.settled, err)
			}
			if err != nil && filedecision.KindOf(err) != filedecision.RecoveryRequired {
				t.Fatalf("interrupted prepared installation decision = %v, want recovery (%v)", filedecision.KindOf(err), err)
			}
			if tt.failCleanup && store.cleanupChecks != 1 {
				t.Fatalf("committed workspace cleanup checks = %d, want 1", store.cleanupChecks)
			}
			if got, err := os.ReadFile(observedPath); err != nil || string(got) != wantBytes {
				t.Fatalf("publication file changed during recovery: %q, %v", got, err)
			}
		})
	}
}
