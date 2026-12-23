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
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (staging *publicationStaging) reserve(ctx context.Context, store publicationStagingStore, name string) (*publicationStagingCandidate, error) {
	return staging.reservePrepared(ctx, store, func() (publicationWorkspaceRegistration, error) {
		return publicationWorkspaceRegistration{workspace: persistence.PublicationWorkspace{RelativePath: name}}, nil
	})
}

func TestPreparedStagingQuotaCloseFailureRollsBackSuccessfulBootstrap(t *testing.T) {
	t.Parallel()
	output, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := openSimpleStagingTestRoot(t, output)
	ctx := t.Context()
	staging, err := openPublicationStaging(ctx, root, output, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := staging.close(); err != nil {
			t.Error(err)
		}
	})
	quotaPath := filepath.Join(staging.absolute, publicationStagingQuotaLock)
	lock, acquired, err := tools.TryPublicationStagingLeasePath(quotaPath)
	if err != nil || !acquired {
		t.Fatalf("acquire quota: %v / %v", acquired, err)
	}
	closeFailure := errors.New("injected quota close failure")
	quota := &failingPublicationQuotaClose{File: lock, err: closeFailure}
	name := uuid.NewString()
	work, err := staging.reserveWithQuota(ctx, publicationStagingReceipts{}, func() (publicationWorkspaceRegistration, error) {
		return publicationWorkspaceRegistration{workspace: persistence.PublicationWorkspace{RelativePath: name}}, nil
	}, quota)
	if work != nil || !errors.Is(err, closeFailure) || quota.closes != 1 {
		t.Fatalf("reservation = %v, %v; quota close calls = %d", work, err, quota.closes)
	}
	if _, err := os.Lstat(filepath.Join(staging.absolute, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quota close failure left allocated workspace: %v", err)
	}
	lock, acquired, err = tools.TryPublicationStagingLeasePath(quotaPath)
	if err != nil || !acquired {
		t.Fatalf("quota unavailable after failed reservation: %v / %v", acquired, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

type failingPublicationQuotaClose struct {
	*os.File
	err    error
	closes int
}

func (quota *failingPublicationQuotaClose) Close() error {
	quota.closes++
	return errors.Join(quota.File.Close(), quota.err)
}

type publicationStagingReceipts map[string]bool

func (receipts publicationStagingReceipts) PublicationPreparedDirectories(context.Context) (map[string]bool, error) {
	return receipts, nil
}

func TestPublicationStagingPreservesWritersAndReceipts(t *testing.T) {
	// An unrelated fork can briefly retain the writer lock across Close.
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
	// Test capacity without unrelated forks transiently inheriting .quota.
	for _, name := range []string{"count of ready files", "reserved bytes of writers"} {
		t.Run(name, func(t *testing.T) {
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
