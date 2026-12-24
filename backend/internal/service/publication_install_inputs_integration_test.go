//go:build integration

package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type beforePreparedPermit struct {
	change func()
}

func (b *beforePreparedPermit) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if b.change != nil && strings.Contains(event.Query, "INSERT INTO publication_prepared_install_permit") {
		change := b.change
		b.change = nil
		change()
	}
	return ctx
}

func (*beforePreparedPermit) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestPreparedInstallRejectsEditDuringPermitAdmissionPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"cover", "format", "source"} {
		t.Run(field, func(t *testing.T) {
			runT11FirstPublication(t, func(f *t11FirstPublication) {
				ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
				defer cancel()
				executor := f.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
				f.startPreparation(t)
				if err := executor.ExecutePublicationPreparationDelivery(ctx, f.operationID, f.riverJobID, 1); err != nil {
					t.Fatal(err)
				}
				barrier := &beforePreparedPermit{change: func() {
					switch field {
					case "cover":
						library := persistence.NewLibraryRepository(f.db)
						cover, err := library.ReadReleaseCover(ctx, f.releaseID)
						if err != nil {
							t.Fatal(err)
						}
						id := uuid.New()
						draft, err := library.SetPendingReleaseCover(ctx, f.releaseID, cover.Revision, id, releaseCoverPNG(t), "image/png")
						if err != nil {
							t.Fatal(err)
						}
						if _, err := library.ApplyPendingReleaseCover(ctx, f.releaseID, draft.Revision, id); err != nil {
							t.Fatal(err)
						}
					case "format":
						if _, err := f.db.ExecContext(ctx, `UPDATE app_setting SET setting_value=CASE WHEN setting_value='source' THEN 'flac' ELSE 'source' END WHERE setting_name='publication_format'`); err != nil {
							t.Fatal(err)
						}
					case "source":
						if _, err := f.db.ExecContext(ctx, `UPDATE track_source SET selected=false WHERE track_id=? AND selected`, f.trackID); err != nil {
							t.Fatal(err)
						}
					}
				}}
				manager := persistence.NewSetupManagerRepository(f.db.WithQueryHook(barrier))
				executor.repository = &interceptPreparedNativeRepository{manager, func(context.Context, func(context.Context) error) error {
					t.Fatal("stale plan received native authority")
					return nil
				}}
				job := f.startInstall(t, 1)
				err := executor.ExecutePublicationDelivery(ctx, f.operationID, job, 1)
				if barrier.change != nil || err == nil {
					t.Fatalf("permit write reached=%v, delivery error=%v", barrier.change == nil, err)
				}
				f.assertNoCurrent(t)
				assertPreparedInstallEndpointCount(t, f, 0)
				var pending bool
				if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=?)`, f.operationID).Scan(ctx, &pending); err != nil || pending {
					t.Fatalf("permit survived rollback: pending=%v error=%v", pending, err)
				}
			})
		})
	}
}

func TestPreparedInstallPreservesNewInputsPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"before permit", "after permit", "after rename"} {
		t.Run(step, func(t *testing.T) {
			runT11FirstPublication(t, func(f *t11FirstPublication) {
				ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
				defer cancel()
				runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
				executor := f.newExecutor(publication.NewCoordinator(), runner, uuid.New())
				f.startPreparation(t)
				if err := executor.ExecutePublicationPreparationDelivery(ctx, f.operationID, f.riverJobID, 1); err != nil {
					t.Fatal(err)
				}
				attempt := f.readAttempt(t)
				encoded := runner.encodeCalls()
				want, err := os.ReadFile(f.candidatePath(t, attempt))
				if err != nil || len(want) == 0 {
					t.Fatalf("read candidate: %d bytes, %v", len(want), err)
				}
				library := persistence.NewLibraryRepository(f.db)
				coverID := uuid.New()
				picture := releaseCoverPNG(t)
				change := func() error {
					// Before admission a binding change alone must not replace
					// the selected audio. After admission also select new art.
					if step != "before permit" {
						cover, err := library.ReadReleaseCover(ctx, f.releaseID)
						if err != nil {
							return err
						}
						pending, err := library.SetPendingReleaseCover(ctx, f.releaseID, cover.Revision, coverID, picture, "image/png")
						if err != nil {
							return err
						}
						if _, err := library.ApplyPendingReleaseCover(ctx, f.releaseID, pending.Revision, coverID); err != nil {
							return err
						}
					}
					return f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						return f.manager.RequestPublicationReconciliationWith(ctx, tx, f.epoch, []uuid.UUID{f.positionID}, []string{"binding_change"})
					})
				}
				if step == "before permit" {
					if err := change(); err != nil {
						t.Fatal(err)
					}
				}
				calls := 0
				executor.repository = &interceptPreparedNativeRepository{f.manager, func(ctx context.Context, install func(context.Context) error) error {
					calls++
					if step == "after permit" {
						if err := change(); err != nil {
							return err
						}
					}
					if err := install(ctx); err != nil {
						return err
					}
					if step == "after rename" {
						return change()
					}
					return nil
				}}
				job := f.startInstall(t, 1)
				for range 2 {
					if err := executor.ExecutePublicationDelivery(ctx, f.operationID, job, 1); err != nil {
						t.Fatal(err)
					}
				}
				f.assertCurrent(t, attempt)
				assertPreparedInstallEndpointCount(t, f, 0)
				got, err := os.ReadFile(filepath.Join(f.output, filepath.FromSlash(f.target)))
				if err != nil || !bytes.Equal(got, want) || calls != 1 || encoded != runner.encodeCalls() {
					t.Fatalf("installed bytes=%d err=%v installs=%d encodes=%d (was %d)", len(got), err, calls, runner.encodeCalls(), encoded)
				}
				var pending bool
				if err := f.db.NewRaw(`SELECT EXISTS (
					SELECT 1 FROM publication_reconciliation_request r
					JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
					WHERE r.output_epoch=? AND r.position_id=? AND d.scope='binding_change'
					AND d.generation=r.requested_generation AND d.generation>r.reconciled_generation
				)`, f.epoch, f.positionID).Scan(ctx, &pending); err != nil || !pending {
					t.Fatalf("new binding demand pending=%t err=%v", pending, err)
				}
				if step != "before permit" {
					cover, err := library.ReadReleaseCover(ctx, f.releaseID)
					if err != nil || cover.SelectedGeneration == nil || *cover.SelectedGeneration != coverID {
						t.Fatalf("new cover selection lost: %v", err)
					}
				}
			})
		})
	}
}
