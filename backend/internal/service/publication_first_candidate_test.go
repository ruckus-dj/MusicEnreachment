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
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type preparedRecoveryStore struct {
	scriptedPublicationExecutorRepository
	publicationCandidateStore // Other candidate methods are not used in recovery.
	settled                   bool
}

func (*preparedRecoveryStore) HasPublicationPreparedCandidate(context.Context, string) (bool, error) {
	return false, nil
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
	if err := install(ctx); err != nil {
		return false, err
	}
	store.settled = true
	return true, nil
}

func TestPreparedCandidateRecoveryRequiresExactDestinationVersionAndDigest(t *testing.T) {
	const candidateBytes = "candidate"
	const target = "track.flac"
	for _, tt := range []struct {
		name        string
		changeBytes bool
		changeMTime bool
	}{
		{name: "exact renamed candidate settles"},
		{name: "same version different bytes", changeBytes: true},
		{name: "same bytes stale version", changeMTime: true},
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
			if err := os.Rename(privatePath, destination); err != nil {
				t.Fatal(err)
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
			targetInfo, err := os.Stat(destination)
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

			store := &preparedRecoveryStore{}
			executor := &PublicationExecutor{repository: store}
			err = executor.installFirstPublicationCandidate(
				ctx,
				attempt,
				persistence.PublicationInputs{Audio: &persistence.PublicationAudioInput{}},
				persistence.PublicationDeliveryGuard{},
				output,
				staging.root,
				install,
				func() {},
			)
			if tt.changeBytes || tt.changeMTime {
				var canceled *river.JobCancelError
				if !errors.As(err, &canceled) || store.settled {
					t.Fatalf("recovery settled = %v, error = %v; want cancellation without settlement", store.settled, err)
				}
			} else if err != nil || !store.settled {
				t.Fatalf("recovery settled = %v, error = %v; want settlement", store.settled, err)
			}
			if got, err := os.ReadFile(destination); err != nil || string(got) != wantBytes {
				t.Fatalf("destination changed during recovery: %q, %v", got, err)
			}
		})
	}
}
