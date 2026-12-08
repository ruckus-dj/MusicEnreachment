//go:build darwin || linux || windows

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestRemoveCommittedPublicationStaging(t *testing.T) {
	for _, mode := range []string{"removed", "referenced", "writer active", "identity changed", "witness changed", "unexpected file"} {
		t.Run(mode, func(t *testing.T) {
			staging := testPublicationStaging(t)
			ctx := t.Context()
			receipts := publicationStagingReceipts{}
			work, err := staging.reserve(ctx, receipts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if work.dir != nil {
					_ = work.dir.Close()
				}
				if work.lease != nil {
					_ = work.lease.Close()
				}
			})
			if err := os.WriteFile(filepath.Join(work.absolute, publicationStagingWitness), []byte("candidate"), 0o600); err != nil {
				t.Fatal(err)
			}
			identity, info, _, err := observePublicationCandidate(ctx, work.dir, publicationStagingWitness, false)
			if err != nil {
				t.Fatal(err)
			}
			receipt := persistence.PublicationPreparedCandidate{
				DirectoryName:     work.name,
				OutputIdentity:    persistence.PublicationDirectoryIdentity(staging.rootIdentity),
				DirectoryIdentity: persistence.PublicationDirectoryIdentity(work.identity),
				FileIdentity:      persistence.PublicationDirectoryIdentity(identity),
			}
			if mode != "writer active" {
				if err := work.lease.Close(); err != nil {
					t.Fatal(err)
				}
				work.lease = nil
			}
			if mode == "referenced" {
				receipts[work.name] = true
			}
			if mode == "identity changed" {
				receipt.DirectoryIdentity.FileID = "different"
			}
			if mode == "witness changed" {
				if err := os.Remove(filepath.Join(work.absolute, publicationStagingWitness)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(work.absolute, publicationStagingWitness), []byte("replacement"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "unexpected file" {
				if err := os.WriteFile(filepath.Join(work.absolute, "unrelated"), []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			output := filepath.Dir(filepath.Dir(staging.absolute))
			err = removeCommittedPublicationStaging(ctx, receipts, output, receipt, info)
			if mode == "removed" {
				if err != nil {
					t.Fatal(err)
				}
				// Windows removes the directory only after its last handle closes.
				closeErr := work.dir.Close()
				work.dir = nil
				if closeErr != nil {
					t.Fatal(closeErr)
				}
				if _, err := os.Stat(work.absolute); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("committed directory still exists: %v", err)
				}
			} else if err == nil {
				t.Fatal("expected cleanup to leave protected staging")
			}
			if mode != "removed" {
				if _, err := os.Stat(filepath.Join(work.absolute, publicationStagingWitness)); err != nil {
					t.Fatalf("protected witness was removed: %v", err)
				}
			}
			if mode == "unexpected file" {
				if _, err := os.Stat(filepath.Join(work.absolute, "unrelated")); err != nil {
					t.Fatalf("unrelated file was removed: %v", err)
				}
			}
		})
	}
}
