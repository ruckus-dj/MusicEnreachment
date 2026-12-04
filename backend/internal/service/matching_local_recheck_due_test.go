package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type exactLocalRecheckRepositoryStub struct {
	matchingLocalRecheckRepository
	id      uuid.UUID
	due     time.Time
	retired bool
	read    bool
	err     error
}

func (stub *exactLocalRecheckRepositoryStub) RetireExactSupersededMatchingLocalRecheck(_ context.Context, id uuid.UUID, due time.Time) (bool, error) {
	stub.id, stub.due = id, due
	return stub.retired, stub.err
}

func (stub *exactLocalRecheckRepositoryStub) ReadExactDueMatchingLocalRecheck(_ context.Context, id uuid.UUID, due time.Time) (*persistence.MatchingLocalRecheckTarget, error) {
	stub.id, stub.due, stub.read = id, due, true
	return nil, nil
}

type exactLocalRecheckRetrieverStub struct {
	matchingLocalRecheckMusicBrainzRetriever
}

func TestRunMatchingLocalRecheckDue(t *testing.T) {
	id, due := uuid.New(), time.Now().UTC()
	for _, retired := range []bool{false, true} {
		repo := &exactLocalRecheckRepositoryStub{retired: retired}
		service := NewMatchingLocalRecheckService(repo, exactLocalRecheckRetrieverStub{})
		if err := service.RunMatchingLocalRecheckDue(context.Background(), id, due); err != nil {
			t.Fatal(err)
		}
		if repo.id != id || !repo.due.Equal(due) || repo.read == retired {
			t.Fatalf("retired=%v: id=%s due=%s read=%v", retired, repo.id, repo.due, repo.read)
		}
	}
	want := errors.New("retirement failed")
	repo := &exactLocalRecheckRepositoryStub{err: want}
	service := NewMatchingLocalRecheckService(repo, exactLocalRecheckRetrieverStub{})
	if err := service.RunMatchingLocalRecheckDue(context.Background(), id, due); !errors.Is(err, want) || repo.read {
		t.Fatalf("retirement failure: err=%v read=%v", err, repo.read)
	}
}
