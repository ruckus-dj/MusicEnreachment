//go:build darwin || linux || windows

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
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
