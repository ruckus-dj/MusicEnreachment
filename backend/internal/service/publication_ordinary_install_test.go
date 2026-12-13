package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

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
	durableOrdinaryPublicationInstaller
	finished, aborted bool
}

func (i *ordinaryVersionTestInstaller) FinishOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) (bool, error) {
	i.finished = true
	return true, nil
}

func (i *ordinaryVersionTestInstaller) AbortUnstartedOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) error {
	i.aborted = true
	return nil
}
