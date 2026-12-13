//go:build darwin || linux || windows

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

type publicationStagingReceipts map[string]bool

func (receipts publicationStagingReceipts) HasPublicationPreparedCandidate(_ context.Context, name string) (bool, error) {
	return receipts[name], nil
}

func TestPublicationStagingPreservesWritersAndReceipts(t *testing.T) {
	t.Parallel()
	staging := testPublicationStaging(t)
	receipts := publicationStagingReceipts{}
	ctx := t.Context()
	work, err := staging.reserve(ctx, receipts, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = work.dir.Close()
		if work.lease != nil {
			_ = work.lease.Close()
		}
	})
	candidate := filepath.Join(work.absolute, "candidate.m4a")
	if err := os.WriteFile(candidate, []byte("uncommitted"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertSweep := func(wantCount int, wantBytes int64) {
		t.Helper()
		count, bytes, err := staging.sweep(ctx, receipts)
		if err != nil || count != wantCount || bytes != wantBytes {
			t.Fatalf("sweep: count=%d, bytes=%d, err=%v; want %d/%d", count, bytes, err, wantCount, wantBytes)
		}
	}
	assertSweep(1, publicationStagingReservation)
	if err := work.dir.Close(); err != nil {
		t.Fatal(err)
	}
	if err := work.lease.Close(); err != nil {
		t.Fatal(err)
	}
	work.lease = nil
	receipts[work.name] = true
	assertSweep(1, publicationStagingFinalBytes)
	if _, err := os.Stat(candidate); err != nil {
		t.Fatalf("candidate with a durable receipt was removed: %v", err)
	}
	delete(receipts, work.name)
	assertSweep(1, publicationStagingReservation)
	if bytes, err := os.ReadFile(candidate); err != nil || string(bytes) != "uncommitted" {
		t.Fatalf("scan removed or changed a file with no cleanup authority: %q, %v", bytes, err)
	}
}

func TestPublicationStagingSnoozesAtCapacity(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"count of ready files", "reserved bytes of writers"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			staging := testPublicationStaging(t)
			ctx := t.Context()
			receipts := publicationStagingReceipts{}
			maximum := publicationStagingMaxDirs
			if name == "reserved bytes of writers" {
				maximum = publicationStagingByteBudget / publicationStagingReservation
			}
			for i := 0; i < maximum; i++ {
				work, err := staging.reserve(ctx, receipts, uuid.NewString())
				if err != nil {
					t.Fatalf("reserve %d: %v", i, err)
				}
				if err := work.dir.Close(); err != nil {
					t.Fatal(err)
				}
				if name == "count of ready files" {
					receipts[work.name] = true
					if err := work.lease.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Cleanup(func() { _ = work.lease.Close() })
				}
			}
			work, err := staging.reserve(ctx, receipts, uuid.NewString())
			var snooze *river.JobSnoozeError
			if work != nil || !errors.As(err, &snooze) {
				t.Fatalf("reservation beyond capacity = %v, %v; want a snooze without reserving", work, err)
			}
		})
	}
}

func testPublicationStaging(t *testing.T) *publicationStaging {
	t.Helper()
	output, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := sourcefs.NewOutputOpener().OpenRoot(t.Context(), output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	staging, err := openPublicationStaging(t.Context(), root, output, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = staging.close() })
	return staging
}
