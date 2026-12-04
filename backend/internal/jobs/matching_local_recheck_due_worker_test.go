package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type localRecheckDueStub struct {
	id  uuid.UUID
	due time.Time
	err error
}

func (stub *localRecheckDueStub) RunMatchingLocalRecheckDue(_ context.Context, id uuid.UUID, due time.Time) error {
	stub.id, stub.due = id, due
	return stub.err
}

func TestMatchingLocalRecheckDueWorker(t *testing.T) {
	wantErr := errors.New("dispatch failed")
	stub := &localRecheckDueStub{err: wantErr}
	id, due := uuid.New(), time.Now().UTC()
	job := &river.Job[persistence.MatchingLocalRecheckDueArgs]{Args: persistence.MatchingLocalRecheckDueArgs{RecheckID: id, DueAt: due}}
	err := NewMatchingLocalRecheckDueWorker(stub).Work(context.Background(), job)
	if !errors.Is(err, wantErr) || stub.id != id || !stub.due.Equal(due) {
		t.Fatalf("got id=%s due=%s err=%v", stub.id, stub.due, err)
	}
}
