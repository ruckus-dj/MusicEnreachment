package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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
	wait := fmt.Errorf("priority: %w", persistence.ErrMatchingApplyWaitingLocal)
	for _, tc := range []struct {
		name       string
		applyErr   error
		releaseErr error
	}{
		{"resume", wait, nil},
		{"release failed", wait, errors.New("release failed")},
		{"other failure", errors.New(wait.Error()), nil},
		{"canceled", errors.Join(wait, context.Canceled), nil},
		{"deadline", errors.Join(wait, context.DeadlineExceeded), nil},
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
			if tc.applyErr != wait || tc.releaseErr != nil {
				if errors.As(err, &snooze) || !errors.Is(err, tc.applyErr) {
					t.Fatalf("got %v, want original apply failure", err)
				}
				return
			}
			if !errors.As(err, &snooze) || snooze.Duration != time.Second || store.claimed || store.epoch != 1 {
				t.Fatalf("wait: err=%v claimed=%t epoch=%d", err, store.claimed, store.epoch)
			}

			// River redelivers the same attempt after a snooze.
			store.applyErr = nil
			if err := worker.Work(t.Context(), job); err != nil || !store.applied || store.epoch != 2 {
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

func (s *matchingApplyDeliveryStub) ApplyMatchingOperation(_ context.Context, id uuid.UUID, jobID, epoch int64, _ persistence.MatchingApplyCalculator) (bool, error) {
	if !s.claimed || id != s.op.ID || jobID != *s.op.RiverJobID || epoch != s.epoch {
		return false, errors.New("unexpected apply delivery")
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
