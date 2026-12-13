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
	table := "publication_ordinary_install_permit"
	want := ErrOrdinaryPublicationInstallPending
	if prepared {
		table, want = "publication_prepared_install_permit", ErrPreparedPublicationInstallPending
		const insert = `INSERT INTO publication_prepared_install_permit
			(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,
			river_attempt,claim_uuid,boot_uuid,delivery_token,native_authorized,candidate_receipt,result_receipt,install_scope)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,true,'{}','{}',?::jsonb)`
		if _, err := db.ExecContext(ctx, insert, append(params, string(mustPublicationJSON(scope)))...); err != nil {
			t.Fatal(err)
		}
	} else {
		const insert = `INSERT INTO publication_ordinary_install_permit
			(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
			claim_uuid,boot_uuid,delivery_token,relative_path,predecessor_position_id,predecessor_relative_path,receipt,install_scope)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?, '{}',?::jsonb)`
		var predecessorPosition *uuid.UUID
		var predecessorPath *string
		if scope.Predecessor != nil {
			predecessorPosition, predecessorPath = &scope.Predecessor.PositionID, &scope.Predecessor.RelativePath
		}
		if _, err := db.ExecContext(ctx, insert, append(params, scope.Target.RelativePath,
			predecessorPosition, predecessorPath, string(mustPublicationJSON(scope)))...); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE token=?`, token); err != nil {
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
	old := ObsoletePublicationOutputCleanupAdmission{
		Epoch: f.guard.Epoch, PositionID: f.guard.ExpectedPositionID, Generation: uuid.New(),
		RelativePath: "obsolete.flac", NativePath: filepath.Join(t.TempDir(), "obsolete.flac"),
		NamespaceClaimID: uuid.New(), FileSize: 10, ModifiedAt: time.Now().UTC(),
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO publication_namespace_claim
		(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
		VALUES (?,?,decode(repeat('ac',32),'hex'),?,?,'file',?)`, old.NamespaceClaimID, old.Epoch,
		old.RelativePath, old.RelativePath, old.PositionID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewInsert().Model(&PublicationNamespaceReservation{
		NamespaceClaimID: old.NamespaceClaimID, PositionID: old.PositionID, Generation: old.Generation,
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var op *Operation
	admit := func() error {
		return f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			op, err = repository.AdmitObsoletePublicationOutputCleanupTx(ctx, tx, old, obsoleteCleanupTestInserter{},
				func(id uuid.UUID) river.JobArgs { return ObsoletePublicationOutputCleanupJobArgs{OperationID: id} }, nil)
			return err
		})
	}
	// A different position and spelling meet only on the canonical endpoint.
	release, want := seedDestructiveConsumerPermit(t, f.db, writer.guard, true, publicationInstallScope{
		Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: old.RelativePath, RelativePath: "Obsolete.flac"},
	})
	if err := admit(); op != nil || !errors.Is(err, want) {
		t.Fatalf("admit against prepared custody: op=%+v err=%v", op, err)
	}
	release()
	if err := admit(); err != nil || op == nil || op.RiverJobID == nil {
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
