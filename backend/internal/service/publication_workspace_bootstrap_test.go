//go:build darwin || linux || windows

package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPublicationWorkspaceBootstrapRollsBackOnlyOwnedEntries(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		residue     string
		wantCleanup bool
	}{
		{name: "mkdir failed after creation"},
		{name: "mkdir failed without handle", residue: "."},
		{name: "ambiguous mkdir with handle", residue: "."},
		{name: "directory replaced by regular file", residue: ".", wantCleanup: true},
		{name: "marker creation refused"},
		{name: "marker creation failed after creation"},
		{name: "ambiguous marker create", residue: publicationStagingWriterLock, wantCleanup: true},
		{name: "foreign marker collision", residue: publicationStagingWriterLock, wantCleanup: true},
		{name: "marker write failed"},
		{name: "marker short write"},
		{name: "marker sync failed", wantCleanup: true},
		{name: "marker close failed"},
		{name: "lease open failed"},
		{name: "writer lease busy", residue: publicationStagingWriterLock},
		{name: "marker replaced", residue: publicationStagingWriterLock},
		{name: "marker mtime changed", residue: publicationStagingWriterLock},
		{name: "marker replaced by link", residue: publicationStagingWriterLock},
		{name: "unexpected child", residue: "foreign", wantCleanup: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			output, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := openSimpleStagingTestRoot(t, output)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			boot := publicationWorkspaceBootstrap{parent: root, verifyParent: root.Verify, name: "private"}
			workspace := filepath.Join(output, boot.name)
			marker := filepath.Join(workspace, publicationStagingWriterLock)
			link := filepath.Join(output, "foreign-link")
			if tt.name == "marker replaced by link" {
				if err := os.Symlink(filepath.Join(output, "unrelated"), link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			// Cancellation and an independent close failure must neither hide
			// the initiating cause nor authorize a broader cleanup.
			failure := &os.PathError{Op: "bootstrap", Path: workspace, Err: fs.ErrPermission}
			closeFailure := errors.New("injected close failure")
			var want error = failure
			switch tt.name {
			case "marker short write":
				want = io.ErrShortWrite
			case "marker close failed":
				want = closeFailure
			case "foreign marker collision":
				want = fs.ErrExist
			case "marker replaced", "marker mtime changed":
				want = sourcefs.ErrRegisteredArtifactChanged
			case "marker replaced by link":
				want = sourcefs.ErrLink
			case "writer lease busy":
				want = errSimplePublicationStagingBusy
			}
			creator := publicationWorkspaceCreator{
				directory: func(ctx context.Context, parent sourcefs.OutputDirectory, name string) (sourcefs.OutputDirectory, sourcefs.CreationOutcome, error) {
					dir, outcome, err := sourcefs.CreateOwnedDirectory(ctx, parent, name)
					if err != nil {
						t.Fatal(err)
					}
					switch tt.name {
					case "mkdir failed after creation":
						cancel()
						return dir, outcome, failure
					case "mkdir failed without handle":
						if err := dir.Close(); err != nil {
							t.Fatal(err)
						}
						return nil, outcome, failure
					case "ambiguous mkdir with handle":
						return dir, sourcefs.CreationUnknown, failure
					case "directory replaced by regular file":
						if err := os.Rename(workspace, filepath.Join(output, "moved")); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(workspace, []byte("foreign"), 0o600); err != nil {
							t.Fatal(err)
						}
						return dir, outcome, failure
					case "lease open failed":
						return &failingWorkspaceLeaseDirectory{OutputDirectory: dir, OutputMutation: dir.(sourcefs.OutputMutation), OutputCleanup: dir.(sourcefs.OutputCleanup), err: failure}, outcome, nil
					default:
						return dir, outcome, nil
					}
				},
				regular: func(ctx context.Context, dir sourcefs.OutputDirectory, name string) (sourcefs.OutputFile, sourcefs.CreationOutcome, error) {
					if tt.name == "marker creation refused" {
						return nil, sourcefs.CreationNotCreated, failure
					}
					if tt.name == "foreign marker collision" {
						if err := os.WriteFile(marker, []byte("foreign"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					file, outcome, err := sourcefs.CreateOwnedRegular(ctx, dir, name)
					if err != nil {
						return file, outcome, err
					}
					switch tt.name {
					case "marker creation failed after creation":
						cancel()
						return file, outcome, failure
					case "ambiguous marker create":
						if err := file.Close(); err != nil {
							t.Fatal(err)
						}
						return nil, sourcefs.CreationUnknown, failure
					case "marker write failed":
						file = &failingWorkspaceMarker{OutputFile: file, writeErr: failure}
					case "marker short write":
						file = &failingWorkspaceMarker{OutputFile: file}
					case "marker sync failed":
						file = &failingWorkspaceMarker{OutputFile: file, syncErr: failure, closeErr: closeFailure}
					case "marker close failed":
						file = &failingWorkspaceMarker{OutputFile: file, closeErr: closeFailure}
					case "unexpected child":
						if err := os.Mkdir(filepath.Join(workspace, "foreign"), 0o700); err != nil {
							t.Fatal(err)
						}
						return file, outcome, failure
					}
					return file, outcome, nil
				},
			}
			switch tt.name {
			case "marker replaced", "marker mtime changed", "marker replaced by link", "writer lease busy":
				boot.registration.repository = &scriptedPublicationExecutorRepository{
					confirmWorkspaceDirectory: func(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, persistence.PublicationWorkspace) error {
						return nil
					},
					confirmWorkspaceMarker: func(_ context.Context, _ persistence.PublicationDeliveryGuard, _ persistence.PublicationWorkspaceKind, _ persistence.PublicationWorkspace, stamp fileversion.Stamp) error {
						if tt.name == "writer lease busy" {
							lease, err := tools.TryExistingPublicationStagingLease(ctx, boot.dir, publicationStagingWriterLock)
							if err != nil || lease == nil {
								t.Fatalf("acquire competing writer lease: %v", err)
							}
							t.Cleanup(func() {
								if err := lease.Close(); err != nil {
									t.Error(err)
								}
							})
							return nil
						}
						if tt.name == "marker mtime changed" {
							changed := stamp.MTime.Add(time.Minute)
							return os.Chtimes(marker, changed, changed)
						}
						if err := os.Rename(marker, filepath.Join(output, "moved-marker")); err != nil {
							t.Fatal(err)
						}
						if tt.name == "marker replaced by link" {
							return os.Rename(link, marker)
						}
						if err := os.WriteFile(marker, []byte("different-size"), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Chtimes(marker, stamp.MTime, stamp.MTime); err != nil {
							t.Fatal(err)
						}
						return nil
					},
				}
			}
			err = func() (resultErr error) {
				defer boot.rollbackOnError(ctx, &resultErr)
				return boot.create(ctx, "token", creator)
			}()
			primary, cleanup := deliverydiagnostic.SplitCleanup(err)
			if !errors.Is(primary, want) || (cleanup != nil) != tt.wantCleanup {
				t.Fatalf("primary = %v, cleanup = %v; want primary %v, cleanup %t", primary, cleanup, want, tt.wantCleanup)
			}
			if tt.name == "marker creation refused" {
				facts := deliverydiagnostic.FactsOf(primary)
				if facts.Action != deliverydiagnostic.ActionCreateWriterMarker || facts.Role != deliverydiagnostic.RoleWriterMarker ||
					facts.Reason != deliverydiagnostic.ReasonPermissionDenied || facts.NextStep != deliverydiagnostic.NextCheckPermissions {
					t.Fatalf("primary diagnostic = %+v", facts)
				}
			}
			if tt.name == "marker sync failed" && (!errors.Is(cleanup, closeFailure) || errors.Is(primary, closeFailure)) {
				t.Fatalf("injected close error was not correctly classified: primary=%v cleanup=%v", primary, cleanup)
			}
			if tt.residue == "" {
				if _, err := os.Lstat(workspace); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("failed bootstrap left workspace: %v", err)
				}
			} else if _, err := os.Lstat(filepath.Join(workspace, tt.residue)); err != nil {
				t.Fatalf("rollback removed unproven or foreign entry: %v", err)
			}
			if tt.residue == "foreign" {
				if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("rollback failed to remove its own marker: %v", err)
				}
			}
		})
	}
}

type failingWorkspaceLeaseDirectory struct {
	sourcefs.OutputDirectory
	sourcefs.OutputMutation
	sourcefs.OutputCleanup
	err error
}

func (dir *failingWorkspaceLeaseDirectory) TryOpenExistingLease(context.Context, string) (sourcefs.RegularFile, error) {
	return nil, dir.err
}

type failingWorkspaceMarker struct {
	sourcefs.OutputFile
	writeErr, syncErr, closeErr error
}

func (file *failingWorkspaceMarker) Write(ctx context.Context, buf []byte) (int, error) {
	if file.syncErr != nil || file.closeErr != nil {
		return file.OutputFile.Write(ctx, buf)
	}
	n, err := file.OutputFile.Write(ctx, buf[:1])
	return n, errors.Join(err, file.writeErr)
}

func (file *failingWorkspaceMarker) Sync(ctx context.Context) error {
	return errors.Join(file.OutputFile.Sync(ctx), file.syncErr)
}

func (file *failingWorkspaceMarker) Close() error {
	return errors.Join(file.OutputFile.Close(), file.closeErr)
}
