//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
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
	// Hold the actual destructive callback open and probe the same canonical
	// endpoint lock that a different-position installer with an alias uses.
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
	digest := sha256.Sum256([]byte(old.Epoch.String() + ":canonical:" + old.RelativePath))
	key := int32(binary.BigEndian.Uint32(digest[:]))
	var locked bool
	if err := f.db.NewRaw(`SELECT pg_try_advisory_xact_lock(?, ?)`,
		publicationInstallEndpointLockNamespace, key).Scan(ctx, &locked); err != nil {
		t.Fatalf("probe installer endpoint lock: %v", err)
	}
	if locked {
		t.Fatal("installer could acquire canonical endpoint while removal callback was active")
	}
	installerDone := make(chan error, 1)
	go func() {
		installerDone <- f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return checkPublicationInstallEndpointConflictsTx(ctx, tx, old.Epoch, writer.guard.OperationID,
				publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: old.RelativePath, RelativePath: "Obsolete.flac"})
		})
	}()
	close(unblock)
	resultValue := <-done
	finished = true
	installerErr := <-installerDone
	if !resultValue.acquired || resultValue.err != nil {
		t.Fatalf("deliver after custody release: %+v", resultValue)
	}
	if installerErr != nil {
		t.Fatalf("installer endpoint check after cleanup: %v", installerErr)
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
