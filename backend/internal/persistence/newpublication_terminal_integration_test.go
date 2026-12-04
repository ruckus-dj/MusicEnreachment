//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestRecoverTerminalPublicationJobPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(f.db)
	assertState := func(want string) {
		t.Helper()
		op, err := repo.GetOperation(ctx, f.guard.OperationID)
		if err != nil || op.State != want {
			t.Fatalf("operation = %+v, %v; want state %s", op, err, want)
		}
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertState("queued")
	var replacement int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,args,state,attempt)
		VALUES ('prepare_publication_assets_v1','{}','running',1) RETURNING id`).Scan(ctx, &replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE operation SET river_job_id=? WHERE id=?`, replacement, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertState("queued")
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, replacement); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	assertState("failed")
	if err := repo.RecoverTerminalPublicationJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverTerminalPublicationsCatchupPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(first.db)
	fixtures := []publicationExecutionFixture{first}
	for i := 0; i < 101; i++ {
		fixtures = append(fixtures, newPublicationExecutionFixtureWithDatabase(t, first.db, uuid.NewString()))
	}
	for _, f := range fixtures {
		if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, f.guard.RiverJobID); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.RecoverTerminalPublications(ctx); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		op, err := repo.GetOperation(ctx, f.guard.OperationID)
		if err != nil || op.State != "failed" {
			t.Fatalf("operation %s = %+v, %v; want failed", f.guard.OperationID, op, err)
		}
	}
}
