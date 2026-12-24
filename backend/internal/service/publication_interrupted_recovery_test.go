//go:build darwin || linux || windows

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestRecoverInterruptedSamePathMatchingMoveWithoutCandidateRequiresExactPredecessor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		change func(*testing.T, string, time.Time)
	}{
		{name: "unchanged predecessor permits fresh preparation"},
		{name: "unrelated bytes with the same version are not adoptable", change: func(t *testing.T, target string, stamp time.Time) {
			writeOrdinaryVersionTestFile(t, target, "different", stamp)
		}},
		{name: "predecessor bytes with a different version are not proof", change: func(t *testing.T, target string, stamp time.Time) {
			writeOrdinaryVersionTestFile(t, target, "incumbent", stamp.Add(2*time.Second))
		}},
		{name: "missing target cannot be the approved predecessor", change: func(t *testing.T, target string, _ time.Time) {
			if err := os.Remove(target); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, root, work := makeSimpleStagingTestWork(t)
			target := filepath.Join(output, filepath.FromSlash(simpleStagingTestTarget))
			writeOrdinaryVersionTestFile(t, target, "incumbent", time.Unix(1_750_000_000, 0))
			info, digest, err := observeSimplePublicationCandidate(t.Context(), work.parent, filepath.Base(target))
			if err != nil {
				t.Fatal(err)
			}
			move := &persistence.MatchingRecheckPublicationMoveInput{SamePath: true, Current: persistence.PublicationCurrentWitness{
				RelativePath: simpleStagingTestTarget, Ownership: ordinaryFileMeasurement(simpleStagingTestTarget, info, digest).Identity,
			}}
			if tt.change != nil {
				tt.change(t, target, info.ModTime())
			}
			repo := &scriptedPublicationExecutorRepository{}
			executor := &PublicationExecutor{repository: repo}
			attempt := &persistence.TrackPublicationAttempt{NamespaceManifest: []byte(`{"version":1,"nodes":[
				{"relative_path":"album","canonical_key":"album","node_kind":"dir","directory_scope":"album"},
				{"relative_path":"album/track.flac","canonical_key":"album/track.flac","node_kind":"file"}]}`)}
			input := persistence.PublicationInputs{Version: persistence.PublicationInputsVersion, IntentKind: "audio", Audio: &persistence.PublicationAudioInput{}}
			recovered, err := executor.recoverInterruptedFirstAudio(t.Context(), attempt, input, persistence.PublicationDeliveryGuard{},
				output, root, nil, move)
			if recovered || repo.committedResult != nil {
				t.Fatal("unrecorded target was adopted")
			}
			if tt.change == nil && err != nil || tt.change != nil && !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
				t.Fatalf("recovery error = %v", err)
			}
		})
	}
}

// Model a lossless remux with distinct packet hashes for the inspected and rebuilt files.
type interruptedPacketRunner struct {
	inspection string
	foreign    bool
}

func (r interruptedPacketRunner) Run(_ context.Context, _ string, args ...string) (PublicationCommandResult, error) {
	result := PublicationCommandResult{QuiescenceEstablished: true}
	if slices.Contains(args, "-hash") {
		packets := "held audio"
		if r.foreign && slices.Contains(args, r.inspection) {
			packets = "foreign audio"
		}
		result.Output = fmt.Appendf(nil, "SHA256=%x", sha256.Sum256([]byte(packets)))
	}
	return result, nil
}

func TestInterruptedPublicationRequiresMatchingEncodedAudio(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("frozen source bytes")
	name := filepath.Join(root, "input.flac")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	hold := persistence.PublicationSourceHold{HoldUUID: uuid.New(), SourceRootID: uuid.New(), SourceLocationID: uuid.New(), WorkID: uuid.New(), MediaVariantID: uuid.New(),
		ConfiguredPath: root, InventoryPath: root, RelativePath: filepath.Base(name), SizeBytes: info.Size(), Mtime: sourceScanMtime(info.ModTime())}
	repo := &scriptedPublicationExecutorRepository{
		sourceHold: func(context.Context, persistence.PublicationDeliveryGuard) (uuid.UUID, bool, error) {
			return hold.HoldUUID, true, nil
		},
		checkSourceHold: func(_ context.Context, _ persistence.PublicationDeliveryGuard, id uuid.UUID) (persistence.PublicationSourceHold, bool, error) {
			return hold, id == hold.HoldUUID, nil
		},
	}
	input := persistence.PublicationInputs{Format: publication.AudioFormatSource, Audio: &persistence.PublicationAudioInput{
		RootID: hold.SourceRootID, LocationID: hold.SourceLocationID, WorkID: hold.WorkID, MediaVariantID: hold.MediaVariantID,
		ConfiguredRootPath: root, InventoryRootPath: root, RelativePath: hold.RelativePath, SizeBytes: hold.SizeBytes, MTime: hold.Mtime,
		SourceSHA256: fmt.Sprintf("%x", sha256.Sum256(data)),
		AudioFacts:   persistence.PersistedAudioFacts{Codec: "flac", Container: publication.AudioContainerFLAC, SupportedSourceContainer: true, Lossless: new(true), Channels: new(2)},
	}}
	executor := &PublicationExecutor{repository: repo}
	for _, foreign := range []bool{false, true} {
		dir := t.TempDir()
		inspection := filepath.Join(dir, "installed.flac")
		commands := newSimplePublicationTrackingRunner(interruptedPacketRunner{inspection: inspection, foreign: foreign})
		err := executor.verifyInterruptedPublicationAudio(t.Context(), persistence.PublicationDeliveryGuard{}, input, commands, "ffmpeg", dir, inspection)
		if foreign && !errors.Is(err, persistence.ErrPublicationAdmissionConflict) || !foreign && err != nil {
			t.Fatalf("interrupted publication (foreign packets=%t): %v", foreign, err)
		}
	}
}
