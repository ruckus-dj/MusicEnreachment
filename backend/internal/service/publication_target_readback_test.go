package service

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPublicationReadbackUsesAuthorizedPathAfterParentReplacement(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "album")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(parent, "track.flac")
	content := []byte("verified")
	if err := os.WriteFile(filename, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	size, mtime := info.Size(), fileversion.NormalizeMTime(info.ModTime()).UnixMicro()
	identity := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(digest[:])}
	relative := "album/track.flac"
	if err := verifyPublicationTargetAtAuthorizedPath(t.Context(), root, relative, identity); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(parent, filepath.Join(root, "detached")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte("foreign!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filename, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	foreign, err := os.Stat(filename)
	if err != nil || !fileversion.Same(info.Size(), info.ModTime(), foreign.Size(), foreign.ModTime()) {
		t.Fatalf("replacement must have the same observed version: %v", err)
	}
	if err := verifyPublicationTargetAtAuthorizedPath(t.Context(), root, relative, identity); err == nil {
		t.Fatal("publication must not settle against bytes in a detached parent")
	}
}
