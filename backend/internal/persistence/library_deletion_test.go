package persistence

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestLibraryDeletionWitnessUsesRegisteredFileVersion(t *testing.T) {
	root := t.TempDir()
	size, mtime := int64(0), int64(0) // Both are valid measurements, not missing fields.
	witness := LibraryDeletionPublicationWitness{
		PositionID: uuid.New(), Epoch: uuid.New(), Generation: uuid.New(),
		RelativePath: "album/track.flac", OutputRoot: root, NativePath: filepath.Join(root, "album", "track.flac"),
		FileSize: &size, ModifiedAt: &mtime,
	}
	current := TrackPublication{
		PositionID: witness.PositionID, Epoch: witness.Epoch, Generation: witness.Generation, RelativePath: witness.RelativePath,
		Ownership: json.RawMessage(`{"version":1,"identity":{"size_bytes":0,"mtime":0}}`),
	}
	raw := mustPublicationJSON(witness)
	if err := validateDeletionWitnessPositions([]TrackPublication{current}, []json.RawMessage{raw}); err != nil {
		t.Fatalf("valid version-only witness rejected: %v", err)
	}

	for _, tt := range []struct {
		name   string
		mutate func(*TrackPublication)
	}{
		{"generation", func(current *TrackPublication) { current.Generation = uuid.New() }},
		{"path", func(current *TrackPublication) { current.RelativePath = "album/different.flac" }},
		{"size", func(current *TrackPublication) {
			current.Ownership = json.RawMessage(`{"version":1,"identity":{"size_bytes":1,"mtime":0}}`)
		}},
		{"mtime", func(current *TrackPublication) {
			current.Ownership = json.RawMessage(`{"version":1,"identity":{"size_bytes":0,"mtime":1}}`)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stale := current
			tt.mutate(&stale)
			if err := validateDeletionWitnessPositions([]TrackPublication{stale}, []json.RawMessage{raw}); !errors.Is(err, ErrLibraryDeletionConflict) {
				t.Fatalf("changed CURRENT: %v, want library deletion conflict", err)
			}
		})
	}
	witness.ModifiedAt = nil
	if _, err := DecodeLibraryDeletionPublicationWitness(mustPublicationJSON(witness)); err == nil {
		t.Fatal("accepted witness without mtime")
	}
}
