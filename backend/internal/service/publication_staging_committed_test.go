//go:build darwin || linux || windows

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestSweepCommittedPublication(t *testing.T) {
	for _, mode := range []string{"removed", "referenced", "writer active", "unexpected file"} {
		t.Run(mode, func(t *testing.T) {
			staging := testPublicationStaging(t)
			ctx := t.Context()
			receipts := publicationStagingReceipts{}
			work, err := staging.reserve(ctx, receipts, uuid.NewString())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if work.lease != nil {
					_ = work.lease.Close()
				}
				if work.dir != nil {
					_ = work.dir.Close()
				}
			})
			if mode != "writer active" {
				if err := work.lease.Close(); err != nil {
					t.Fatal(err)
				}
				work.lease = nil
			}
			if mode == "referenced" {
				receipts[work.name] = true
			}
			unrelated := filepath.Join(work.absolute, "unrelated")
			if mode == "unexpected file" {
				if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := work.sweepCommittedPublication(ctx, receipts); (err != nil) != (mode == "unexpected file") {
				t.Fatalf("sweep = %v", err)
			}
			// Windows removes the directory only after its last handle closes.
			closeErr := work.dir.Close()
			work.dir = nil
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			_, err = os.Stat(work.absolute)
			if mode == "removed" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("committed directory still exists: %v", err)
				}
			} else if err != nil {
				t.Fatalf("protected staging was removed: %v", err)
			}
			if mode == "unexpected file" {
				if _, err := os.Stat(unrelated); err != nil {
					t.Fatalf("unrelated file was removed: %v", err)
				}
			}
		})
	}
}
