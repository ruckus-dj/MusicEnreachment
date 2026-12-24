package service

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestObserveCatalogAudioSourceAndPublication(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) (int64, time.Time) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size(), info.ModTime()
	}
	sourceSize, sourceMtime := write("source", "source data")
	write("published", "published")
	changedSize, changedMtime := write("changed", "different")
	if err := os.Mkdir(filepath.Join(root, "directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "published"), filepath.Join(root, "link")); err != nil {
		t.Logf("symlink fixture unavailable: %v", err)
	}

	id := uuid.New()
	other := uuid.New()
	publishedOnly := uuid.New()
	candidates := []persistence.LibraryCatalogAudioCandidate{
		{PositionID: id, RootPath: root, RelativePath: "source", Kind: "source", SizeBytes: sourceSize, MTime: sourceMtime},
		{PositionID: id, RootPath: root, RelativePath: "source", Kind: "source", SizeBytes: sourceSize, MTime: sourceMtime}, // duplicate
		{PositionID: uuid.New(), RootPath: root, RelativePath: "absent", Kind: "source"},
		{PositionID: publishedOnly, RootPath: root, RelativePath: "published", Kind: "publication"},
		{PositionID: uuid.New(), RootPath: root, RelativePath: "absent", Kind: "publication"},
		{PositionID: uuid.New(), RootPath: root, RelativePath: "source", Kind: "source", SizeBytes: sourceSize + 1, MTime: sourceMtime},
		{PositionID: uuid.New(), RootPath: root, RelativePath: "source", Kind: "source", SizeBytes: sourceSize, MTime: sourceMtime.Add(time.Microsecond)},
		{PositionID: uuid.New(), RootPath: root, RelativePath: "directory", Kind: "publication"},
		{PositionID: uuid.New(), RootPath: root, RelativePath: "link", Kind: "publication"},
		{PositionID: other, RootPath: root, RelativePath: "changed", Kind: "source", SizeBytes: changedSize - 1, MTime: changedMtime},
		{PositionID: other, RootPath: root, RelativePath: "published", Kind: "publication"},
	}
	got, _, err := observeCatalogAudioAvailability(context.Background(), sourcefs.NewOpener(), candidates, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]bool{id: true, other: true, publishedOnly: true}
	if len(got) != len(want) {
		t.Fatalf("available IDs = %v", got)
	}
	for _, value := range got {
		if !want[value] {
			t.Errorf("unexpected available ID %s", value)
		}
	}
}

func TestObserveCatalogAudioAvailabilityCountsConfirmedSourceVariants(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) (int64, time.Time) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size(), info.ModTime()
	}
	primarySize, primaryMtime := write("primary", "primary")
	secondarySize, secondaryMtime := write("secondary", "secondary")
	write("published", "published")

	positionID, publishedPositionID, missingPositionID := uuid.New(), uuid.New(), uuid.New()
	primaryVariant, secondaryVariant, publishedVariant, missingVariant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	candidates := []persistence.LibraryCatalogAudioCandidate{
		{PositionID: positionID, VariantID: &primaryVariant, RootPath: root, RelativePath: "primary", Kind: "source", SizeBytes: primarySize, MTime: primaryMtime},
		{PositionID: positionID, VariantID: &primaryVariant, RootPath: root, RelativePath: "primary", Kind: "source", SizeBytes: primarySize, MTime: primaryMtime},
		{PositionID: positionID, VariantID: &secondaryVariant, RootPath: root, RelativePath: "secondary", Kind: "source", SizeBytes: secondarySize, MTime: secondaryMtime},
		{PositionID: positionID, VariantID: &missingVariant, RootPath: root, RelativePath: "absent", Kind: "source"},
		// A publication makes the position available first. The linked source
		// variant must still be confirmed and counted.
		{PositionID: publishedPositionID, RootPath: root, RelativePath: "published", Kind: "publication"},
		{PositionID: publishedPositionID, VariantID: &publishedVariant, RootPath: root, RelativePath: "primary", Kind: "source", SizeBytes: primarySize, MTime: primaryMtime},
		{PositionID: missingPositionID, VariantID: &missingVariant, RootPath: root, RelativePath: "absent", Kind: "source"},
	}
	ids, variants, err := observeCatalogAudioAvailability(context.Background(), sourcefs.NewOpener(), candidates, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || !containsPositionID(ids, positionID) || !containsPositionID(ids, publishedPositionID) {
		t.Fatalf("available IDs = %v", ids)
	}
	if len(variants[positionID]) != 2 || !variants[positionID][primaryVariant] || !variants[positionID][secondaryVariant] {
		t.Fatalf("position source variants = %v", variants[positionID])
	}
	if len(variants[publishedPositionID]) != 1 || !variants[publishedPositionID][publishedVariant] {
		t.Fatalf("publication source variants = %v", variants[publishedPositionID])
	}
	if len(variants[missingPositionID]) != 0 {
		t.Fatalf("missing position source variants = %v", variants[missingPositionID])
	}
}

func containsPositionID(ids []uuid.UUID, want uuid.UUID) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func TestObserveCatalogAudioUsesInventoryMtimePrecision(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "audio")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	requested := time.Date(2026, time.January, 2, 3, 4, 5, 123456789, time.UTC)
	if err := os.Chtimes(path, requested, requested); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime().UTC().Truncate(time.Microsecond)
	positionID := uuid.New()
	observe := func(size int64, stamp time.Time) []uuid.UUID {
		t.Helper()
		ids, _, err := observeCatalogAudioAvailability(context.Background(), sourcefs.NewOpener(), []persistence.LibraryCatalogAudioCandidate{{
			PositionID: positionID, RootPath: root, RelativePath: "audio", Kind: "source", SizeBytes: size, MTime: stamp,
		}}, false)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := observe(info.Size(), mtime); len(got) != 1 || got[0] != positionID {
		t.Fatalf("inventory-normalized mtime unavailable: %v (native mtime %s)", got, info.ModTime())
	}
	if got := observe(info.Size()+1, mtime); len(got) != 0 {
		t.Fatalf("wrong size considered available: %v", got)
	}
	if got := observe(info.Size(), mtime.Add(time.Microsecond)); len(got) != 0 {
		t.Fatalf("wrong whole-microsecond mtime considered available: %v", got)
	}
	if got := observe(info.Size(), time.Time{}); len(got) != 0 {
		t.Fatalf("missing source mtime considered available: %v", got)
	}
}

func TestObserveCatalogAudioCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := observeCatalogAudioAvailability(ctx, sourcefs.NewOpener(), nil, false)
	if err != context.Canceled {
		t.Fatalf("error = %v, want context canceled", err)
	}
}
