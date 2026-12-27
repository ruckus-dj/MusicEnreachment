//go:build darwin || linux || windows

package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestRetiredPublicationStagingRemovesOnlyRecordedDirectory(t *testing.T) {
	// A concurrent fork can retain the writer until exec after our Close.
	staging := testPublicationStaging(t)
	ctx := t.Context()
	receipts := publicationStagingReceipts{}
	reserve := func() *publicationStagingCandidate {
		t.Helper()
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
	evidence := retiredStagingEvidence(t, retired)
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

func TestRetiredPublicationStagingPreservesAmbiguousPaths(t *testing.T) {
	// A concurrent fork can retain either lease until exec after our Close.
	const unrelatedLease = "unrelated lease contents"
	for _, test := range []struct {
		name   string
		change func(*testing.T, *persistence.RetiredPublicationStaging, *publicationStagingCandidate)
	}{
		{"missing mtime", func(_ *testing.T, batch *persistence.RetiredPublicationStaging, _ *publicationStagingCandidate) {
			batch.Directories[0].MTime = nil
		}},
		{"changed mtime", func(_ *testing.T, batch *persistence.RetiredPublicationStaging, _ *publicationStagingCandidate) {
			diff := *batch.Directories[0].MTime - 1
			batch.Directories[0].MTime = &diff
		}},
		{"changed size", func(_ *testing.T, batch *persistence.RetiredPublicationStaging, _ *publicationStagingCandidate) {
			diff := *batch.Directories[0].SizeBytes + 1
			batch.Directories[0].SizeBytes = &diff
		}},
		{"unrelated nested path", func(t *testing.T, _ *persistence.RetiredPublicationStaging, work *publicationStagingCandidate) {
			if err := os.Mkdir(filepath.Join(work.absolute, "unrelated"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{unrelatedLease, func(t *testing.T, _ *persistence.RetiredPublicationStaging, work *publicationStagingCandidate) {
			if err := os.WriteFile(filepath.Join(work.absolute, publicationStagingWriterLock), []byte("unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"different output root", func(_ *testing.T, batch *persistence.RetiredPublicationStaging, _ *publicationStagingCandidate) {
			batch.Directories[0].OutputPath = filepath.Join(batch.OldRoot, "wrong-output")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			staging := testPublicationStaging(t)
			receipts := publicationStagingReceipts{}
			work, err := staging.reserve(t.Context(), receipts, uuid.NewString())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := work.dir.Close(); err != nil {
					t.Errorf("close candidate directory: %v", err)
				}
			})
			if err := work.lease.Close(); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(work.absolute, "candidate.m4a")
			if err := os.WriteFile(file, []byte("private"), 0o600); err != nil {
				t.Fatal(err)
			}
			evidence := retiredStagingEvidence(t, work)
			test.change(t, &evidence, work)
			sweep := func(phase string) error {
				t.Helper()
				done, sweepErr := sweepRetiredPublicationStagingBatch(t.Context(), receipts, evidence)
				if data, err := os.ReadFile(file); err != nil || string(data) != "private" {
					t.Errorf("%s: ambiguous file changed: contents=%q, err=%v", phase, data, err)
				}
				if test.name == unrelatedLease {
					marker := filepath.Join(work.absolute, publicationStagingWriterLock)
					if data, err := os.ReadFile(marker); err != nil || string(data) != "unrelated" {
						t.Errorf("%s: writer marker changed: contents=%q, err=%v", phase, data, err)
					}
				}
				if done {
					t.Errorf("%s: ambiguous path reported as finished", phase)
				}
				return sweepErr
			}
			if test.name != unrelatedLease {
				if err := sweep("unlocked"); err == nil {
					t.Error("ambiguous path must be reported")
				}
				return
			}

			sweepWhileHeld := func(dir sourcefs.OutputDirectory, name string) {
				t.Helper()
				lease, err := tools.TryExistingPublicationStagingLease(t.Context(), dir, name)
				if err != nil || lease == nil {
					t.Fatalf("acquire %s: %v", name, err)
				}
				if err := sweep(name + " held"); err != nil {
					t.Errorf("%s held: want nil error, got %v", name, err)
				}
				if err := lease.Close(); err != nil {
					t.Fatalf("close %s: %v", name, err)
				}
			}
			sweepWhileHeld(staging.dir, publicationStagingQuotaLock)
			sweepWhileHeld(work.dir, publicationStagingWriterLock)

			want := fmt.Sprintf("preserving retired publication staging directory %q: unexpected contents in publication writer lease marker", work.name)
			if err := sweep("unlocked"); err == nil || err.Error() != want {
				t.Errorf("unlocked: want %q, got %v", want, err)
			}
		})
	}
}

func retiredStagingEvidence(t *testing.T, work *publicationStagingCandidate) persistence.RetiredPublicationStaging {
	t.Helper()
	const fileName = "candidate.m4a"
	root := filepath.Dir(filepath.Dir(work.staging.absolute))
	info, err := os.Stat(filepath.Join(work.absolute, fileName))
	if err != nil {
		t.Fatal(err)
	}
	mtime, size := info.ModTime().UnixMicro(), info.Size()
	return persistence.RetiredPublicationStaging{
		OldRoot: root,
		Directories: []persistence.RetiredPublicationStagingDirectory{{
			OutputPath: root, DirectoryName: work.name, FileName: fileName, MTime: &mtime, SizeBytes: &size,
		}},
	}
}
