//go:build darwin || linux || windows

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestRecoverCurrentPublicationNativeResultRequiresDistinctRecordedVersion(t *testing.T) {
	const oldBytes, newBytes = "old audio", "new audio"
	const target = "track.flac"
	oldTime := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
	newTime := oldTime.Add(2 * time.Second)
	for _, tt := range []struct {
		name                string
		targetBytes         string
		targetTime          time.Time
		sameRecordedVersion bool
		changeRoot          bool
		wantRecovery        bool
		wantConflict        bool
	}{
		{name: "unchanged predecessor may retry", targetBytes: oldBytes, targetTime: oldTime},
		{name: "exact renamed candidate settles", targetBytes: newBytes, targetTime: newTime, wantRecovery: true},
		{name: "changed mtime", targetBytes: newBytes, targetTime: oldTime, wantConflict: true},
		{name: "changed digest", targetBytes: oldBytes, targetTime: newTime, wantConflict: true},
		{name: "configured root replaced after opening", targetBytes: newBytes, targetTime: newTime, changeRoot: true, wantConflict: true},
		{
			name: "same version different bytes cannot settle", targetBytes: newBytes, targetTime: oldTime,
			sameRecordedVersion: true, wantConflict: true,
		},
		{
			name: "same version different bytes cannot retry via predecessor", targetBytes: oldBytes, targetTime: oldTime,
			sameRecordedVersion: true, wantConflict: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			filename := filepath.Join(dir, target)
			if err := os.WriteFile(filename, []byte(tt.targetBytes), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filename, tt.targetTime, tt.targetTime); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filename)
			if err != nil {
				t.Fatal(err)
			}
			if !fileversion.SameMTime(info.ModTime(), tt.targetTime) {
				t.Fatalf("fixture mtime = %v, want %v", info.ModTime(), tt.targetTime)
			}
			root, err := sourcefs.NewOutputOpener().OpenRoot(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			if tt.changeRoot {
				if err := os.Rename(dir, filepath.Join(t.TempDir(), "old-root")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeOrdinaryVersionTestFile(t, filename, oldBytes, tt.targetTime)
			}

			identity := func(body string, when time.Time) persistence.PublicationFileIdentity {
				size, mtime := int64(len(body)), when.UnixMicro()
				return persistence.PublicationFileIdentity{
					SizeBytes: &size, MTime: &mtime, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body))),
				}
			}
			recordedTime := newTime
			if tt.sameRecordedVersion {
				recordedTime = oldTime
			}
			recorded := identity(newBytes, recordedTime)
			attempt := &persistence.TrackPublicationAttempt{
				NamespaceManifest: []byte(`{"version":1,"nodes":[{"relative_path":"track.flac","canonical_key":"track.flac","node_kind":"file"}]}`),
				ExecutionStart: &persistence.CurrentPublicationExecutionStart{
					NativeResult: &persistence.PublicationResult{
						Observation: persistence.PublicationStageObservation{RelativePath: target, PayloadSHA256: recorded.SHA256,
							Ownership: persistence.ArtifactOwnership{ExpectedSize: recorded.SizeBytes, ExpectedMTime: recorded.MTime}},
						InstalledOwnership: persistence.PublicationCurrentOwnership{
							Version: persistence.PublicationCurrentOwnershipVersion, Identity: recorded,
						},
					},
				},
			}
			move := &persistence.MatchingRecheckPublicationMoveInput{
				Current: persistence.PublicationCurrentWitness{RelativePath: target, Ownership: identity(oldBytes, oldTime)},
			}
			repo := &scriptedPublicationExecutorRepository{
				commit: func(_ context.Context, _ persistence.PublicationDeliveryGuard, result persistence.PublicationResult) (bool, error) {
					return result.RecordedNativeRecovery, nil
				},
			}
			executor := &PublicationExecutor{repository: repo, coordinator: publication.NewCoordinator()}
			recovered, err := executor.recoverCurrentPublicationNativeResult(t.Context(), attempt,
				persistence.PublicationDeliveryGuard{}, dir, root, move)
			if recovered != tt.wantRecovery || (repo.committedResult != nil) != tt.wantRecovery {
				t.Fatalf("recovered = %v, committed = %v, error = %v; want recovered and committed = %v",
					recovered, repo.committedResult != nil, err, tt.wantRecovery)
			}
			if tt.wantConflict {
				if !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
					t.Fatalf("recovery error = %v, want admission conflict", err)
				}
			} else if err != nil {
				t.Fatalf("recovery error = %v", err)
			}
		})
	}
}
