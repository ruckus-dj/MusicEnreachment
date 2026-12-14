//go:build integration

package persistence

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
)

func TestPublicationWorkspaceBootstrapPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	root := filepath.Join(t.TempDir(), "output")
	if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root); err != nil {
		t.Fatal(err)
	}
	input := publicationInputsFixture(t, "audio")
	input.SourceAuthorityMode = "manual"
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?`,
		string(mustJSON(input)), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}

	stamp := fileversion.Stamp{SizeBytes: 0, MTime: time.Unix(1_700_000_000, 123_456_789)}
	assertCheckpoint := func(t *testing.T, workspace PublicationWorkspace, wantDirectory, wantMarker bool) {
		t.Helper()
		got, found, err := repository.ReadPublicationWorkspaceBootstrap(ctx, workspace)
		if err != nil || !found || got.DirectoryCreated != wantDirectory || (got.Marker != nil) != wantMarker {
			t.Fatalf("read checkpoint = %#v, %t, %v; want directory=%t marker=%t", got, found, err, wantDirectory, wantMarker)
		}
		if wantMarker && (got.Marker.SizeBytes != stamp.SizeBytes || !got.Marker.MTime.Equal(fileversion.NormalizeMTime(stamp.MTime))) {
			t.Fatalf("marker stamp = %#v; want normalized %#v", got.Marker, stamp)
		}
	}
	assertConflict := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("confirmation = %v; want admission conflict", err)
		}
	}

	for _, kind := range []PublicationWorkspaceKind{PublicationWorkspaceOrdinary, PublicationWorkspacePrepared} {
		t.Run(string(kind), func(t *testing.T) {
			workspace, err := repository.RegisterPublicationWorkspace(ctx, f.guard, kind, root)
			if err != nil {
				t.Fatal(err)
			}
			assertCheckpoint(t, workspace, false, false)
			assertConflict(t, repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, kind, workspace, stamp))

			for _, tt := range []struct {
				name string
				edit func(*PublicationDeliveryGuard, *PublicationWorkspaceKind, *PublicationWorkspace)
			}{
				{"missing ID", func(_ *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, w *PublicationWorkspace) {
					w.ID = uuid.New()
				}},
				{"wrong root", func(_ *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, w *PublicationWorkspace) {
					w.RootPath += "-other"
				}},
				{"wrong relative path", func(_ *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, w *PublicationWorkspace) {
					w.RelativePath += "-other"
				}},
				{"wrong kind", func(_ *PublicationDeliveryGuard, k *PublicationWorkspaceKind, _ *PublicationWorkspace) {
					if *k == PublicationWorkspaceOrdinary {
						*k = PublicationWorkspacePrepared
					} else {
						*k = PublicationWorkspaceOrdinary
					}
				}},
				{"wrong boot", func(g *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, _ *PublicationWorkspace) {
					g.BootUUID = uuid.New()
				}},
				{"wrong token", func(g *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, _ *PublicationWorkspace) {
					g.DeliveryToken = uuid.NewString()
				}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					g, k, w := f.guard, kind, workspace
					tt.edit(&g, &k, &w)
					assertConflict(t, repository.ConfirmPublicationWorkspaceDirectory(ctx, g, k, w))
					if w != workspace {
						if _, found, err := repository.ReadPublicationWorkspaceBootstrap(ctx, w); found || err != nil {
							t.Fatalf("read mismatched workspace = found %t, %v; want no match", found, err)
						}
					}
				})
			}
			assertCheckpoint(t, workspace, false, false)
			if err := repository.ConfirmPublicationWorkspaceDirectory(ctx, f.guard, kind, workspace); err != nil {
				t.Fatal(err)
			}
			assertCheckpoint(t, workspace, true, false)
			assertConflict(t, repository.ConfirmPublicationWorkspaceDirectory(ctx, f.guard, kind, workspace))
			assertConflict(t, repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, kind, workspace, fileversion.Stamp{}))
			for _, phase := range []string{"staged", "preparing"} {
				if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET phase=? WHERE operation_id=?`, phase, f.guard.OperationID); err != nil {
					t.Fatal(err)
				}
				if phase == "staged" {
					assertConflict(t, repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, kind, workspace, stamp))
					assertCheckpoint(t, workspace, true, false)
				}
			}
			if err := repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, kind, workspace, stamp); err != nil {
				t.Fatal(err)
			}
			changed := stamp
			changed.SizeBytes++
			assertConflict(t, repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, kind, workspace, changed))
			assertCheckpoint(t, workspace, true, true)
		})
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rootWriter, _ := beginPublicationNamespaceBlocker(t, waitCtx, f.db)
	if _, err := rootWriter.ExecContext(waitCtx, `UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, root+"-other"); err != nil {
		t.Fatal(err)
	}
	workspace, err := repository.RegisterPublicationWorkspace(waitCtx, f.guard, PublicationWorkspaceOrdinary, root)
	if err != nil {
		t.Fatalf("register against the committed root while its writer is open: %v", err)
	}
	if err := rootWriter.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := repository.ConfirmPublicationWorkspaceDirectory(ctx, f.guard, PublicationWorkspaceOrdinary, workspace); err != nil {
		t.Fatal(err)
	}
	blocker, pid := beginPublicationNamespaceBlocker(t, waitCtx, f.db)
	if _, err := blocker.ExecContext(waitCtx, `SELECT id FROM publication_workspace WHERE id=? FOR UPDATE`, workspace.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- repository.ConfirmPublicationWorkspaceMarker(waitCtx, f.guard, PublicationWorkspaceOrdinary, workspace, stamp)
	}()
	waitForPublicationNamespaceBlocker(t, waitCtx, f.db, pid, done)
	if _, err := blocker.ExecContext(waitCtx, `UPDATE river_job SET attempt=2 WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	assertConflict(t, <-done)
	assertCheckpoint(t, workspace, true, false)

	retry := f.guard
	retry.RiverAttempt = 2
	retry.ClaimUUID, retry.BootUUID, retry.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	if outcome, err := repository.ClaimPublicationDelivery(ctx, retry); outcome != PublicationDeliveryInterrupted || err != nil {
		t.Fatalf("retry claim = %q, %v", outcome, err)
	}
	assertConflict(t, repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, PublicationWorkspaceOrdinary, workspace, stamp))
	assertConflict(t, repository.ConfirmPublicationWorkspaceMarker(ctx, retry, PublicationWorkspaceOrdinary, workspace, stamp))
	assertCheckpoint(t, workspace, true, false)
}
