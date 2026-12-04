package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type movedFinalizeStub struct {
	err       error
	id, epoch uuid.UUID
}

func (stub *movedFinalizeStub) FinalizeMatchingRecheckMovedOutputSet(_ context.Context, id, epoch uuid.UUID) error {
	stub.id, stub.epoch = id, epoch
	return stub.err
}

func TestMatchingRecheckMovedFinalizeWorker(t *testing.T) {
	id, epoch := uuid.New(), uuid.New()
	stub := &movedFinalizeStub{err: persistence.ErrMatchingRecheckMovedOutputPending}
	worker := NewMatchingRecheckMovedFinalizeWorker(stub)
	job := &river.Job[persistence.MatchingRecheckMovedFinalizeArgs]{Args: persistence.MatchingRecheckMovedFinalizeArgs{RecheckID: id, OutputEpoch: epoch}}
	err := worker.Work(context.Background(), job)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) {
		t.Fatalf("pending: got %v, want snooze", err)
	}
	if stub.id != id || stub.epoch != epoch {
		t.Fatalf("got %s/%s, want %s/%s", stub.id, stub.epoch, id, epoch)
	}
	stub.err = nil
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("settled: %v", err)
	}
}
