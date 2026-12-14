package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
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

func TestCreateLibraryDeletionOperationRejectsInvalidSnapshotBeforeDatabase(t *testing.T) {
	positionID := uuid.New()
	dependencies := libraryDeletionDependencies{PositionIDs: []uuid.UUID{positionID}}
	dependencyDigest, err := libraryDeletionDependencyDigest(dependencies)
	if err != nil {
		t.Fatal(err)
	}
	scope := LibraryDeletionScope{
		Kind: "publication", ReleaseID: uuid.New(), PublicationIDs: []uuid.UUID{positionID},
		ManualReceiptRequestIDs: []uuid.UUID{}, DependencyDigest: dependencyDigest,
	}
	digest := sha256.Sum256(mustPublicationJSON(scope))
	valid := LibraryDeletionOperationSnapshot{
		SchemaVersion: 2, Scope: scope, ScopeDigest: hex.EncodeToString(digest[:]),
		ConfirmationDigest: strings.Repeat("a", 64), Dependencies: dependencies,
		OwnershipWitnesses: []json.RawMessage{}, ResidualPublicationIDs: []uuid.UUID{},
	}
	if err := validateLibraryDeletionSnapshot(valid); err != nil {
		t.Fatalf("valid settled snapshot rejected: %v", err)
	}
	for _, tt := range []struct {
		name     string
		residual json.RawMessage
	}{
		{"null", json.RawMessage(`null`)},
		{"non-array", json.RawMessage(`{}`)},
		{"malformed UUID", json.RawMessage(`["not-a-uuid"]`)},
		{"null UUID", json.RawMessage(`[null]`)},
		{"out of scope", mustPublicationJSON([]uuid.UUID{uuid.New()})},
		{"missing ownership witness", mustPublicationJSON([]uuid.UUID{positionID})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := mustPublicationJSON(struct {
				LibraryDeletionOperationSnapshot
				Residual json.RawMessage `json:"residual_publication_ids"`
			}{valid, tt.residual})
			repository := &SetupManagerRepository{}
			if err := repository.CreateOperationWith(t.Context(), nil, &Operation{
				Kind: LibraryDeletionOperationKind, State: "queued", InputSnapshot: raw,
			}); err == nil {
				t.Fatal("invalid snapshot reached operation creation")
			}
		})
	}
}
