package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
		{name: "frozen authority refused", beginErr: errors.Join(persistence.ErrOrdinaryPublicationInstallNotAdmitted, persistence.ErrPublicationAdmissionConflict), wantKind: filedecision.RefusedBeforeMutation},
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
	oldRoot := filepath.Join(t.TempDir(), "old-root")
	if err := os.Rename(output, oldRoot); err != nil {
		t.Fatal(err)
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

func (i *ordinaryVersionTestInstaller) ReadOrdinaryPublicationInstallState(ctx context.Context, _ persistence.PublicationDeliveryGuard,
	_ persistence.OrdinaryPublicationInstallReceipt,
) (persistence.OrdinaryPublicationInstallState, error) {
	i.recordRead(ctx)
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

func (i *ordinaryVersionTestInstaller) AbortUnstartedOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) error {
	i.aborted = true
	return i.writeErr
}

func activeOrdinaryTestDeadline(ctx context.Context) bool {
	deadline, bounded := ctx.Deadline()
	return bounded && time.Until(deadline) <= 5*time.Second && ctx.Err() == nil
}
