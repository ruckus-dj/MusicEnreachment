package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func prepareFirstPublicationRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "analysis"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestPlanFirstPublicationNamespaceDoesNotCreateTargets(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID := uuid.New()
	candidates := []publication.NamespaceCandidate{{
		RelativePath: "Музыка.flac",
		NodeKind:     "file",
		PositionID:   positionID,
	}}

	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, candidates, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath != candidates[0].RelativePath || nodes[0].NodeKind != "file" {
		t.Fatalf("unexpected namespace plan: %#v", nodes)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "analysis" || !entries[0].IsDir() {
		t.Fatalf("namespace planning changed output root: %v", entries)
	}
	analysisEntries, err := os.ReadDir(filepath.Join(root, "analysis"))
	if err != nil {
		t.Fatal(err)
	}
	if len(analysisEntries) != 0 {
		t.Fatalf("namespace planning left technical-area artifacts: %v", analysisEntries)
	}
	if _, err := os.Stat(filepath.Join(root, candidates[0].RelativePath)); !os.IsNotExist(err) {
		t.Fatalf("candidate unexpectedly exists: %v", err)
	}
}

func TestPlanFirstPublicationNamespaceAddsStableSuffixForFilesystemCollision(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID := uuid.MustParse("12345678-1234-4234-8234-123456789abc")
	const existing = "Track - Live.ogg"
	if err := os.WriteFile(filepath.Join(root, existing), []byte("unmanaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	components, err := publication.RenderPathFromTokens("{TRACK_NAME}.{EXT}", "ogg", map[string]string{"TRACK_NAME": "Track:Live"})
	if err != nil || len(components) != 1 || components[0] != existing {
		t.Fatalf("expected a sanitized name colliding with %q, got %v, %v", existing, components, err)
	}
	candidates := []publication.NamespaceCandidate{{RelativePath: components[0], NodeKind: "file", PositionID: positionID}}
	for i := 0; i < 2; i++ {
		nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, candidates, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) != 1 || nodes[0].RelativePath != "Track - Live [12345678].ogg" {
			t.Fatalf("planned node = %#v", nodes)
		}
	}
	contents, err := os.ReadFile(filepath.Join(root, existing))
	if err != nil || string(contents) != "unmanaged" {
		t.Fatalf("unmanaged collision changed: contents %q, err %v", contents, err)
	}
}

func TestPlanFirstPublicationNamespaceDoesNotReuseAbandonedSamePositionPath(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID := uuid.MustParse("12345678-1234-4234-8234-123456789abc")
	if err := os.WriteFile(filepath.Join(root, "Track.ogg"), []byte("archived publication"), 0o600); err != nil {
		t.Fatal(err)
	}
	claims := []persistence.PublicationNamespaceClaim{{
		CanonicalKey: "Track.ogg", RelativePath: "Track.ogg", NodeKind: "file",
		OwnerPositionID: &positionID, Abandoned: true,
	}}
	candidates := []publication.NamespaceCandidate{{RelativePath: "Track.ogg", NodeKind: "file", PositionID: positionID}}
	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, candidates, claims)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath == "Track.ogg" {
		t.Fatalf("abandoned same-position path was reused: %#v", nodes)
	}

	free := []publication.NamespaceCandidate{{RelativePath: "Alternate.ogg", NodeKind: "file", PositionID: positionID}}
	nodes, err = planFirstPublicationNamespace(context.Background(), root, positionID, free, claims)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath != "Alternate.ogg" {
		t.Fatalf("abandoned claim blocked a free path: %#v", nodes)
	}
}

func TestPlanFirstPublicationNamespaceDetectsNativeEquivalentFilesystemCollision(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID := uuid.New()
	if err := os.WriteFile(filepath.Join(root, "TRACK.OGG"), []byte("unmanaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent, err := sourcefs.NewOutputOpener().OpenRoot(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	equivalent, probeErr := sourcefs.NativeCompareComponentsIn(context.Background(), parent, "TRACK.OGG", "track.ogg")
	closeErr := parent.Close()
	if probeErr != nil || closeErr != nil {
		t.Fatalf("probe native equivalence: %v", errors.Join(probeErr, closeErr))
	}
	if !equivalent {
		t.Skip("filesystem treats case variants as distinct")
	}
	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, []publication.NamespaceCandidate{{RelativePath: "track.ogg", NodeKind: "file", PositionID: positionID}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath == "track.ogg" {
		t.Fatalf("native-equivalent collision was not suffixed: %#v", nodes)
	}
}

func TestPlanFirstPublicationNamespaceExtendsSuffixAroundDurableClaims(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID, other := uuid.MustParse("12345678-1234-4234-8234-123456789abc"), uuid.New()
	claims := []persistence.PublicationNamespaceClaim{
		{CanonicalKey: "occupied-base", RelativePath: "Track.ogg", NodeKind: "file", OwnerPositionID: &other},
		{CanonicalKey: "occupied-short-suffix", RelativePath: "Track [12345678].ogg", NodeKind: "file", OwnerPositionID: &other},
	}
	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, []publication.NamespaceCandidate{{RelativePath: "Track.ogg", NodeKind: "file", PositionID: positionID}}, claims)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath != "Track [123456781234].ogg" {
		t.Fatalf("planned node = %#v", nodes)
	}
}

func TestPlanFirstPublicationNamespaceMapsRenderedParentToPinnedScopePath(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	if err := os.Mkdir(filepath.Join(root, "Pinned"), 0o700); err != nil {
		t.Fatal(err)
	}
	positionID := uuid.New()
	scope := "release-scope"
	claims := []persistence.PublicationNamespaceClaim{{CanonicalKey: "existing-directory", RelativePath: "Pinned", NodeKind: "directory", DirectoryScopeKey: &scope}}
	candidates := []publication.NamespaceCandidate{
		{RelativePath: "Rendered/track.ogg", NodeKind: "file", PositionID: positionID},
		{RelativePath: "Rendered", NodeKind: "directory", DirectoryScope: scope, PositionID: positionID},
	}
	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, candidates, claims)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].RelativePath != "Pinned/track.ogg" || nodes[1].RelativePath != "Pinned" {
		t.Fatalf("scope-pinned paths = %#v", nodes)
	}
}

func TestPlanFirstPublicationNamespaceProbesOnlyScopedParents(t *testing.T) {
	t.Run("scratch reuse follows pinned parent", func(t *testing.T) {
		ctx := t.Context()
		root := prepareFirstPublicationRoot(t)
		pin := func(relative string) *countingNamespaceProbeParent {
			dir, err := sourcefs.NewOutputOpener().OpenRoot(ctx, filepath.Join(root, relative))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dir.Close() })
			return &countingNamespaceProbeParent{
				OutputDirectory:          dir,
				OutputDirectoryTraversal: dir.(sourcefs.OutputDirectoryTraversal),
				OutputCleanup:            dir.(sourcefs.OutputCleanup),
			}
		}
		ancestor := pin("")
		var child *countingNamespaceProbeParent
		openParent := func(relative string) (sourcefs.OutputDirectory, error) {
			if relative == "" {
				return ancestor, nil
			}
			if relative == "child" && child != nil {
				return child, nil
			}
			return nil, os.ErrNotExist
		}
		compare := newPublicationNamespaceComparator(openParent)
		ancestor.nextErr = errors.New("scratch unavailable")
		if _, err := compare(ctx, "child", "One", "Two"); !errors.Is(err, ancestor.nextErr) {
			t.Fatalf("scratch error = %v", err)
		}
		ancestor.nextErr = nil
		check := func(ctx context.Context, parent, a, b string, want bool) {
			t.Helper()
			if got, err := compare(ctx, parent, a, b); err != nil || got != want {
				t.Fatalf("compare(%q, %q, %q) = %t, %v; want %t", parent, a, b, got, err, want)
			}
		}
		check(ctx, "child", "One", "Two", false)
		check(ctx, "child", "One", "Two", false)
		check(ctx, "child", "Two", "One", false)
		check(ctx, "child", "Same", "Same", true)
		check(ctx, "child", "Same", "Same", true)
		if ancestor.probes != 4 {
			t.Fatalf("ancestor scratch attempts = %d, want 4", ancestor.probes)
		}
		if err := os.Mkdir(filepath.Join(root, "child"), 0o700); err != nil {
			t.Fatal(err)
		}
		child = pin("child")
		check(ctx, "child", "One", "Two", false)
		check(ctx, "child", "One", "Two", false)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := compare(cancelled, "child", "One", "Two"); !errors.Is(err, context.Canceled) {
			t.Fatalf("cached comparison on cancelled context = %v", err)
		}
		if child.probes != 1 {
			t.Fatalf("newly pinned child scratch attempts = %d, want 1", child.probes)
		}
		compare = newPublicationNamespaceComparator(openParent)
		check(ctx, "child", "One", "Two", false)
		if child.probes != 2 {
			t.Fatalf("new plan scratch attempts = %d, want 2", child.probes)
		}
	})

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Neither the unrelated technical path nor the obsolete rendered spelling
	// is a directory that the planner may use for this target.
	for _, name := range []string{"analysis", "Rendered"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pinned := filepath.Join(root, "Pinned")
	if err := os.Mkdir(pinned, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pinned, "track.ogg"), []byte("unmanaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	positionID := uuid.MustParse("12345678-1234-4234-8234-123456789abc")
	scope := "release"
	claims := []persistence.PublicationNamespaceClaim{{CanonicalKey: "root-dir", RelativePath: "Pinned", NodeKind: "dir", DirectoryScopeKey: &scope}}
	release := publication.NamespaceCandidate{RelativePath: "Rendered", NodeKind: "directory", DirectoryScope: scope, PositionID: positionID}
	for _, tt := range []struct {
		name       string
		candidates []publication.NamespaceCandidate
		want       string
	}{
		{
			name: "existing parent",
			candidates: []publication.NamespaceCandidate{
				release,
				{RelativePath: "Rendered/track.ogg", NodeKind: "file", PositionID: positionID},
			},
			want: "Pinned/track [12345678].ogg",
		},
		{
			name: "prospective parent",
			candidates: []publication.NamespaceCandidate{
				release,
				{RelativePath: "Rendered/Disc 2", NodeKind: "directory", DirectoryScope: "disc2", PositionID: positionID},
				{RelativePath: "Rendered/Disc 2/track.ogg", NodeKind: "file", PositionID: positionID},
			},
			want: "Pinned/Disc 2/track.ogg",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, tt.candidates, claims)
			if err != nil {
				t.Fatal(err)
			}
			if got := nodes[len(nodes)-1].RelativePath; got != tt.want {
				t.Fatalf("planned track path = %q, want %q", got, tt.want)
			}
			entries, err := os.ReadDir(pinned)
			if err != nil || len(entries) != 1 || entries[0].Name() != "track.ogg" {
				t.Fatalf("planning created live entries: %v, %v", entries, err)
			}
		})
	}
	for _, name := range []string{"analysis", "Rendered"} {
		if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(data) != "keep" {
			t.Fatalf("unrelated path %q changed: data=%q, err=%v", name, data, err)
		}
	}
}

type countingNamespaceProbeParent struct {
	sourcefs.OutputDirectory
	sourcefs.OutputDirectoryTraversal
	sourcefs.OutputCleanup
	probes  int
	nextErr error
}

func (p *countingNamespaceProbeParent) CreateDirExclusive(ctx context.Context, name string) (sourcefs.OutputDirectory, error) {
	p.probes++
	if p.nextErr != nil {
		return nil, p.nextErr
	}
	return p.OutputDirectory.CreateDirExclusive(ctx, name)
}

func TestPlanCurrentComparisonNamespaceExemptsOnlyExactDiskSpelling(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID, claimID := uuid.New(), uuid.New()
	const current = "track.ogg"
	claims := []persistence.PublicationNamespaceClaim{{ID: claimID, CanonicalKey: "current", RelativePath: current, NodeKind: "file", OwnerPositionID: &positionID}}
	candidates := []publication.NamespaceCandidate{{RelativePath: current, NodeKind: "file", PositionID: positionID}}
	currentFile := filepath.Join(root, current)
	if err := os.WriteFile(currentFile, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := planCurrentComparisonNamespace(context.Background(), root, positionID, candidates, claims, current, &claimID); err != nil {
		t.Fatalf("exact CURRENT target lost its exemption: %v", err)
	}
	if _, err := planCurrentComparisonNamespace(context.Background(), root, positionID, candidates, nil, current, &claimID); err == nil {
		t.Fatal("missing CURRENT claim granted an on-disk exemption")
	}
	if err := os.Remove(currentFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "TRACK.OGG"), []byte("unmanaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(currentFile); errors.Is(err, os.ErrNotExist) {
		t.Skip("filesystem treats case variants as distinct")
	} else if err != nil {
		t.Fatal(err)
	}
	if _, err := planCurrentComparisonNamespace(context.Background(), root, positionID, candidates, claims, current, &claimID); err == nil {
		t.Fatal("native alias of CURRENT target inherited the exact-spelling exemption")
	}
}

func TestPublicationNamespaceExemptionRequiresRegularFile(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	const name = "current.ogg"
	if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := sourcefs.NewOutputOpener().OpenRoot(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if occupied, err := publicationNamespaceDiskOccupied(t.Context(), dir, name, true); err != nil || !occupied {
		t.Fatalf("CURRENT path occupied by a directory: occupied=%t err=%v", occupied, err)
	}
}

func TestPlanFirstPublicationNamespacePreservesOwnDurableSuffix(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	positionID := uuid.MustParse("12345678-1234-4234-8234-123456789abc")
	claims := []persistence.PublicationNamespaceClaim{{CanonicalKey: "own-file", RelativePath: "Track [12345678].ogg", NodeKind: "file", OwnerPositionID: &positionID}}
	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, []publication.NamespaceCandidate{{RelativePath: "Track.ogg", NodeKind: "file", PositionID: positionID}}, claims)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath != "Track [12345678].ogg" {
		t.Fatalf("durable chosen path changed: %#v", nodes)
	}
}

func TestPlanFirstPublicationNamespaceIgnoresUnprobeableUnrelatedSiblings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not permit these sibling names")
	}
	root := prepareFirstPublicationRoot(t)
	names := []string{"unrelated:name", `unrelated\\name`}
	if runtime.GOOS == "linux" {
		// APFS rejects invalid UTF-8 names; Linux filesystems can retain them.
		names = append(names, string([]byte{'b', 0xff}))
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(root, name), []byte("unmanaged"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	positionID := uuid.New()
	nodes, err := planFirstPublicationNamespace(context.Background(), root, positionID, []publication.NamespaceCandidate{{RelativePath: "Track.ogg", NodeKind: "file", PositionID: positionID}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].RelativePath != "Track.ogg" {
		t.Fatalf("unrelated nonportable siblings changed target: %#v", nodes)
	}
}
