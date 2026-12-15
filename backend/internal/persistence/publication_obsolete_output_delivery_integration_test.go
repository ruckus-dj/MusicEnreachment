//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

type obsoleteCleanupTestInserter struct{ failAfterInsert bool }

func (i obsoleteCleanupTestInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT INTO river_job(kind,args,state,attempt) VALUES ($1,$2::jsonb,'available',0) RETURNING id`, args.Kind(), `{"operation_id":"`+args.(ObsoletePublicationOutputCleanupJobArgs).OperationID.String()+`"}`).Scan(&id)
	if err != nil {
		return nil, err
	}
	if i.failAfterInsert {
		return nil, errors.New("injected enqueue failure")
	}
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: id}}, nil
}

func TestObsoleteOutputCleanupRequiresExactUnprotectedDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	ctx := t.Context()
	repository := NewSetupManagerRepository(f.db)
	old := seedObsoleteOutputForInstallCustody(t, f)
	op, err := admitObsoleteOutputForInstallCustody(ctx, repository, old)
	if err != nil || op == nil || op.RiverJobID == nil {
		t.Fatalf("admit cleanup: op=%+v err=%v", op, err)
	}

	unexpectedRemove := func(context.Context, ObsoletePublicationOutputCleanup) error {
		t.Error("stale or protected cleanup invoked native removal")
		return nil
	}
	for _, tt := range []struct {
		name    string
		attempt int
		jobID   int64
	}{
		{"wrong attempt", op.Attempt + 1, *op.RiverJobID},
		{"wrong job", op.Attempt, *op.RiverJobID + 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, op.ID, tt.attempt, tt.jobID, unexpectedRemove); acquired || err != nil {
				t.Fatalf("stale delivery: acquired=%t err=%v", acquired, err)
			}
		})
	}

	consumer := &PublicationNamespaceReservation{
		NamespaceClaimID: old.NamespaceClaimID, PositionID: old.PositionID, Generation: uuid.New(),
	}
	if _, err := f.db.NewInsert().Model(consumer).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, op.ID, op.Attempt, *op.RiverJobID, unexpectedRemove); acquired || err != nil {
		t.Fatalf("protected delivery: acquired=%t err=%v", acquired, err)
	}
	if current, err := repository.GetOperation(ctx, op.ID); err != nil || current == nil || current.State != "queued" || current.StartedAt != nil {
		t.Fatalf("protected cleanup changed operation: op=%+v err=%v", current, err)
	}
	if authority, err := repository.ReadObsoletePublicationOutputCleanup(ctx, op.ID); err != nil || authority == nil || authority.State != "queued" {
		t.Fatalf("protected cleanup lost authority: authority=%+v err=%v", authority, err)
	}
	assertPublicationInstallEndpointCount(t, f.db, op.ID, 0)
	if _, err := f.db.NewDelete().Model(consumer).WherePK().Exec(ctx); err != nil {
		t.Fatal(err)
	}

	acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, op.ID, op.Attempt, *op.RiverJobID,
		func(_ context.Context, authority ObsoletePublicationOutputCleanup) error {
			if authority.State != "running" || authority.Generation != old.Generation || authority.NamespaceClaimID != old.NamespaceClaimID {
				t.Errorf("incorrect removal authority: %+v", authority)
			}
			return ErrRegisteredOutputChanged
		})
	if !acquired || !errors.Is(err, ErrRegisteredOutputChanged) {
		t.Fatalf("callback failure: acquired=%t err=%v", acquired, err)
	}
	if current, err := repository.GetOperation(ctx, op.ID); err != nil || current == nil || current.State != "failed" || current.FinishedAt == nil {
		t.Fatalf("wrong failed operation: op=%+v err=%v", current, err)
	}
	if authority, err := repository.ReadObsoletePublicationOutputCleanup(ctx, op.ID); err != nil || authority == nil ||
		authority.State != "failed" || authority.Generation != old.Generation || authority.SafeError == nil {
		t.Fatalf("callback failure lost authority: authority=%+v err=%v", authority, err)
	}
	// The retained authority has foreign keys to both the reservation and
	// the claim: restoring only the authority row cannot satisfy this check.
	assertPublicationInstallEndpointCount(t, f.db, op.ID, 0)
	if acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, op.ID, op.Attempt, *op.RiverJobID, unexpectedRemove); acquired || err != nil {
		t.Fatalf("terminal redelivery: acquired=%t err=%v", acquired, err)
	}
}
