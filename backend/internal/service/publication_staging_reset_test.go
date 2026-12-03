//go:build darwin || linux || windows

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestRetiredPublicationStagingRemovesOnlyRecordedDirectory(t *testing.T) {
	t.Parallel()
	staging := testPublicationStaging(t)
	ctx := t.Context()
	receipts := publicationStagingReceipts{}
	reserve := func() *publicationStagingCandidate {
		t.Helper()
		work, err := staging.reserve(ctx, receipts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = work.dir.Close()
			if work.lease != nil {
				_ = work.lease.Close()
			}
		})
		if err := os.WriteFile(filepath.Join(work.absolute, "candidate.m4a"), []byte("private"), 0o600); err != nil {
			t.Fatal(err)
		}
		return work
	}
	retired, unrelated := reserve(), reserve()
	closeWriter := func(work *publicationStagingCandidate) {
		t.Helper()
		if err := errors.Join(work.dir.Close(), work.lease.Close()); err != nil {
			t.Fatal(err)
		}
		work.lease = nil
	}
	closeWriter(unrelated)
	evidence := persistence.RetiredPublicationStaging{
		OldRoot: filepath.Dir(filepath.Dir(staging.absolute)),
		Directories: []persistence.RetiredPublicationStagingDirectory{{
			DirectoryName:     retired.name,
			OutputIdentity:    persistence.PublicationDirectoryIdentity(staging.rootIdentity),
			DirectoryIdentity: persistence.PublicationDirectoryIdentity(retired.identity),
		}},
	}
	published := filepath.Join(evidence.OldRoot, "published.m4a")
	if err := os.WriteFile(published, []byte("public"), 0o600); err != nil {
		t.Fatal(err)
	}
	if done, err := sweepRetiredPublicationStagingBatch(ctx, receipts, evidence); err != nil || done {
		t.Fatalf("active retired writer must be left alone: done=%t, err=%v", done, err)
	}
	closeWriter(retired)
	if done, err := sweepRetiredPublicationStagingBatch(ctx, receipts, evidence); err != nil || !done {
		t.Fatalf("sweep recorded former output: done=%t, err=%v", done, err)
	}
	if _, err := os.Stat(retired.absolute); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired directory was not removed: %v", err)
	}
	for _, file := range []string{unrelated.absolute, published} {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("unrelated path %q was removed: %v", file, err)
		}
	}
}
