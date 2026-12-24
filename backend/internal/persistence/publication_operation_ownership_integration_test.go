//go:build integration

package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestPublicationOperationReactivationRequiresMatchingOwner(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	tests := []struct {
		name        string
		cleanup     bool
		ownerChange string
		valid       bool
	}{
		{"publication/matching attempt", false, "", true},
		{"publication/missing attempt", false, "missing", false},
		{"publication/wrong intent", false, "intent", false},
		{"publication/wrong epoch", false, "epoch", false},
		{"cleanup/matching item", true, "", true},
		{"cleanup/missing item", true, "missing", false},
		{"cleanup/wrong position", true, "position", false},
		{"cleanup/wrong epoch", true, "epoch", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
			repository := NewSetupManagerRepository(f.db)
			id := f.guard.OperationID
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if tt.cleanup {
				id = uuid.New()
				exec(`INSERT INTO operation(id,kind,state,stage,finished_at,safe_error,input_snapshot)
					VALUES (?,'cleanup_publication_sources_v1','failed','finished',now(),'fixture',
						jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text))`,
					id, f.guard.ExpectedPositionID, f.guard.Epoch)
				if tt.ownerChange != "missing" {
					exec(`INSERT INTO source_cleanup_item
						(id,operation_id,position_id,epoch,publication_generation,state,source_snapshot,borrower_revision)
						VALUES (?,?,?,?,?,'queued','{}',?)`, uuid.New(), id, f.guard.ExpectedPositionID, f.guard.Epoch,
						f.guard.CandidateGeneration, uuid.New())
				}
			} else {
				exec(`UPDATE operation SET state='failed',stage='finished',finished_at=now(),safe_error='fixture' WHERE id=?`, id)
			}
			switch tt.ownerChange {
			case "missing":
				if !tt.cleanup {
					exec(`DELETE FROM track_publication_attempt WHERE operation_id=?`, id)
				}
			case "intent":
				exec(`UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{intent_kind}','"rewrite"') WHERE id=?`, id)
			case "epoch":
				exec(`UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{output_epoch}',to_jsonb(?::text)) WHERE id=?`, uuid.New(), id)
			case "position":
				exec(`UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{position_id}',to_jsonb(?::text)) WHERE id=?`, uuid.New(), id)
			}
			op, err := repository.GetOperation(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			op.State, op.Stage, op.FinishedAt, op.SafeError = "queued", "queued", nil, nil
			// A generic creation call cannot bypass dedicated admission, even
			// if the caller provides a valid-looking operation snapshot.
			unowned := *op
			unowned.ID = uuid.New()
			if err := repository.CreateOperation(ctx, &unowned); err == nil {
				t.Fatal("generic API created an active operation without an owner")
			}
			err = repository.UpdateOperation(ctx, op)
			if tt.valid && err != nil || !tt.valid && !errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("reactivate operation = %v; want allowed=%t", err, tt.valid)
			}
			retained, err := repository.GetOperation(ctx, id)
			wantState := "failed"
			if tt.valid {
				wantState = "queued"
			}
			if err != nil || retained.State != wantState {
				t.Fatalf("persisted operation = %+v, %v; want state %q", retained, err, wantState)
			}
		})
	}
}
