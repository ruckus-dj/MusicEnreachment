//go:build darwin || linux || windows

package service

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPublicationWorkspaceAllocation(t *testing.T) {
	t.Parallel()
	for _, kind := range []persistence.PublicationWorkspaceKind{persistence.PublicationWorkspaceOrdinary, persistence.PublicationWorkspacePrepared} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			for _, scenario := range []string{"registered", "database rejects", "different root", "wrong kind path", "different ID", "collision", "directory checkpoint fails", "marker checkpoint fails"} {
				t.Run(scenario, func(t *testing.T) {
					t.Parallel()
					output, err := filepath.EvalSymlinks(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					root := openSimpleStagingTestRoot(t, output)
					ctx := t.Context()
					guard := persistence.PublicationDeliveryGuard{OperationID: uuid.New(), ClaimUUID: uuid.New()}
					id := uuid.New()
					ordinary := path.Join("Album", simplePublicationStagingPrefix+id.String())
					prepared := path.Join(publicationStagingTechnicalDir, publicationStagingDir, id.String())
					relative, other := ordinary, prepared
					if kind == persistence.PublicationWorkspacePrepared {
						relative, other = prepared, ordinary
					}
					dir := filepath.Join(output, filepath.FromSlash(relative))
					if scenario == "collision" {
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(dir, "unrelated"), []byte("keep"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					calls, directories, markers := 0, 0, 0
					workspace := persistence.PublicationWorkspace{ID: id, RootPath: output, RelativePath: relative}
					checkpointErr := errors.New("checkpoint failure")
					repository := &scriptedPublicationExecutorRepository{
						registerWorkspace: func(_ context.Context, gotGuard persistence.PublicationDeliveryGuard, gotKind persistence.PublicationWorkspaceKind, gotRoot string) (persistence.PublicationWorkspace, error) {
							calls++
							if gotGuard != guard || gotKind != kind || gotRoot != output {
								t.Fatalf("register guard, kind, root = %+v, %q, %q", gotGuard, gotKind, gotRoot)
							}
							if scenario != "collision" {
								requireUnallocatedPublicationWorkspace(t, output, kind)
							}
							if kind == persistence.PublicationWorkspacePrepared {
								quotaPath := filepath.Join(output, publicationStagingTechnicalDir, publicationStagingDir, publicationStagingQuotaLock)
								quota, acquired, err := tools.TryPublicationStagingLeasePath(quotaPath)
								if acquired {
									err = errors.Join(err, quota.Close())
								}
								if err != nil || acquired {
									t.Fatalf("register called without holding quota: acquired=%t, err=%v", acquired, err)
								}
							}
							workspace := workspace
							switch scenario {
							case "database rejects":
								return workspace, persistence.ErrPublicationAdmissionConflict
							case "different root":
								workspace.RootPath = filepath.Join(output, "other")
							case "wrong kind path":
								workspace.RelativePath = other
							case "different ID":
								workspace.ID = uuid.New()
							}
							return workspace, nil
						},
						confirmWorkspaceDirectory: func(_ context.Context, gotGuard persistence.PublicationDeliveryGuard, gotKind persistence.PublicationWorkspaceKind, gotWorkspace persistence.PublicationWorkspace) error {
							directories++
							if calls != 1 || gotGuard != guard || gotKind != kind || gotWorkspace != workspace {
								t.Fatalf("directory checkpoint used different registration: %+v", gotWorkspace)
							}
							entries, err := os.ReadDir(dir)
							if err != nil || len(entries) != 0 {
								t.Fatalf("directory checkpoint did not precede marker creation: %v, %v", entries, err)
							}
							if scenario == "directory checkpoint fails" {
								return checkpointErr
							}
							return nil
						},
						confirmWorkspaceMarker: func(_ context.Context, gotGuard persistence.PublicationDeliveryGuard, gotKind persistence.PublicationWorkspaceKind, gotWorkspace persistence.PublicationWorkspace, stamp fileversion.Stamp) error {
							markers++
							if directories != 1 || gotGuard != guard || gotKind != kind || gotWorkspace != workspace {
								t.Fatalf("marker checkpoint used different registration: %+v", gotWorkspace)
							}
							info, err := os.Stat(filepath.Join(dir, publicationStagingWriterLock))
							if err != nil || !stamp.Valid() || !stamp.Matches(info) {
								t.Fatalf("marker checkpoint did not measure marker: %v, %v", stamp, err)
							}
							if scenario == "marker checkpoint fails" {
								return checkpointErr
							}
							return nil
						},
					}
					executor := &PublicationExecutor{repository: repository}
					if kind == persistence.PublicationWorkspaceOrdinary {
						nodes := []persistence.PublicationNamespaceNode{{RelativePath: "Album", NodeKind: "dir", DirectoryScope: "album"}}
						work, allocErr := executor.allocateSimplePublicationStaging(ctx, guard, root, output, "Album/Track.flac", nodes)
						err = allocErr
						if work != nil {
							t.Cleanup(func() {
								if err := work.close(); err != nil {
									t.Error(err)
								}
							})
						}
					} else {
						work, allocErr := executor.allocatePreparedPublicationStaging(ctx, guard, publicationStagingReceipts{}, root, output)
						err = allocErr
						if work != nil {
							t.Cleanup(func() {
								if err := errors.Join(work.lease.Close(), work.dir.Close(), work.staging.close()); err != nil {
									t.Error(err)
								}
							})
						}
					}
					if calls != 1 {
						t.Fatalf("registration calls = %d, want 1", calls)
					}
					switch scenario {
					case "registered":
						if err != nil || directories != 1 || markers != 1 {
							t.Fatalf("allocation: %v; checkpoints: %d / %d", err, directories, markers)
						}
						if _, err := os.Stat(filepath.Join(dir, publicationStagingWriterLock)); err != nil {
							t.Fatalf("writer marker not created at registered path: %v", err)
						}
					case "collision":
						if !errors.Is(err, os.ErrExist) || directories != 0 || markers != 0 {
							t.Fatalf("allocation error = %v, want collision", err)
						}
						entries, err := os.ReadDir(dir)
						if err != nil || len(entries) != 1 || entries[0].Name() != "unrelated" {
							t.Fatalf("colliding directory changed: %v, %v", entries, err)
						}
						data, err := os.ReadFile(filepath.Join(dir, "unrelated"))
						if err != nil || string(data) != "keep" {
							t.Fatalf("colliding file changed: %q, %v", data, err)
						}
					case "directory checkpoint fails", "marker checkpoint fails":
						wantMarkers := 0
						if scenario == "marker checkpoint fails" {
							wantMarkers = 1
						}
						if !errors.Is(err, checkpointErr) || directories != 1 || markers != wantMarkers {
							t.Fatalf("allocation: %v; checkpoints: %d / %d", err, directories, markers)
						}
						if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("failed allocation left private workspace: %v", err)
						}
					default:
						if err == nil || scenario == "database rejects" && !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
							t.Fatalf("allocation unexpectedly handled registration failure: %v", err)
						}
						if directories != 0 || markers != 0 {
							t.Fatalf("invalid registration got checkpoints: %d / %d", directories, markers)
						}
						requireUnallocatedPublicationWorkspace(t, output, kind)
					}
				})
			}
		})
	}
}

func requireUnallocatedPublicationWorkspace(t *testing.T, root string, kind persistence.PublicationWorkspaceKind) {
	t.Helper()
	if kind == persistence.PublicationWorkspacePrepared {
		// Prepared work needs the shared quota infrastructure before registration,
		// but must not have a private workspace yet.
		for _, name := range []string{publicationStagingTechnicalDir, publicationStagingDir, publicationStagingQuotaLock} {
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 1 || entries[0].Name() != name || entries[0].IsDir() != (name != publicationStagingQuotaLock) {
				t.Fatalf("unallocated staging path %q contains %v, %v; want only %q", root, entries, err, name)
			}
			root = filepath.Join(root, name)
		}
		return
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("output root changed without valid registration: %v, %v", entries, err)
	}
}
