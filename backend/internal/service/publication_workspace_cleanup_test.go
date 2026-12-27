package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestRegisteredPublicationWorkspaceCleanupReplaysInterruption(t *testing.T) {
	t.Parallel()
	pending := persistence.PublicationWorkspaceCleanupPhasePending
	payload := persistence.PublicationWorkspaceCleanupPhasePayloadUnlink
	marker := persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink
	for _, tt := range []struct {
		step             string
		phase            persistence.PublicationWorkspaceCleanupPhase
		dir, writer, mp4 bool
	}{
		{"before_payload_intent", pending, true, true, true},
		{"after_payload_intent", payload, true, true, true},
		{"after_payload_unlink", payload, true, true, false},
		{"sync_payload_unlink", payload, true, true, false},
		{"before_marker_intent", payload, true, true, false},
		{"after_marker_intent", marker, true, true, false},
		{"after_marker_unlink", marker, true, false, false},
		{"sync_marker_unlink", marker, true, false, false},
		{"after_rmdir", marker, false, false, false},
		{"sync_rmdir", marker, false, false, false},
		{"before_retire", marker, false, false, false},
	} {
		t.Run(tt.step, func(t *testing.T) {
			t.Parallel()
			journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspaceOrdinary, true)
			interrupted := errors.New("injected local filesystem path")
			journal.afterStep = func(step string) error {
				if step == tt.step {
					return interrupted
				}
				return nil
			}
			opener := workspaceCleanupFaultOpener{OutputOpener: sourcefs.NewOutputOpener(), journal: journal}
			err := journal.run(opener)
			if !errors.Is(err, interrupted) || strings.Contains(err.Error(), interrupted.Error()) {
				t.Fatalf("interruption was not returned as a safe error: %v", err)
			}
			if journal.retired || journal.row.Phase != tt.phase {
				t.Fatalf("after interruption: retired=%t, phase=%s; want phase=%s", journal.retired, journal.row.Phase, tt.phase)
			}
			assertWorkspaceCleanupName(t, journal.dir, tt.dir)
			assertWorkspaceCleanupName(t, journal.mark, tt.writer)
			assertWorkspaceCleanupName(t, journal.payload, tt.mp4)

			journal.afterStep = nil
			if err := journal.run(opener); err != nil {
				t.Fatal(err)
			}
			if !journal.retired {
				t.Fatal("registration was not retired on replay")
			}
			assertWorkspaceCleanupName(t, journal.dir, false)
			assertWorkspaceCleanupName(t, filepath.Dir(journal.dir), true)
		})
	}
}

func TestRegisteredPublicationWorkspaceCleanupPreservesAmbiguousContents(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, reason string
		edit         func(*testing.T, *workspaceCleanupTestJournal)
	}{
		{"unknown file", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			writeWorkspaceCleanupFile(t, filepath.Join(j.dir, "unregistered"), "unknown")
		}},
		{"unknown directory", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			if err := os.Mkdir(filepath.Join(j.dir, "unregistered"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing checkpoint", "unconfirmed", func(_ *testing.T, j *workspaceCleanupTestJournal) {
			j.row.Bootstrap.Marker = nil
		}},
		{"changed marker", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			writeWorkspaceCleanupFile(t, j.mark, "replacement marker")
		}},
		{"substituted marker with same stamp", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			replaceWorkspaceCleanupVersion(t, j.mark, uuid.NewString(), *j.row.Bootstrap.Marker)
		}},
		{"changed payload stamp", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			writeWorkspaceCleanupFile(t, j.payload, "replacement payload")
		}},
		{"changed payload with same stamp", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			replaceWorkspaceCleanupVersion(t, j.payload, "WXYZ", j.row.Payload.Stamp)
		}},
		{"payload link", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			target := filepath.Join(j.row.Workspace.RootPath, "outside-workspace")
			writeWorkspaceCleanupFile(t, target, "abcd")
			removeWorkspaceCleanupName(t, j.payload)
			if err := os.Symlink(target, j.payload); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspaceOrdinary, true)
			tt.edit(t, journal)
			err := journal.run(sourcefs.NewOutputOpener())
			if err == nil || publicationWorkspaceCleanupReason(err) != tt.reason || journal.retired ||
				journal.row.Phase != persistence.PublicationWorkspaceCleanupPhasePending {
				t.Fatalf("cleanup did not preserve the registration as %s: %v", tt.reason, err)
			}
			assertWorkspaceCleanupName(t, journal.mark, true)
			assertWorkspaceCleanupName(t, journal.payload, true)
		})
	}
}

func TestRegisteredPublicationWorkspaceCleanupBoundsDirectoryEnumeration(t *testing.T) {
	t.Parallel()
	journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspaceOrdinary, true)
	for i := range 128 {
		writeWorkspaceCleanupFile(t, filepath.Join(journal.dir, fmt.Sprintf("unknown-%03d", i)), "unknown")
	}
	var limits []int
	opener := workspaceCleanupFaultOpener{OutputOpener: sourcefs.NewOutputOpener(), journal: journal, limits: &limits}
	err := journal.run(opener)
	if err == nil || publicationWorkspaceCleanupReason(err) != "unknown_contents" || journal.retired ||
		journal.row.Phase != persistence.PublicationWorkspaceCleanupPhasePending {
		t.Fatalf("wanted the ambiguous workspace preserved: %v", err)
	}
	if len(limits) != 1 || limits[0] != 3 {
		t.Fatalf("read limits = %v; want one read of at most three entries", limits)
	}
	assertWorkspaceCleanupName(t, journal.mark, true)
	assertWorkspaceCleanupName(t, journal.payload, true)
	assertWorkspaceCleanupName(t, filepath.Join(journal.dir, "unknown-127"), true)
}

func TestRegisteredPublicationWorkspaceCleanupRechecksAfterIntent(t *testing.T) {
	// A concurrent fork can retain the writer until exec after our Close.
	journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspaceOrdinary, true)
	journal.afterStep = func(step string) error {
		if step == "after_payload_intent" {
			mtime := journal.row.Payload.Stamp.MTime
			writeWorkspaceCleanupFile(t, journal.payload, "WXYZ")
			return os.Chtimes(journal.payload, mtime, mtime)
		}
		return nil
	}
	for pass := 1; pass <= 2; pass++ {
		err := journal.run(sourcefs.NewOutputOpener())
		if reason := publicationWorkspaceCleanupReason(err); err == nil || reason != "unknown_contents" {
			t.Errorf("pass %d: want unknown_contents, got %q (%v)", pass, reason, err)
		}
		if journal.retired {
			t.Errorf("pass %d: workspace unexpectedly retired", pass)
		}
		if journal.row.Phase != persistence.PublicationWorkspaceCleanupPhasePayloadUnlink {
			t.Errorf("pass %d: want PayloadUnlink, got %v", pass, journal.row.Phase)
		}
		if _, err := os.Lstat(journal.mark); err != nil {
			t.Errorf("pass %d: marker not preserved: %v", pass, err)
		}
		if contents, err := os.ReadFile(journal.payload); err != nil || string(contents) != "WXYZ" {
			t.Errorf("pass %d: want payload WXYZ, got %q (%v)", pass, contents, err)
		}
	}
}

func TestRegisteredPublicationWorkspaceCleanupAbsentRequiresVerifiedNamespace(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, reason string
		edit         func(*testing.T, *workspaceCleanupTestJournal)
	}{
		{"missing root", "root_unavailable", func(_ *testing.T, j *workspaceCleanupTestJournal) {
			j.row.Workspace.RootPath = filepath.Join(j.row.Workspace.RootPath, "absent")
		}},
		{"missing relative parent", "root_unavailable", func(_ *testing.T, j *workspaceCleanupTestJournal) {
			j.row.Workspace.RelativePath = path.Join("absent", path.Base(j.row.Workspace.RelativePath))
		}},
		{"linked relative parent", "root_unavailable", func(t *testing.T, j *workspaceCleanupTestJournal) {
			link := filepath.Join(j.row.Workspace.RootPath, "linked")
			if err := os.Symlink(filepath.Dir(j.dir), link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			j.row.Workspace.RelativePath = path.Join("linked", path.Base(j.row.Workspace.RelativePath))
		}},
		{"empty without marker intent", "unconfirmed", func(t *testing.T, j *workspaceCleanupTestJournal) {
			removeWorkspaceCleanupName(t, j.mark)
		}},
		{"nonempty without marker after intent", "unknown_contents", func(t *testing.T, j *workspaceCleanupTestJournal) {
			removeWorkspaceCleanupName(t, j.mark)
			j.row.Phase = persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink
			writeWorkspaceCleanupFile(t, filepath.Join(j.dir, "unexpected"), "not owned")
		}},
		{"workspace absent under verified parent", "", func(t *testing.T, j *workspaceCleanupTestJournal) {
			removeWorkspaceCleanupName(t, j.mark)
			removeWorkspaceCleanupName(t, j.dir)
			j.row.Bootstrap = persistence.PublicationWorkspaceBootstrap{}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspaceOrdinary, false)
			tt.edit(t, journal)
			err := journal.run(sourcefs.NewOutputOpener())
			if tt.reason == "" {
				if err != nil || !journal.retired {
					t.Fatalf("confirmed absence did not retire the workspace: %v", err)
				}
			} else if err == nil || publicationWorkspaceCleanupReason(err) != tt.reason || journal.retired {
				t.Fatalf("wanted preserved workspace (%s), got: %v", tt.reason, err)
			}
		})
	}
}

func TestRegisteredPublicationWorkspaceCleanupLeavesInstalledOutputAlone(t *testing.T) {
	t.Parallel()
	journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspaceOrdinary, true)
	public := filepath.Join(filepath.Dir(journal.dir), filepath.Base(journal.payload))
	if err := os.Rename(journal.payload, public); err != nil {
		t.Fatal(err)
	}
	if err := journal.run(sourcefs.NewOutputOpener()); err != nil || !journal.retired {
		t.Fatalf("settled workspace not retired: %v", err)
	}
	assertWorkspaceCleanupName(t, journal.dir, false)
	if contents, err := os.ReadFile(public); err != nil || string(contents) != "abcd" {
		t.Fatalf("installed file not preserved: %q, %v", contents, err)
	}
}

func TestRegisteredPublicationWorkspaceCleanupPreparedLeases(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, held, reason string
	}{
		{"missing quota is not recreated", "", "unconfirmed"},
		{"busy quota", publicationStagingQuotaLock, "busy"},
		{"busy writer", publicationStagingWriterLock, "busy"},
		{"idle leases", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			journal := newWorkspaceCleanupJournal(t, persistence.PublicationWorkspacePrepared, true)
			quotaPath := filepath.Join(filepath.Dir(journal.dir), publicationStagingQuotaLock)
			if tt.reason != "unconfirmed" {
				writeWorkspaceCleanupFile(t, quotaPath, "")
			}
			if tt.held != "" {
				leasePath := journal.mark
				if tt.held == publicationStagingQuotaLock {
					leasePath = quotaPath
				}
				lease, acquired, err := tools.TryPublicationStagingLeasePath(leasePath)
				if err != nil || !acquired {
					t.Fatalf("hold lease for fixture: acquired=%t, err=%v", acquired, err)
				}
				t.Cleanup(func() {
					if err := lease.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			var leases []string
			opener := workspaceCleanupFaultOpener{OutputOpener: sourcefs.NewOutputOpener(), journal: journal, leases: &leases}
			err := journal.run(opener)
			want := publicationStagingQuotaLock + "," + publicationStagingWriterLock
			if tt.held == publicationStagingQuotaLock || tt.reason == "unconfirmed" {
				want = publicationStagingQuotaLock
			}
			if strings.Join(leases, ",") != want {
				t.Fatalf("leased %v; want %s", leases, want)
			}
			if tt.reason == "" {
				if err != nil || !journal.retired {
					t.Fatalf("idle workspace was not retired: %v", err)
				}
				assertWorkspaceCleanupName(t, journal.dir, false)
			} else {
				if err == nil || publicationWorkspaceCleanupReason(err) != tt.reason || journal.retired {
					t.Fatalf("wanted preserved workspace (%s), got: %v", tt.reason, err)
				}
				assertWorkspaceCleanupName(t, journal.mark, true)
				assertWorkspaceCleanupName(t, journal.payload, true)
			}
			assertWorkspaceCleanupName(t, quotaPath, tt.reason != "unconfirmed")
		})
	}
}

type workspaceCleanupTestJournal struct {
	t                  *testing.T
	row                persistence.PublicationWorkspaceCleanupRow
	dir, mark, payload string
	afterStep          func(string) error
	retired            bool
}

func newWorkspaceCleanupJournal(t *testing.T, kind persistence.PublicationWorkspaceKind, payload bool) *workspaceCleanupTestJournal {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	rel := path.Join("album", simplePublicationStagingPrefix+id.String())
	if kind == persistence.PublicationWorkspacePrepared {
		rel = path.Join(publicationStagingTechnicalDir, publicationStagingDir, id.String())
	}
	dir := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := &workspaceCleanupTestJournal{
		t: t,
		row: persistence.PublicationWorkspaceCleanupRow{
			Workspace: persistence.PublicationWorkspace{RootPath: root, RelativePath: rel, ID: id},
			Kind:      kind,
			Phase:     persistence.PublicationWorkspaceCleanupPhasePending,
		},
		dir:     dir,
		mark:    filepath.Join(dir, publicationStagingWriterLock),
		payload: filepath.Join(dir, "candidate.m4a"),
	}
	markerContents := ""
	if kind == persistence.PublicationWorkspaceOrdinary {
		markerContents = id.String()
	}
	markerStamp := writeWorkspaceCleanupFile(t, j.mark, markerContents)
	j.row.Bootstrap = persistence.PublicationWorkspaceBootstrap{DirectoryCreated: true, Marker: &markerStamp}
	if payload {
		stamp := writeWorkspaceCleanupFile(t, j.payload, "abcd")
		digest := sha256.Sum256([]byte("abcd"))
		j.row.Payload = &persistence.PublicationWorkspaceCleanupPayload{
			FileName: filepath.Base(j.payload), Stamp: stamp, SHA256: hex.EncodeToString(digest[:]),
		}
	}
	return j
}

func (j *workspaceCleanupTestJournal) run(opener sourcefs.OutputOpener) error {
	return cleanRegisteredPublicationWorkspace(j.t.Context(), j.row, j, opener)
}

func (j *workspaceCleanupTestJournal) Advance(_ context.Context, from, to persistence.PublicationWorkspaceCleanupPhase) error {
	if j.row.Phase != from {
		j.t.Fatalf("journal compare-and-swap from %s; current phase is %s", from, j.row.Phase)
	}
	intent := "marker"
	if to == persistence.PublicationWorkspaceCleanupPhasePayloadUnlink {
		intent = "payload"
	}
	if err := j.step("before_" + intent + "_intent"); err != nil {
		return err
	}
	j.row.Phase = to
	return j.step("after_" + intent + "_intent")
}

func (j *workspaceCleanupTestJournal) Retire(context.Context) error {
	assertWorkspaceCleanupName(j.t, j.dir, false)
	if err := j.step("before_retire"); err != nil {
		return err
	}
	j.retired = true
	return nil
}

func (j *workspaceCleanupTestJournal) step(step string) error {
	if j.afterStep != nil {
		return j.afterStep(step)
	}
	return nil
}

type workspaceCleanupFaultOpener struct {
	sourcefs.OutputOpener
	journal *workspaceCleanupTestJournal
	leases  *[]string
	limits  *[]int
}

func (opener workspaceCleanupFaultOpener) OpenRoot(ctx context.Context, root string) (sourcefs.OutputDirectory, error) {
	dir, err := opener.OutputOpener.OpenRoot(ctx, root)
	if err != nil {
		return nil, err
	}
	return opener.wrap(dir, filepath.Base(root)), nil
}

func (opener workspaceCleanupFaultOpener) wrap(dir sourcefs.OutputDirectory, name string) workspaceCleanupFaultDir {
	return workspaceCleanupFaultDir{
		OutputDirectory: dir,
		OutputMutation:  dir.(sourcefs.OutputMutation),
		opener:          opener,
		name:            name,
	}
}

type workspaceCleanupFaultDir struct {
	sourcefs.OutputDirectory
	sourcefs.OutputMutation
	opener workspaceCleanupFaultOpener
	name   string
}

func (dir workspaceCleanupFaultDir) ReadDirLimit(ctx context.Context, limit int) ([]sourcefs.Entry, error) {
	if dir.opener.limits != nil {
		*dir.opener.limits = append(*dir.opener.limits, limit)
	}
	return dir.OutputDirectory.(sourcefs.OutputDirectoryLimitedReader).ReadDirLimit(ctx, limit)
}

func (dir workspaceCleanupFaultDir) OpenExistingDir(ctx context.Context, name string) (sourcefs.OutputDirectory, error) {
	child, err := openExistingPublicationStagingDir(ctx, dir.OutputDirectory, name)
	if err != nil {
		return nil, err
	}
	return dir.opener.wrap(child, name), nil
}

func (dir workspaceCleanupFaultDir) TryOpenExistingLease(ctx context.Context, name string) (sourcefs.RegularFile, error) {
	if dir.opener.leases != nil {
		*dir.opener.leases = append(*dir.opener.leases, name)
	}
	return tools.TryExistingPublicationStagingLease(ctx, dir.OutputDirectory, name)
}

func (dir workspaceCleanupFaultDir) RemoveOwnedRegular(ctx context.Context, name string, expected fs.FileInfo) error {
	j := dir.opener.journal
	step, phase := "after_payload_unlink", persistence.PublicationWorkspaceCleanupPhasePayloadUnlink
	if name == publicationStagingWriterLock {
		step, phase = "after_marker_unlink", persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink
	}
	if j.row.Phase != phase {
		j.t.Fatalf("%s before durable intent", step)
	}
	err := dir.OutputDirectory.(sourcefs.OutputCleanup).RemoveOwnedRegular(ctx, name, expected)
	if err != nil {
		return err
	}
	return j.step(step)
}

func (dir workspaceCleanupFaultDir) RemoveEmptyChildDir(ctx context.Context, name string) error {
	if err := dir.OutputDirectory.(sourcefs.OutputCleanup).RemoveEmptyChildDir(ctx, name); err != nil {
		return err
	}
	return dir.opener.journal.step("after_rmdir")
}

func (dir workspaceCleanupFaultDir) SyncDirectory(ctx context.Context) error {
	err := dir.OutputDirectory.(sourcefs.OutputDirectorySync).SyncDirectory(ctx)
	if err != nil && !errors.Is(err, sourcefs.ErrUnsupported) {
		return err
	}
	j := dir.opener.journal
	if dir.name != filepath.Base(j.dir) {
		return j.step("sync_rmdir")
	}
	if j.row.Phase == persistence.PublicationWorkspaceCleanupPhasePayloadUnlink {
		return j.step("sync_payload_unlink")
	}
	return j.step("sync_marker_unlink")
}

func writeWorkspaceCleanupFile(t *testing.T, name, contents string) fileversion.Stamp {
	t.Helper()
	if err := os.WriteFile(name, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok := fileversion.Observe(info)
	if !ok {
		t.Fatalf("missing file version for %s", name)
	}
	return stamp
}

func replaceWorkspaceCleanupVersion(t *testing.T, name, contents string, stamp fileversion.Stamp) {
	t.Helper()
	writeWorkspaceCleanupFile(t, name, contents)
	if err := os.Chtimes(name, stamp.MTime, stamp.MTime); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil || !stamp.Matches(info) {
		t.Fatalf("fixture no longer has the registered stamp: %v", err)
	}
}

func removeWorkspaceCleanupName(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
}

func assertWorkspaceCleanupName(t *testing.T, name string, exists bool) {
	t.Helper()
	_, err := os.Lstat(name)
	if (exists && err != nil) || (!exists && !errors.Is(err, fs.ErrNotExist)) {
		t.Fatalf("wanted %s existence=%t; lstat: %v", name, exists, err)
	}
}
