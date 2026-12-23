package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestBeginOrdinaryInstallNeverAuthorizesRediscoveredPermit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		beginErr   error
		persisted  bool
		wantRetain bool
		wantPermit bool
		wantKind   filedecision.Kind
	}{
		{name: "fresh acknowledged permit", persisted: true, wantRetain: true, wantPermit: true},
		{name: "commit with lost acknowledgement", beginErr: context.Canceled, persisted: true, wantRetain: true, wantKind: filedecision.RecoveryRequired},
		{name: "uncertain rollback is not a negative acknowledgement", beginErr: context.Canceled, wantRetain: true, wantKind: filedecision.RecoveryRequired},
		{name: "definite rollback is safe to clean", beginErr: persistence.ErrOrdinaryPublicationInstallNotAdmitted},
		{name: "another operation owns an ordinary endpoint", beginErr: errors.Join(persistence.ErrOrdinaryPublicationInstallNotAdmitted, persistence.ErrOrdinaryPublicationInstallPending), wantKind: filedecision.Wait},
		{name: "another operation owns a prepared endpoint", beginErr: errors.Join(persistence.ErrOrdinaryPublicationInstallNotAdmitted, persistence.ErrPreparedPublicationInstallPending), wantKind: filedecision.Wait},
		{name: "own permit is not an endpoint wait", beginErr: errors.Join(persistence.ErrOrdinaryPublicationInstallNotAdmitted, persistence.ErrOrdinaryPublicationInstallPending), persisted: true, wantRetain: true, wantKind: filedecision.RecoveryRequired},
		{name: "stale authority rolls back without terminal refusal", beginErr: errors.Join(persistence.ErrOrdinaryPublicationInstallNotAdmitted, persistence.ErrPublicationAdmissionConflict)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := persistence.OrdinaryPublicationInstallReceipt{StagingName: uuid.NewString()}
			token := uuid.New()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			repo := &ordinaryVersionTestInstaller{}
			repo.begin = func(candidate persistence.OrdinaryPublicationInstallReceipt) (*persistence.OrdinaryPublicationInstallReceipt, error) {
				candidate.Token = token
				if tt.persisted {
					repo.pending = &candidate
				}
				if tt.beginErr != nil {
					cancel()
					return nil, tt.beginErr
				}
				return &candidate, nil
			}
			permit, retain, err := beginOrdinaryInstall(ctx, repo, persistence.PublicationDeliveryGuard{}, persistence.PublicationInputs{}, receipt)
			if (permit != nil) != tt.wantPermit || retain != tt.wantRetain || (err == nil) != tt.wantPermit {
				t.Fatalf("admission = %#v, retain=%v, err=%v", permit, retain, err)
			}
			if got := filedecision.KindOf(err); got != tt.wantKind {
				t.Fatalf("admission decision = %v, want %v (%v)", got, tt.wantKind, err)
			}
			if repo.reads != 0 && !repo.readBounded || repo.reads != 1 && tt.beginErr != nil {
				t.Fatalf("admission readback = %d reads, bounded and uncanceled: %v", repo.reads, repo.readBounded)
			}
			if permit != nil && permit.Token != token {
				t.Fatalf("admission returned token %s, want %s", permit.Token, token)
			}
		})
	}
}

func TestOrdinarySettlementRequiresExactDurableOutcomeAfterLostAcknowledgement(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		want  persistence.OrdinaryPublicationInstallState
		state persistence.OrdinaryPublicationInstallState
	}{
		{name: "finish committed", want: persistence.OrdinaryPublicationInstallFinished, state: persistence.OrdinaryPublicationInstallFinished},
		{name: "finish rolled back", want: persistence.OrdinaryPublicationInstallFinished, state: persistence.OrdinaryPublicationInstallPending},
		{name: "unknown finish", want: persistence.OrdinaryPublicationInstallFinished},
		{name: "abort committed", want: persistence.OrdinaryPublicationInstallAborted, state: persistence.OrdinaryPublicationInstallAborted},
		{name: "abort rolled back", want: persistence.OrdinaryPublicationInstallAborted, state: persistence.OrdinaryPublicationInstallPending},
		{name: "missing or unrelated receipt is not an abort", want: persistence.OrdinaryPublicationInstallAborted},
		{name: "finish is not an abort", want: persistence.OrdinaryPublicationInstallAborted, state: persistence.OrdinaryPublicationInstallFinished},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			repo := &ordinaryVersionTestInstaller{writeErr: context.Canceled, state: tt.state}
			receipt := &persistence.OrdinaryPublicationInstallReceipt{Token: uuid.New()}
			guard := persistence.PublicationDeliveryGuard{OrdinaryInstallLeaseToken: receipt.Token}
			err := settleOrdinaryInstall(ctx, repo, guard, receipt, tt.want)
			if tt.state == tt.want && err != nil || tt.state != tt.want && !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
				t.Fatalf("settlement = %v, want state %q, read %q", err, tt.want, tt.state)
			}
			if repo.reads != 1 || !repo.readBounded || repo.finished != (tt.want == persistence.OrdinaryPublicationInstallFinished) ||
				repo.aborted != (tt.want == persistence.OrdinaryPublicationInstallAborted) {
				t.Fatalf("unexpected settlement call/readback: %+v", repo)
			}
		})
	}
}

func TestRecoverOrdinaryInstallRequiresDistinctSamePathVersions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		samePath bool
		moved    bool
	}{
		{name: "same path with private candidate intact", samePath: true},
		{name: "same path after native replacement", samePath: true, moved: true},
		{name: "same version at a different previous output path", moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, _, work := makeSimpleStagingTestWork(t)
			ctx := t.Context()
			name := filepath.Base(simpleStagingTestTarget)
			private := filepath.Join(work.absolute, name)
			target := filepath.Join(output, filepath.FromSlash(simpleStagingTestTarget))
			previous := target
			const previousRelative = "album/previous.flac"
			if !tc.samePath {
				previous = filepath.Join(output, filepath.FromSlash(previousRelative))
			}
			stamp := time.Unix(1_750_000_000, 123456789)
			writeOrdinaryVersionTestFile(t, private, "candidate", stamp)
			stagedInfo, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
			if err != nil {
				t.Fatal(err)
			}
			writeOrdinaryVersionTestFile(t, previous, "different", stagedInfo.ModTime())
			previousInfo, err := os.Stat(previous)
			if err != nil {
				t.Fatal(err)
			}
			candidate := ordinaryFileMeasurement(simpleStagingTestTarget, stagedInfo, digest)
			result := persistence.PublicationResult{
				Observation:        persistence.PublicationStageObservation{RelativePath: simpleStagingTestTarget},
				InstalledOwnership: persistence.PublicationCurrentOwnership{Identity: candidate.Identity},
			}
			var receipt persistence.OrdinaryPublicationInstallReceipt
			if tc.samePath {
				// New installs must stop before recording or authorizing a rename.
				if err := requireDistinctSimplePublicationVersions(previousInfo, candidate.Identity); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
					t.Fatalf("same-path collision: got %v, want admission conflict", err)
				}
				receipt, err = makeOrdinaryInstallReceipt(ctx, work, result, previousInfo, "", false)
			} else {
				receipt, err = makeOrdinaryInstallReceipt(ctx, work, result, nil, previousRelative, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			predecessor := receipt.PreviousTarget
			if !tc.samePath {
				predecessor = receipt.PreviousOutput
			}
			if predecessor == nil || predecessor.Identity.SHA256 == digest || *predecessor.Identity.MTime != *candidate.Identity.MTime ||
				*predecessor.Identity.SizeBytes != *candidate.Identity.SizeBytes {
				t.Fatal("fixture must use different bytes with equal versions")
			}
			if tc.moved {
				if tc.samePath {
					err = work.parent.(sourcefs.OutputAtomicReplace).AtomicReplaceExisting(ctx, work.dir, name, stagedInfo, name, previousInfo)
				} else {
					err = work.parent.(sourcefs.OutputMutation).RenameNoReplace(ctx, work.dir, name, work.parent, name)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			installer := &ordinaryVersionTestInstaller{}
			receipt.Token = uuid.New()
			guard := persistence.PublicationDeliveryGuard{OrdinaryInstallLeaseToken: receipt.Token}
			settled, err := recoverOrdinaryInstall(ctx, installer, guard, work, &receipt)
			if tc.samePath {
				if settled || !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) || installer.finished || installer.aborted {
					t.Fatalf("ambiguous receipt changed state: settled=%v, finished=%v, aborted=%v, err=%v",
						settled, installer.finished, installer.aborted, err)
				}
				if _, err := os.Stat(work.absolute); err != nil {
					t.Fatalf("ambiguous receipt lost staging: %v", err)
				}
				wantTarget := "candidate"
				if !tc.moved {
					wantTarget = "different"
					assertOrdinaryVersionTestBytes(t, private, "candidate")
				}
				assertOrdinaryVersionTestBytes(t, target, wantTarget)
			} else {
				if !settled || err != nil || !installer.finished || installer.aborted {
					t.Fatalf("distinct-path receipt did not settle: settled=%v, finished=%v, aborted=%v, err=%v",
						settled, installer.finished, installer.aborted, err)
				}
				assertOrdinaryVersionTestBytes(t, target, "candidate")
				assertOrdinaryVersionTestBytes(t, previous, "different")
			}
		})
	}
}

func TestVerifyInstalledSimplePublicationVersionRemeasuresDestination(t *testing.T) {
	t.Parallel()
	output, _, work := makeSimpleStagingTestWork(t)
	ctx := t.Context()
	name := filepath.Base(simpleStagingTestTarget)
	stamp := time.Unix(1_750_000_000, 123456789)
	writeOrdinaryVersionTestFile(t, filepath.Join(work.absolute, name), "candidate", stamp)
	info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
	if err != nil {
		t.Fatal(err)
	}
	saved := ordinaryFileMeasurement(simpleStagingTestTarget, info, digest)
	if err := work.parent.(sourcefs.OutputMutation).RenameNoReplace(ctx, work.dir, name, work.parent, name); err != nil {
		t.Fatal(err)
	}
	if err := verifyInstalledSimplePublicationVersion(ctx, work.parent, name, saved.Identity); err != nil {
		t.Fatalf("native install did not match the saved version: %v", err)
	}
	target := filepath.Join(output, filepath.FromSlash(simpleStagingTestTarget))
	installed, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := *saved.Identity.MTime, installed.ModTime().UnixMicro(); got != want {
		t.Fatalf("saved mtime = %d, want observed destination mtime %d", got, want)
	}
	changed := installed.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(target, changed, changed); err != nil {
		t.Fatal(err)
	}
	if err := verifyInstalledSimplePublicationVersion(ctx, work.parent, name, saved.Identity); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("post-install timestamp drift: got %v, want admission conflict", err)
	}
	assertOrdinaryVersionTestBytes(t, target, "candidate")
	writeOrdinaryVersionTestFile(t, target, "different", installed.ModTime())
	if err := verifyInstalledSimplePublicationVersion(ctx, work.parent, name, saved.Identity); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("same version with different bytes: got %v, want admission conflict", err)
	}
}

func TestRecoverOrdinaryInstallRequiresExactRootAndPermit(t *testing.T) {
	t.Parallel()
	output, root, work := makeSimpleStagingTestWork(t)
	ctx := t.Context()
	name := filepath.Base(simpleStagingTestTarget)
	private := filepath.Join(work.absolute, name)
	writeOrdinaryVersionTestFile(t, private, "candidate", time.Unix(1_750_000_000, 0))
	info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
	if err != nil {
		t.Fatal(err)
	}
	result := persistence.PublicationResult{
		Observation: persistence.PublicationStageObservation{RelativePath: simpleStagingTestTarget},
		InstalledOwnership: persistence.PublicationCurrentOwnership{
			Identity: ordinaryFileMeasurement(simpleStagingTestTarget, info, digest).Identity,
		},
	}
	receipt, err := makeOrdinaryInstallReceipt(ctx, work, result, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	receipt.Token = uuid.New()
	if err := work.close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := openOrdinaryInstallRecovery(ctx, root, output+string(os.PathSeparator), &receipt); reopened != nil ||
		!errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("reopened using a different configured root: work=%v, err=%v", reopened, err)
	}
	reopened, err := openOrdinaryInstallRecovery(ctx, root, output, &receipt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.close() })
	installer := &ordinaryVersionTestInstaller{}
	if settled, err := recoverOrdinaryInstall(ctx, installer, persistence.PublicationDeliveryGuard{}, reopened, &receipt); settled ||
		!errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) || installer.aborted || installer.finished {
		t.Fatalf("recovery acted without a permit: settled=%v, err=%v, installer=%+v", settled, err, installer)
	}
	assertOrdinaryVersionTestBytes(t, private, "candidate")
	guard := persistence.PublicationDeliveryGuard{OrdinaryInstallLeaseToken: receipt.Token}
	missingProof := receipt
	missingProof.Result.InstalledOwnership.Identity.SHA256 = ""
	if settled, err := recoverOrdinaryInstall(ctx, installer, guard, reopened, &missingProof); settled ||
		!errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) || installer.aborted || installer.finished {
		t.Fatalf("recovery acted without candidate proof: settled=%v, err=%v, installer=%+v", settled, err, installer)
	}
	assertOrdinaryVersionTestBytes(t, private, "candidate")
	if settled, err := recoverOrdinaryInstall(ctx, installer, guard, reopened, &receipt); settled || err != nil ||
		!installer.aborted || installer.finished {
		t.Fatalf("proven unstarted permit could not be aborted: settled=%v, err=%v, installer=%+v", settled, err, installer)
	}
	// Recovery releases the lease but does not unlink outside the janitor's
	// durable phases. The proven candidate remains available for cleanup.
	assertOrdinaryVersionTestBytes(t, private, "candidate")
}

func TestRecoverOrdinaryInstallReadsConfiguredRootAfterNativeMove(t *testing.T) {
	t.Parallel()
	output, _, work := makeSimpleStagingTestWork(t)
	ctx := t.Context()
	name := filepath.Base(simpleStagingTestTarget)
	writeOrdinaryVersionTestFile(t, filepath.Join(work.absolute, name), "candidate", time.Unix(1_750_000_000, 0))
	info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := makeOrdinaryInstallReceipt(ctx, work, persistence.PublicationResult{
		Observation: persistence.PublicationStageObservation{RelativePath: simpleStagingTestTarget},
		InstalledOwnership: persistence.PublicationCurrentOwnership{
			Identity: ordinaryFileMeasurement(simpleStagingTestTarget, info, digest).Identity,
		},
	}, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.parent.(sourcefs.OutputMutation).RenameNoReplace(ctx, work.dir, name, work.parent, name); err != nil {
		t.Fatal(err)
	}
	// Replace the configured tree while preserving the original native
	// handles. The new tree deliberately has the same file version.
	oldRoot := output
	if runtime.GOOS == "windows" {
		// Windows pins the tree while the staging lease is open. Redirect
		// configured readback without disturbing the original handles.
		output, err = filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		work.outputRoot = output
		if err := work.verify(ctx); err != nil {
			t.Fatalf("pinned staging must remain valid before readback: %v", err)
		}
	} else {
		oldRoot = filepath.Join(t.TempDir(), "old-root")
		if err := os.Rename(output, oldRoot); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(output, filepath.FromSlash(simpleStagingTestTarget))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	writeOrdinaryVersionTestFile(t, target, "different", info.ModTime())
	receipt.Token = uuid.New()
	guard := persistence.PublicationDeliveryGuard{OrdinaryInstallLeaseToken: receipt.Token}
	repo := &ordinaryVersionTestInstaller{}
	if settled, err := recoverOrdinaryInstall(ctx, repo, guard, work, &receipt); settled || !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) ||
		repo.finished || repo.aborted {
		t.Fatalf("configured-root mismatch was settled: settled=%v, err=%v, repo=%+v", settled, err, repo)
	}
	assertOrdinaryVersionTestBytes(t, filepath.Join(oldRoot, filepath.FromSlash(simpleStagingTestTarget)), "candidate")
	assertOrdinaryVersionTestBytes(t, target, "different")
}

func TestFinishFreshOrdinaryInstallRequiresExactAbortAfterNativeRefusal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		noReplace  bool
		nativeErr  error
		abortErr   error
		state      persistence.OrdinaryPublicationInstallState
		wrongToken bool
		wantAborts int
		wantReads  int
		wantKind   filedecision.Kind
	}{
		{name: "replacement unavailable", nativeErr: sourcefs.ErrAtomicInstallUnavailable, wantAborts: 1, wantKind: filedecision.RefusedBeforeMutation},
		{name: "no-replace collision", noReplace: true, nativeErr: os.ErrExist, wantAborts: 1, wantKind: filedecision.RefusedBeforeMutation},
		{name: "lost abort acknowledgement", noReplace: true, nativeErr: sourcefs.ErrAtomicInstallUnavailable, abortErr: context.Canceled,
			state: persistence.OrdinaryPublicationInstallAborted, wantAborts: 1, wantReads: 1, wantKind: filedecision.RefusedBeforeMutation},
		{name: "abort rolled back", noReplace: true, nativeErr: os.ErrExist, abortErr: context.Canceled,
			state: persistence.OrdinaryPublicationInstallPending, wantAborts: 1, wantReads: 1, wantKind: filedecision.RecoveryRequired},
		{name: "stale delivery could not abort", nativeErr: sourcefs.ErrAtomicInstallUnavailable, abortErr: persistence.ErrOrdinaryPublicationInstallPending,
			wantAborts: 1, wantReads: 1, wantKind: filedecision.RecoveryRequired},
		{name: "finish is not an abort", nativeErr: sourcefs.ErrAtomicInstallUnavailable, abortErr: context.Canceled,
			state: persistence.OrdinaryPublicationInstallFinished, wantAborts: 1, wantReads: 1, wantKind: filedecision.RecoveryRequired},
		{name: "replacement existence is not a no-replace collision", nativeErr: os.ErrExist, wantKind: filedecision.RecoveryRequired},
		{name: "ordinary native failure", noReplace: true, nativeErr: os.ErrPermission, wantKind: filedecision.RecoveryRequired},
		{name: "mismatched token never calls native", wrongToken: true, wantKind: filedecision.RecoveryRequired},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := persistence.OrdinaryPublicationInstallReceipt{Token: uuid.New(), StagingName: uuid.NewString()}
			guard := persistence.PublicationDeliveryGuard{OperationID: uuid.New(), OrdinaryInstallLeaseToken: receipt.Token}
			if tt.wrongToken {
				guard.OrdinaryInstallLeaseToken = uuid.New()
			}
			repo := &ordinaryVersionTestInstaller{writeErr: tt.abortErr, state: tt.state}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			nativeCalls := 0
			err := finishFreshOrdinaryInstall(ctx, repo, guard, nil, &receipt, tt.noReplace, func() error {
				nativeCalls++
				cancel() // Settlement must be bounded and independent of the delivery.
				return tt.nativeErr
			})
			if got := filedecision.KindOf(err); got != tt.wantKind || tt.nativeErr != nil && !errors.Is(err, tt.nativeErr) {
				t.Fatalf("native outcome = %v (%v), want %v", got, err, tt.wantKind)
			}
			wantNative := 1
			if tt.wrongToken {
				wantNative = 0
			}
			if nativeCalls != wantNative || repo.abortCalls != tt.wantAborts || repo.reads != tt.wantReads || repo.finished {
				t.Fatalf("native calls = %d, repository = %+v", nativeCalls, repo)
			}
			if tt.wantAborts != 0 && (repo.abortToken != receipt.Token || repo.abortGuard != guard || !repo.abortBounded) {
				t.Fatalf("abort did not use the bounded context and exact guard/permit: %+v", repo)
			}
			if tt.wantReads != 0 && (repo.readGuard != guard || !persistence.SameOrdinaryPublicationInstallReceipt(receipt, repo.readReceipt) || !repo.readBounded) {
				t.Fatalf("abort readback did not use the exact receipt and guard: %+v", repo)
			}
		})
	}
}

func TestFinishFreshOrdinaryInstallNeverAbortsAfterNativeMove(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		syncErr      error
		loseReadback bool
		finishErr    error
	}{
		{name: "sync failed with capability error", syncErr: sourcefs.ErrAtomicInstallUnavailable},
		{name: "configured readback failed", loseReadback: true},
		{name: "finish was not acknowledged", finishErr: context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, _, work := makeSimpleStagingTestWork(t)
			ctx := t.Context()
			name := filepath.Base(simpleStagingTestTarget)
			writeOrdinaryVersionTestFile(t, filepath.Join(work.absolute, name), "candidate", time.Unix(1_750_000_000, 0))
			info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
			if err != nil {
				t.Fatal(err)
			}
			receipt := persistence.OrdinaryPublicationInstallReceipt{Token: uuid.New(), Result: persistence.PublicationResult{
				Observation: persistence.PublicationStageObservation{RelativePath: simpleStagingTestTarget},
				InstalledOwnership: persistence.PublicationCurrentOwnership{
					Identity: ordinaryFileMeasurement(simpleStagingTestTarget, info, digest).Identity,
				},
			}}
			guard := persistence.PublicationDeliveryGuard{OrdinaryInstallLeaseToken: receipt.Token}
			repo := &ordinaryVersionTestInstaller{writeErr: tt.finishErr, state: persistence.OrdinaryPublicationInstallPending}
			target := filepath.Join(output, filepath.FromSlash(simpleStagingTestTarget))
			nativeCalls := 0
			err = finishFreshOrdinaryInstall(ctx, repo, guard, work, &receipt, true, func() error {
				nativeCalls++
				if err := work.parent.(sourcefs.OutputMutation).RenameNoReplace(ctx, work.dir, name, work.parent, name); err != nil {
					t.Fatal(err)
				}
				if tt.syncErr != nil {
					work.dir = ordinaryInstallSyncFailure{OutputDirectory: work.dir, err: tt.syncErr}
				}
				if tt.loseReadback {
					work.outputRoot = filepath.Join(output, "unavailable-root")
				}
				return nil
			})
			wantFinish := tt.finishErr != nil
			if filedecision.KindOf(err) != filedecision.RecoveryRequired || !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) ||
				nativeCalls != 1 || repo.abortCalls != 0 || repo.finished != wantFinish || tt.syncErr != nil && !errors.Is(err, tt.syncErr) {
				t.Fatalf("post-move outcome = %v, native calls = %d, repo = %+v", err, nativeCalls, repo)
			}
			assertOrdinaryVersionTestBytes(t, target, "candidate")
		})
	}
}

type ordinaryInstallSyncFailure struct {
	sourcefs.OutputDirectory
	err error
}

func (dir ordinaryInstallSyncFailure) SyncDirectory(context.Context) error { return dir.err }

func TestFinishVerifiedOrdinaryInstallContinuesAfterNativeCancellation(t *testing.T) {
	t.Parallel()
	_, _, work := makeSimpleStagingTestWork(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	name := filepath.Base(simpleStagingTestTarget)
	writeOrdinaryVersionTestFile(t, filepath.Join(work.absolute, name), "candidate", time.Unix(1_750_000_000, 0))
	info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
	if err != nil {
		t.Fatal(err)
	}
	receipt := persistence.OrdinaryPublicationInstallReceipt{Token: uuid.New(), Result: persistence.PublicationResult{
		Observation: persistence.PublicationStageObservation{RelativePath: simpleStagingTestTarget},
		InstalledOwnership: persistence.PublicationCurrentOwnership{
			Identity: ordinaryFileMeasurement(simpleStagingTestTarget, info, digest).Identity,
		},
	}}
	if err := work.parent.(sourcefs.OutputMutation).RenameNoReplace(ctx, work.dir, name, work.parent, name); err != nil {
		t.Fatal(err)
	}
	cancel()
	repo := &ordinaryVersionTestInstaller{}
	guard := persistence.PublicationDeliveryGuard{OrdinaryInstallLeaseToken: receipt.Token}
	if err := finishVerifiedOrdinaryInstall(ctx, repo, guard, work, &receipt); err != nil || !repo.finished || repo.aborted || !repo.finishBounded {
		t.Fatalf("post-rename cancellation prevented bounded settlement: err=%v, repo=%+v", err, repo)
	}
}

func writeOrdinaryVersionTestFile(t *testing.T, path, content string, stamp time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

func assertOrdinaryVersionTestBytes(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("read fixture bytes: got %q, want %q, err=%v", got, want, err)
	}
}

type ordinaryVersionTestInstaller struct {
	finished, aborted bool
	begin             func(persistence.OrdinaryPublicationInstallReceipt) (*persistence.OrdinaryPublicationInstallReceipt, error)
	pending           *persistence.OrdinaryPublicationInstallReceipt
	writeErr          error
	state             persistence.OrdinaryPublicationInstallState
	reads             int
	readBounded       bool
	finishBounded     bool
	abortCalls        int
	abortToken        uuid.UUID
	abortGuard        persistence.PublicationDeliveryGuard
	abortBounded      bool
	readGuard         persistence.PublicationDeliveryGuard
	readReceipt       persistence.OrdinaryPublicationInstallReceipt
}

func (i *ordinaryVersionTestInstaller) BeginOrdinaryPublicationInstall(_ context.Context, _ persistence.PublicationDeliveryGuard, _ persistence.PublicationInputs,
	receipt persistence.OrdinaryPublicationInstallReceipt,
) (*persistence.OrdinaryPublicationInstallReceipt, error) {
	return i.begin(receipt)
}

func (i *ordinaryVersionTestInstaller) PendingOrdinaryPublicationInstall(ctx context.Context, _ persistence.PublicationDeliveryGuard) (*persistence.OrdinaryPublicationInstallReceipt, error) {
	i.recordRead(ctx)
	return i.pending, nil
}

func (i *ordinaryVersionTestInstaller) ReadOrdinaryPublicationInstallState(ctx context.Context, guard persistence.PublicationDeliveryGuard,
	receipt persistence.OrdinaryPublicationInstallReceipt,
) (persistence.OrdinaryPublicationInstallState, error) {
	i.recordRead(ctx)
	i.readGuard, i.readReceipt = guard, receipt
	return i.state, nil
}

func (i *ordinaryVersionTestInstaller) recordRead(ctx context.Context) {
	i.reads++
	i.readBounded = activeOrdinaryTestDeadline(ctx)
}

func (i *ordinaryVersionTestInstaller) FinishOrdinaryPublicationInstall(ctx context.Context, _ persistence.PublicationDeliveryGuard, _ uuid.UUID) (bool, error) {
	i.finished = true
	i.finishBounded = activeOrdinaryTestDeadline(ctx)
	return i.writeErr == nil, i.writeErr
}

func (i *ordinaryVersionTestInstaller) AbortUnstartedOrdinaryPublicationInstall(ctx context.Context, guard persistence.PublicationDeliveryGuard, token uuid.UUID) error {
	i.aborted = true
	i.abortCalls++
	i.abortGuard, i.abortToken = guard, token
	i.abortBounded = activeOrdinaryTestDeadline(ctx)
	return i.writeErr
}

func activeOrdinaryTestDeadline(ctx context.Context) bool {
	deadline, bounded := ctx.Deadline()
	return bounded && time.Until(deadline) <= 5*time.Second && ctx.Err() == nil
}
