//go:build darwin || linux || windows

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// Metadata refresh uses this same pinned-handle copy before preparing its
// candidate. These tests cover the copy boundary, not the database workflow.
func TestMetadataRefreshFrozenCurrentCopy(t *testing.T) {
	for _, scenario := range []string{"exact", "substituted bytes", "existing destination", "missing witness", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			current := filepath.Join(dir, "current.flac")
			original := []byte("frozen current audio")
			if err := os.WriteFile(current, original, 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(current)
			if err != nil {
				t.Fatal(err)
			}
			size, mtime := info.Size(), info.ModTime().UnixMicro()
			hash := sha256.Sum256(original)
			ownership := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(hash[:])}
			if scenario == "substituted bytes" {
				if err := os.WriteFile(current, bytes.Repeat([]byte("X"), len(original)), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(current, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			file, err := root.(sourcefs.OutputMutation).OpenExistingRegular(ctx, "current.flac")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			destination := filepath.Join(dir, "private.flac")
			if scenario == "existing destination" {
				if err := os.WriteFile(destination, []byte("do not overwrite"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "missing witness" {
				ownership.SHA256 = ""
			}
			if scenario == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err = copyFrozenAudioUpgradeInspection(ctx, file, ownership, destination)
			if scenario == "exact" {
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(destination)
				if err != nil || !bytes.Equal(got, original) {
					t.Fatalf("private copy differs from CURRENT: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid current copy was accepted")
			}
			if scenario == "existing destination" {
				got, readErr := os.ReadFile(destination)
				if readErr != nil || string(got) != "do not overwrite" {
					t.Fatalf("existing destination changed: %q, %v", got, readErr)
				}
			} else if _, statErr := os.Stat(destination); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("failed copy left a private candidate: %v", statErr)
			}
		})
	}
}
