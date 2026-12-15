//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// Seed in-flight durable custody without attempting native installation.
func seedDestructiveConsumerPermit(
	t *testing.T, db *bun.DB, guard PublicationDeliveryGuard, prepared bool, scope publicationInstallScope,
) (func(), error) {
	t.Helper()
	ctx := t.Context()
	token := uuid.New()
	params := []any{token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken}
	kind := "ordinary"
	want := ErrOrdinaryPublicationInstallPending
	if prepared {
		kind, want = "prepared", ErrPreparedPublicationInstallPending
	}
	table := "publication_" + kind + "_install_permit"
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		insert := `INSERT INTO publication_ordinary_install_permit
			(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
			claim_uuid,boot_uuid,delivery_token,relative_path,predecessor_position_id,predecessor_relative_path,receipt,install_scope)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?, '{}',?::jsonb)`
		if prepared {
			insert = `INSERT INTO publication_prepared_install_permit
				(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,
				river_attempt,claim_uuid,boot_uuid,delivery_token,native_authorized,candidate_receipt,result_receipt,install_scope)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,true,'{}','{}',?::jsonb)`
		} else {
			var predecessorPosition *uuid.UUID
			var predecessorPath *string
			if scope.Predecessor != nil {
				predecessorPosition, predecessorPath = &scope.Predecessor.PositionID, &scope.Predecessor.RelativePath
			}
			params = append(params, scope.Target.RelativePath, predecessorPosition, predecessorPath)
		}
		if _, err := tx.ExecContext(ctx, insert, append(params, string(mustPublicationJSON(scope)))...); err != nil {
			return err
		}
		return insertPublicationInstallEndpoints(ctx, tx, guard.Epoch, guard.OperationID, kind, scope)
	}); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE token=?`, token); err != nil {
				return err
			}
			return deletePublicationInstallEndpoints(ctx, tx, guard.Epoch, guard.OperationID, kind)
		}); err != nil {
			t.Fatal(err)
		}
	}, want
}

func TestObsoleteOutputCleanupRespectsInstallEndpointCustodyPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	writer := newPublicationExecutionFixtureWithDatabase(t, f.db, "obsolete-output-writer")
	repository := NewSetupManagerRepository(f.db)
	ctx := t.Context()
	old := seedObsoleteOutputForInstallCustody(t, f)
	// A different position and spelling meet only on the canonical endpoint.
	release, want := seedDestructiveConsumerPermit(t, f.db, writer.guard, true, publicationInstallScope{
		Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: old.RelativePath, RelativePath: "Obsolete.flac"},
	})
	if op, err := admitObsoleteOutputForInstallCustody(ctx, repository, old); op != nil || !errors.Is(err, want) {
		t.Fatalf("admit against prepared custody: op=%+v err=%v", op, err)
	}
	release()
	op, err := admitObsoleteOutputForInstallCustody(ctx, repository, old)
	if err != nil || op == nil || op.RiverJobID == nil {
		t.Fatalf("admit after resolution: op=%+v err=%v", op, err)
	}

	for _, prepared := range []bool{false, true} {
		// Independent delivery must also detect custody acquired after admission.
		release, want := seedDestructiveConsumerPermit(t, f.db, writer.guard, prepared, publicationInstallScope{
			Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: "new.flac", RelativePath: "new.flac"},
			Predecessor: &publicationInstallPredecessor{publicationInstallEndpoint: publicationInstallEndpoint{
				PositionID: writer.guard.ExpectedPositionID, CanonicalKey: old.RelativePath, RelativePath: "Obsolete.flac",
			}},
		})
		if acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, op.ID, op.Attempt, *op.RiverJobID,
			func(context.Context, ObsoletePublicationOutputCleanup) error {
				t.Error("cleanup invoked native removal despite in-flight custody")
				return nil
			}); acquired || !errors.Is(err, want) {
			t.Fatalf("deliver against install custody: acquired=%t err=%v", acquired, err)
		}
		if authority, err := repository.ReadObsoletePublicationOutputCleanup(ctx, op.ID); err != nil ||
			authority == nil || authority.State != "queued" || authority.SafeError != nil {
			t.Fatalf("conflict changed cleanup authority: authority=%+v err=%v", authority, err)
		}
		release()
	}
	// Hold the actual destructive callback open and try to reserve the same
	// canonical endpoint as a different-position installer with an alias.
	entered, unblock := make(chan struct{}), make(chan struct{})
	type result struct {
		acquired bool
		err      error
	}
	done := make(chan result, 1)
	go func() {
		acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, op.ID, op.Attempt, *op.RiverJobID,
			func(ctx context.Context, _ ObsoletePublicationOutputCleanup) error {
				close(entered)
				select {
				case <-unblock:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		done <- result{acquired, err}
	}()
	finished := false
	defer func() {
		if !finished {
			close(unblock)
			<-done
		}
	}()
	select {
	case <-entered:
	case result := <-done:
		done <- result
		t.Fatalf("cleanup did not enter callback: %+v", result)
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup did not reach callback")
	}
	scope := publicationInstallScope{Target: publicationInstallEndpoint{
		PositionID: writer.guard.ExpectedPositionID, CanonicalKey: old.RelativePath, RelativePath: "Obsolete.flac",
	}}
	tryInsert := func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
			return err
		}
		return insertPublicationInstallEndpoints(ctx, tx, old.Epoch, writer.guard.OperationID, "ordinary", scope)
	}
	if err := f.db.RunInTx(ctx, nil, tryInsert); deliverydiagnostic.SQLStateOf(err) != "55P03" {
		t.Fatalf("installer should wait for canonical endpoint while removal callback is active: %v", err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
			return err
		}
		_, err := tx.NewInsert().Model(&PublicationNamespaceReservation{
			NamespaceClaimID: old.NamespaceClaimID, PositionID: old.PositionID, Generation: uuid.New(),
		}).Exec(ctx)
		return err
	}); deliverydiagnostic.SQLStateOf(err) != "55P03" {
		t.Fatalf("reservation should wait for claim retirement while removal callback is active: %v", err)
	}
	close(unblock)
	resultValue := <-done
	finished = true
	if !resultValue.acquired || resultValue.err != nil {
		t.Fatalf("deliver after custody release: %+v", resultValue)
	}
	assertPublicationInstallEndpointCount(t, f.db, op.ID, 0)
	if err := f.db.RunInTx(ctx, nil, tryInsert); err != nil {
		t.Fatalf("installer endpoint admission after cleanup: %v", err)
	}
}

type obsoleteCleanupAdmissionTestInserter struct {
	change func(context.Context) error
}

func (i obsoleteCleanupAdmissionTestInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := (obsoleteCleanupTestInserter{}).InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	return result, i.change(ctx)
}

func TestObsoleteOutputCleanupAdmissionCreatesOneAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	repository := NewSetupManagerRepository(f.db)
	ctx := t.Context()
	old := seedObsoleteOutputForInstallCustody(t, f)
	stale := old
	stale.Generation = uuid.New()
	if op, err := admitObsoleteOutputForInstallCustody(ctx, repository, stale); op != nil || !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("admit stale generation: op=%+v err=%v", op, err)
	}

	// A consumer that appears during enqueue must prevent binding the job,
	// rolling back both the operation and the already inserted River delivery.
	other := PublicationNamespaceReservation{
		NamespaceClaimID: old.NamespaceClaimID, PositionID: old.PositionID, Generation: uuid.New(),
	}
	inserter := obsoleteCleanupAdmissionTestInserter{change: func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := f.db.NewInsert().Model(&other).Exec(ctx)
		return err
	}}
	err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := repository.AdmitObsoletePublicationOutputCleanupTx(ctx, tx, old, inserter,
			func(id uuid.UUID) river.JobArgs { return ObsoletePublicationOutputCleanupJobArgs{OperationID: id} }, nil)
		return err
	})
	if !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("admit despite new consumer: %v", err)
	}
	if _, err := f.db.NewDelete().Model(&other).WherePK().Exec(ctx); err != nil {
		t.Fatal(err)
	}

	type admission struct {
		op  *Operation
		err error
	}
	start := make(chan struct{})
	done := make(chan admission, 2)
	for range 2 {
		go func() {
			<-start
			op, err := admitObsoleteOutputForInstallCustody(ctx, repository, old)
			done <- admission{op, err}
		}()
	}
	close(start)
	first, second := <-done, <-done
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || first.op == nil || first.op.RiverJobID == nil ||
		second.op != nil || !errors.Is(second.err, ErrPublicationAdmissionConflict) {
		t.Fatalf("expected one admission and one conflict: first=%+v second=%+v", first, second)
	}
	authority, err := repository.ReadObsoletePublicationOutputCleanup(ctx, first.op.ID)
	if err != nil || authority == nil || authority.NamespaceClaimID != old.NamespaceClaimID ||
		authority.Generation != old.Generation || authority.State != "queued" {
		t.Fatalf("wrong durable authority: authority=%+v err=%v", authority, err)
	}
	var operations, jobs int
	if err := f.db.NewRaw(`SELECT
		(SELECT count(*) FROM operation WHERE kind=?),
		(SELECT count(*) FROM river_job WHERE kind=?)`,
		ObsoletePublicationOutputCleanupOperationKind, ObsoletePublicationOutputCleanupJobKind).Scan(ctx, &operations, &jobs); err != nil {
		t.Fatal(err)
	}
	if operations != 1 || jobs != 1 {
		t.Fatalf("failed admissions left rows: operations=%d jobs=%d", operations, jobs)
	}
}

func TestObsoleteOutputCleanupSettlesParkedInstallCustodyPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		parkedKind  string
		secondOwner bool
		wantBlocked string
	}{
		{name: "only ordinary owner parked", parkedKind: "ordinary", wantBlocked: obsoleteOutputInstallParked},
		{name: "ordinary parked but prepared active", parkedKind: "ordinary", secondOwner: true},
		{name: "prepared parked despite active ordinary", parkedKind: "prepared", secondOwner: true, wantBlocked: obsoleteOutputInstallStuck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPublicationExecutionFixture(t)
			ctx := t.Context()
			repository := NewSetupManagerRepository(f.db)
			repository.SetRiverInserter(obsoleteCleanupTestInserter{})
			old := seedObsoleteOutputForInstallCustody(t, f)
			cleanup, err := admitObsoleteOutputForInstallCustody(ctx, repository, old)
			if err != nil || cleanup == nil || cleanup.RiverJobID == nil {
				t.Fatalf("admit obsolete cleanup: op=%+v err=%v", cleanup, err)
			}
			writer := newPublicationExecutionFixtureWithDatabase(t, f.db, "obsolete-owner")
			release, pending := seedDestructiveConsumerPermit(t, f.db, writer.guard, tt.parkedKind == "prepared", publicationInstallScope{
				Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: old.RelativePath, RelativePath: "Obsolete.flac"},
			})
			if tt.secondOwner {
				other := newPublicationExecutionFixtureWithDatabase(t, f.db, "obsolete-other")
				seedDestructiveConsumerPermit(t, f.db, other.guard, tt.parkedKind != "prepared", publicationInstallScope{
					Target: publicationInstallEndpoint{PositionID: other.guard.ExpectedPositionID, CanonicalKey: "later.flac", RelativePath: old.RelativePath},
				})
			}
			deliver := func() error {
				t.Helper()
				acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, cleanup.ID, cleanup.Attempt, *cleanup.RiverJobID,
					func(context.Context, ObsoletePublicationOutputCleanup) error {
						t.Error("called native removal while installation had custody")
						return nil
					})
				if acquired {
					t.Fatal("cleanup acquired native authority")
				}
				return err
			}
			if err := deliver(); !errors.Is(err, pending) {
				t.Fatalf("active custody should wait: %v", err)
			}
			if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, writer.guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
			// A terminal River row alone does not park the durable owner.
			if err := deliver(); !errors.Is(err, pending) {
				t.Fatalf("owner not yet parked by publication recovery should still wait: %v", err)
			}
			if _, err := f.db.ExecContext(ctx, `UPDATE operation SET state='failed',stage='native_install_recovery_required',
				safe_error='installation interrupted',finished_at=now() WHERE id=?`, writer.guard.OperationID); err != nil {
				t.Fatal(err)
			}
			if tt.wantBlocked == "" {
				if err := deliver(); !errors.Is(err, ErrPreparedPublicationInstallPending) {
					t.Fatalf("active prepared owner should still wait: %v", err)
				}
				persisted, err := repository.GetOperation(ctx, cleanup.ID)
				if err != nil || persisted == nil || persisted.State != "queued" || persisted.SafeError != nil {
					t.Fatalf("waiting cleanup: op=%+v err=%v", persisted, err)
				}
				return
			}
			if err := deliver(); err != nil {
				t.Fatalf("parked custody should settle without snoozing: %v", err)
			}
			persisted, err := repository.GetOperation(ctx, cleanup.ID)
			if err != nil || persisted == nil || persisted.State != "failed" || persisted.FinishedAt == nil ||
				persisted.SafeError == nil || *persisted.SafeError != tt.wantBlocked || persisted.Attempt != cleanup.Attempt ||
				persisted.RiverJobID == nil || *persisted.RiverJobID != *cleanup.RiverJobID {
				t.Fatalf("blocked cleanup should retain its delivery and guidance: op=%+v err=%v", persisted, err)
			}
			authority, err := repository.ReadObsoletePublicationOutputCleanup(ctx, cleanup.ID)
			if err != nil || authority == nil || authority.State != "failed" || authority.Generation != old.Generation ||
				authority.NamespaceClaimID != old.NamespaceClaimID || authority.SafeError == nil || *authority.SafeError != tt.wantBlocked {
				t.Fatalf("blocked cleanup should retain its authority: row=%+v err=%v", authority, err)
			}
			var ownerRetained, jobUnchanged bool
			err = f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_install_endpoint WHERE operation_id=?),
				EXISTS(SELECT 1 FROM river_job WHERE id=? AND state='discarded' AND attempt=?)`,
				writer.guard.OperationID, writer.guard.RiverJobID, writer.guard.RiverAttempt).Scan(ctx, &ownerRetained, &jobUnchanged)
			if err != nil || !ownerRetained || !jobUnchanged {
				t.Fatalf("cleanup disturbed installation recovery: owner retained=%t job unchanged=%t err=%v", ownerRetained, jobUnchanged, err)
			}
			release()
			if err := deliver(); err != nil {
				t.Fatalf("blocked cleanup should ignore redelivery after custody changes: %v", err)
			}
			if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *cleanup.RiverJobID); err != nil {
				t.Fatal(err)
			}
			if restored, err := repository.RestoreMissingMaintenanceDelivery(ctx, cleanup); err != nil || restored {
				t.Fatalf("blocked cleanup cannot be automatically rearmed: restored=%t err=%v", restored, err)
			}
		})
	}
}

func seedObsoleteOutputForInstallCustody(t *testing.T, f publicationExecutionFixture) ObsoletePublicationOutputCleanupAdmission {
	t.Helper()
	old := ObsoletePublicationOutputCleanupAdmission{
		Epoch: f.guard.Epoch, PositionID: f.guard.ExpectedPositionID, Generation: uuid.New(),
		RelativePath: "obsolete.flac", NativePath: filepath.Join(t.TempDir(), "obsolete.flac"),
		NamespaceClaimID: uuid.New(), FileSize: 10, ModifiedAt: time.Now().UTC(),
	}
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO publication_namespace_claim
		(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
		VALUES (?,?,decode(repeat('ac',32),'hex'),?,?,'file',?)`, old.NamespaceClaimID, old.Epoch,
		old.RelativePath, old.RelativePath, old.PositionID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewInsert().Model(&PublicationNamespaceReservation{
		NamespaceClaimID: old.NamespaceClaimID, PositionID: old.PositionID, Generation: old.Generation,
	}).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	return old
}

func admitObsoleteOutputForInstallCustody(
	ctx context.Context, repository *SetupManagerRepository, old ObsoletePublicationOutputCleanupAdmission,
) (*Operation, error) {
	var operation *Operation
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		operation, err = repository.AdmitObsoletePublicationOutputCleanupTx(
			ctx, tx, old, obsoleteCleanupTestInserter{},
			func(id uuid.UUID) river.JobArgs { return ObsoletePublicationOutputCleanupJobArgs{OperationID: id} },
			nil,
		)
		return err
	})
	return operation, err
}
