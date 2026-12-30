package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestMatchingApplyWaitingLocalAtAttemptLimit(t *testing.T) {
	job := &river.Job[persistence.MatchingApplyOperationArgs]{
		JobRow: &rivertype.JobRow{ID: 7, Attempt: 3, MaxAttempts: 3},
		Args:   persistence.MatchingApplyOperationArgs{OperationID: uuid.New()},
	}
	for _, tc := range []struct {
		name       string
		applyErr   error
		releaseErr error
	}{
		{"resume", nil, nil},
		{"release failed", errors.New("apply failed"), errors.New("release failed")},
		{"other failure", errors.New("waiting for Local"), nil},
		{"canceled", context.Canceled, nil},
		{"deadline", context.DeadlineExceeded, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &matchingApplyDeliveryStub{
				op: persistence.Operation{
					ID:            job.Args.OperationID,
					Kind:          persistence.MatchingApplyOperationKind,
					State:         "queued",
					Attempt:       1,
					RiverJobID:    &job.ID,
					InputSnapshot: []byte(fmt.Sprintf(`{"schema_version":%d}`, persistence.CurrentArtistApplySchemaVersion)),
				},
				applyErr:   tc.applyErr,
				releaseErr: tc.releaseErr,
			}
			worker := NewMatchingApplyWorker(store, service.NewOperations(nil))
			err := worker.Work(t.Context(), job)
			var snooze *river.JobSnoozeError
			if tc.applyErr != nil {
				if errors.As(err, &snooze) || !errors.Is(err, tc.applyErr) {
					t.Fatalf("got %v, want original apply failure", err)
				}
				return
			}
			if err != nil || store.claimed || store.epoch != 1 || store.op.RiverJobID != nil || store.applied {
				t.Fatalf("wait: err=%v claimed=%t epoch=%d", err, store.claimed, store.epoch)
			}

			// Late delivery of the old job cannot take the resumed claim.
			nextID := job.ID + 1
			store.op.RiverJobID = &nextID
			if err := worker.Work(t.Context(), job); err != nil || store.epoch != 1 {
				t.Fatalf("stale delivery: err=%v epoch=%d", err, store.epoch)
			}
			next := &river.Job[persistence.MatchingApplyOperationArgs]{JobRow: &rivertype.JobRow{ID: nextID, Attempt: 1}, Args: job.Args}
			if err := worker.Work(t.Context(), next); err != nil || !store.applied || store.epoch != 2 {
				t.Fatalf("resume: err=%v applied=%t epoch=%d", err, store.applied, store.epoch)
			}
		})
	}
}

type matchingApplyDeliveryStub struct {
	op         persistence.Operation
	epoch      int64
	claimed    bool
	applied    bool
	applyErr   error
	releaseErr error
}

func (s *matchingApplyDeliveryStub) GetOperation(_ context.Context, id uuid.UUID) (*persistence.Operation, error) {
	if id != s.op.ID {
		return nil, errors.New("unexpected operation")
	}
	return &s.op, nil
}

func (s *matchingApplyDeliveryStub) ClaimProviderOperationDelivery(_ context.Context, id uuid.UUID, attempt int, jobID int64) (int64, bool, error) {
	if s.claimed || id != s.op.ID || attempt != s.op.Attempt || jobID != *s.op.RiverJobID {
		return 0, false, nil
	}
	s.claimed = true
	s.epoch++
	return s.epoch, true, nil
}

func (s *matchingApplyDeliveryStub) ApplyMatchingOperation(_ context.Context, id uuid.UUID, jobID, epoch int64, _ persistence.MatchingApplyKey) (bool, error) {
	if !s.claimed || id != s.op.ID || jobID != *s.op.RiverJobID || epoch != s.epoch {
		return false, errors.New("unexpected apply delivery")
	}
	if epoch == 1 && s.applyErr == nil {
		s.op.RiverJobID = nil
		s.claimed = false
		return true, nil
	}
	s.applied = s.applyErr == nil
	return s.applied, s.applyErr
}

func (s *matchingApplyDeliveryStub) ReleaseMatchingApplyDelivery(ctx context.Context, id uuid.UUID, attempt int, jobID, epoch int64) error {
	if ctx.Err() != nil || !s.claimed || id != s.op.ID || attempt != s.op.Attempt || jobID != *s.op.RiverJobID || epoch != s.epoch {
		return errors.New("unexpected release")
	}
	if s.releaseErr != nil {
		return s.releaseErr
	}
	s.claimed = false
	return nil
}
