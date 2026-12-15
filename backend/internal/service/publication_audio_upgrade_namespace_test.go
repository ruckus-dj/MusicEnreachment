package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestAudioUpgradeNamespacePreservesExactCurrentDirectoryClaims(t *testing.T) {
	for _, tt := range []struct {
		name                string
		currentExt          string
		foreignLeaf         bool
		duplicateDirectory  bool
		unreservedDirectory bool
	}{
		{name: "AAC to ALAC at the same M4A path", currentExt: ".m4a"},
		{name: "extension change", currentExt: ".mp3"},
		{name: "extension change with a foreign target", currentExt: ".mp3", foreignLeaf: true},
		{name: "duplicate directory claims", currentExt: ".m4a", duplicateDirectory: true},
		{name: "directory not reserved by CURRENT", currentExt: ".m4a", unreservedDirectory: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := prepareFirstPublicationRoot(t)
			positionID, generation, foreignID := uuid.New(), uuid.New(), uuid.New()
			const directory = "Artist/Album (2024)"
			current := directory + "/Track" + tt.currentExt
			lossless := true
			target, err := audioUpgradeTargetRelativePath(current, publication.AudioFormatSource, publication.AudioSourceFacts{
				Codec: "alac", Lossless: &lossless, Container: publication.AudioContainerM4A, SupportedSourceContainer: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if target != directory+"/Track.m4a" {
				t.Fatalf("unexpected ALAC target %q", target)
			}
			if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(directory)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(current)), []byte("published audio"), 0o600); err != nil {
				t.Fatal(err)
			}

			artistScope, albumScope := "artist-scope", "album-scope"
			artist := persistence.PublicationNamespaceClaim{
				ID: uuid.New(), CanonicalKey: "artist-key", RelativePath: "Artist",
				NodeKind: "dir", DirectoryScopeKey: &artistScope,
			}
			album := persistence.PublicationNamespaceClaim{
				ID: uuid.New(), CanonicalKey: "artist-key/current-album-key", RelativePath: directory,
				NodeKind: "dir", DirectoryScopeKey: &albumScope,
			}
			sibling := persistence.PublicationNamespaceClaim{
				ID: uuid.New(), CanonicalKey: "artist-key/sibling-album-key", RelativePath: "Artist/Album (2020)",
				NodeKind: "dir", DirectoryScopeKey: &albumScope,
			}
			leaf := persistence.PublicationNamespaceClaim{
				ID: uuid.New(), CanonicalKey: album.CanonicalKey + "/current-file-key", RelativePath: current,
				NodeKind: "file", OwnerPositionID: &positionID,
			}
			claims := []persistence.PublicationNamespaceClaim{artist, sibling, album, leaf}
			currentNodes := []persistence.LibraryPublicationNamespaceNode{
				{Claim: artist, PositionID: &positionID, Generation: &generation},
				{Claim: album, PositionID: &positionID, Generation: &generation},
				{Claim: leaf, PositionID: &positionID, Generation: &generation},
			}
			if tt.foreignLeaf {
				claims = append(claims, persistence.PublicationNamespaceClaim{
					ID: uuid.New(), CanonicalKey: album.CanonicalKey + "/foreign-file-key", RelativePath: target,
					NodeKind: "file", OwnerPositionID: &foreignID,
				})
			}
			if tt.duplicateDirectory {
				duplicate := album
				duplicate.ID, duplicate.CanonicalKey = uuid.New(), artist.CanonicalKey+"/duplicate-album-key"
				claims = append(claims, duplicate)
			}
			if tt.unreservedDirectory {
				currentNodes[1].Claim = sibling
			}

			nodes, err := planAudioUpgradeNamespace(t.Context(), root, positionID, target, claims, currentNodes, current, &leaf.ID)
			switch {
			case tt.foreignLeaf:
				if err == nil || !strings.Contains(err.Error(), "is occupied") || len(nodes) != 0 {
					t.Fatalf("foreign target: nodes = %#v, err = %v", nodes, err)
				}
				return
			case tt.duplicateDirectory:
				if err == nil || !strings.Contains(err.Error(), "conflicting equivalent claims") || len(nodes) != 0 {
					t.Fatalf("duplicate directory: nodes = %#v, err = %v", nodes, err)
				}
				return
			case tt.unreservedDirectory:
				if !errors.Is(err, persistence.ErrPublicationAdmissionConflict) || len(nodes) != 0 {
					t.Fatalf("unreserved directory: nodes = %#v, err = %v", nodes, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != 3 {
				t.Fatalf("upgrade namespace = %#v", nodes)
			}
			for i, claim := range []persistence.PublicationNamespaceClaim{artist, album} {
				want := persistence.PublicationNamespaceNode{
					CanonicalKey: claim.CanonicalKey, RelativePath: claim.RelativePath,
					NodeKind: "dir", DirectoryScope: *claim.DirectoryScopeKey,
				}
				if nodes[i] != want {
					t.Errorf("directory node = %#v, want %#v", nodes[i], want)
				}
			}
			if nodes[2].NodeKind != "file" || nodes[2].RelativePath != target ||
				canonicalNamespaceParent(nodes[2].CanonicalKey) != album.CanonicalKey ||
				(nodes[2].CanonicalKey == leaf.CanonicalKey) != (current == target) {
				t.Errorf("unexpected upgrade file node %#v", nodes[2])
			}
		})
	}
}

func TestAudioUpgradeNamespaceRejectsOccupiedTargetWithoutSuffix(t *testing.T) {
	for _, test := range []struct {
		name          string
		claim         bool
		currentOwnsIt bool
	}{
		{name: "unmanaged file"},
		{name: "foreign claim", claim: true},
		{name: "same-position claim other than CURRENT", claim: true, currentOwnsIt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := prepareFirstPublicationRoot(t)
			positionID, foreignID := uuid.New(), uuid.New()
			current := persistence.PublicationNamespaceClaim{
				ID: uuid.New(), CanonicalKey: "current-file", RelativePath: "foo.mp3",
				NodeKind: "file", OwnerPositionID: &positionID,
			}
			claims := []persistence.PublicationNamespaceClaim{current}
			if test.claim {
				owner := foreignID
				if test.currentOwnsIt {
					owner = positionID
				}
				claims = append(claims, persistence.PublicationNamespaceClaim{
					ID: uuid.New(), CanonicalKey: "other-file", RelativePath: "foo.flac",
					NodeKind: "file", OwnerPositionID: &owner,
				})
			} else if err := os.WriteFile(filepath.Join(root, "foo.flac"), []byte("occupied"), 0o600); err != nil {
				t.Fatal(err)
			}

			nodes, err := planAudioUpgradeNamespace(t.Context(), root, positionID, "foo.flac", claims, nil, current.RelativePath, &current.ID)
			if err == nil {
				t.Fatalf("occupied target unexpectedly planned as %#v", nodes)
			}
			if len(nodes) != 0 {
				t.Fatalf("occupied target produced suffix: %#v", nodes)
			}
		})
	}
}

func TestAudioUpgradeNamespaceRejectsNativeAlias(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	parent, err := sourcefs.NewOutputOpener().OpenRoot(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	equivalent, probeErr := sourcefs.NativeCompareComponentsIn(context.Background(), parent, "FOO.FLAC", "foo.flac")
	closeErr := parent.Close()
	if probeErr != nil || closeErr != nil {
		t.Fatalf("probe native equivalence: %v", errors.Join(probeErr, closeErr))
	}
	if !equivalent {
		t.Skip("filesystem treats case variants as distinct")
	}
	positionID, foreignID := uuid.New(), uuid.New()
	current := persistence.PublicationNamespaceClaim{
		ID: uuid.New(), CanonicalKey: "current-file", RelativePath: "foo.mp3",
		NodeKind: "file", OwnerPositionID: &positionID,
	}
	claims := []persistence.PublicationNamespaceClaim{
		current,
		{ID: uuid.New(), CanonicalKey: "foreign-file", RelativePath: "FOO.FLAC", NodeKind: "file", OwnerPositionID: &foreignID},
	}

	nodes, err := planAudioUpgradeNamespace(t.Context(), root, positionID, "foo.flac", claims, nil, current.RelativePath, &current.ID)
	if err == nil {
		t.Fatalf("native alias target unexpectedly planned as %#v", nodes)
	}
}
