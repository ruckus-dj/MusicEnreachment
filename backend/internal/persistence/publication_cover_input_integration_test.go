//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/uptrace/bun"
)

func TestPublicationAttemptCoverInputIsInsertOnlyUntilAttemptRetires(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	input := PublicationAttemptCoverInput{
		OperationID: f.guard.OperationID, PositionID: f.guard.ExpectedPositionID,
		Revision: 1, Mode: "automatic", State: "absent",
	}
	if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, input.PositionID).Scan(ctx, &input.ReleaseID); err != nil {
		t.Fatal(err)
	}
	insert := func(ctx context.Context, tx bun.Tx) error { return insertPublicationAttemptCoverInput(ctx, tx, input) }
	if err := f.db.RunInTx(ctx, nil, insert); err != nil {
		t.Fatal(err)
	}
	input.Revision++
	if err := f.db.RunInTx(ctx, nil, insert); err == nil {
		t.Fatal("second admission replaced the frozen cover input")
	}
	got, err := scanPublicationAttemptCoverInput(ctx, f.db, input.OperationID)
	if err != nil || got.Revision != 1 {
		t.Fatalf("read frozen cover input: revision=%d, err=%v", got.Revision, err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE operation SET state='failed',stage='cancelled',finished_at=now(),safe_error='test settled' WHERE id=?`,
			input.OperationID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, input.OperationID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := scanPublicationAttemptCoverInput(ctx, f.db, input.OperationID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected cover input to retire with the attempt, got %v", err)
	}
}
