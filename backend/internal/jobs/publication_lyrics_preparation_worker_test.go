package jobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type failingLyricsPreparation struct {
	prepareErr error
	failCalls  int
	failSafe   string
	failFacts  deliverydiagnostic.Facts
}

func (preparer *failingLyricsPreparation) PreparePublicationLyricsDelivery(context.Context, uuid.UUID, int64, int) error {
	return preparer.prepareErr
}

func (preparer *failingLyricsPreparation) FailPublicationLyrics(_ context.Context, _ uuid.UUID, _ int64, _ int, safe string, facts deliverydiagnostic.Facts) error {
	preparer.failCalls++
	preparer.failSafe = safe
	preparer.failFacts = facts
	return nil
}

func TestPublicationLyricsPreparationWorkerRetriesThenSettlesFailure(t *testing.T) {
	t.Parallel()
	job := func(attempt, maxAttempts int) *river.Job[publication.LyricsPreparationArgs] {
		return &river.Job[publication.LyricsPreparationArgs]{
			JobRow: &rivertype.JobRow{ID: 7, Attempt: attempt, MaxAttempts: maxAttempts},
			Args:   publication.LyricsPreparationArgs{OperationID: uuid.New()},
		}
	}
	preparer := &failingLyricsPreparation{prepareErr: &lrclib.RequestError{StatusCode: 503}}
	worker := NewPublicationLyricsPreparationWorker(preparer, nil)
	if err := worker.Work(t.Context(), job(1, 3)); err == nil {
		t.Fatal("transient lookup failure was swallowed")
	}
	if preparer.failCalls != 0 {
		t.Fatalf("transient lookup failure settled early: calls=%d", preparer.failCalls)
	}
	ctx, reported := deliverydiagnostic.WithOutcome(t.Context())
	if err := worker.Work(ctx, job(3, 3)); err != nil {
		t.Fatalf("final lookup failure should settle the operation: %v", err)
	}
	if preparer.failCalls != 1 || preparer.failSafe != "lyrics_lookup_failed" {
		t.Fatalf("final failure settlement = calls=%d safe=%q", preparer.failCalls, preparer.failSafe)
	}
	if want := (deliverydiagnostic.Facts{Reason: "http_status", HTTPStatus: 503, Impact: deliverydiagnostic.ImpactFailed}); preparer.failFacts != want {
		t.Fatalf("final failure facts = %+v, want %+v", preparer.failFacts, want)
	}
	if facts, ok := reported(); ok {
		t.Fatalf("worker reported facts without a repository commit: %+v", facts)
	}
}

func TestPublicationLyricsPreparationWorkerSucceedsWithoutSettlement(t *testing.T) {
	t.Parallel()
	preparer := &failingLyricsPreparation{}
	worker := NewPublicationLyricsPreparationWorker(preparer, nil)
	job := &river.Job[publication.LyricsPreparationArgs]{
		JobRow: &rivertype.JobRow{ID: 8, Attempt: 1, MaxAttempts: 3},
		Args:   publication.LyricsPreparationArgs{OperationID: uuid.New()},
	}
	if err := worker.Work(t.Context(), job); err != nil {
		t.Fatalf("successful lookup = %v", err)
	}
	if preparer.failCalls != 0 {
		t.Fatalf("successful lookup settled failure: calls=%d", preparer.failCalls)
	}
}
