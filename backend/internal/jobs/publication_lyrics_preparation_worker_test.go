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

func TestPublicationLyricsPreparationWorker(t *testing.T) {
	type step struct {
		attempt   int
		wantErr   bool
		failCalls int
	}
	for _, test := range []struct {
		name       string
		jobID      int64
		prepareErr error
		steps      []step
	}{
		{"RetriesThenSettlesFailure", 7, &lrclib.RequestError{StatusCode: 503}, []step{{1, true, 0}, {3, false, 1}}},
		{"SucceedsWithoutSettlement", 8, nil, []step{{1, false, 0}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			preparer := &failingLyricsPreparation{prepareErr: test.prepareErr}
			worker := NewPublicationLyricsPreparationWorker(preparer, nil)
			for _, step := range test.steps {
				job := &river.Job[publication.LyricsPreparationArgs]{
					JobRow: &rivertype.JobRow{ID: test.jobID, Attempt: step.attempt, MaxAttempts: 3},
					Args:   publication.LyricsPreparationArgs{OperationID: uuid.New()},
				}
				ctx, reported := deliverydiagnostic.WithOutcome(t.Context())
				err := worker.Work(ctx, job)
				if (err != nil) != step.wantErr || preparer.failCalls != step.failCalls {
					t.Fatalf("attempt %d: err=%v failCalls=%d", step.attempt, err, preparer.failCalls)
				}
				if step.failCalls == 0 {
					continue
				}
				want := deliverydiagnostic.Facts{Reason: "http_status", HTTPStatus: 503, Impact: deliverydiagnostic.ImpactFailed}
				if preparer.failSafe != "lyrics_lookup_failed" || preparer.failFacts != want {
					t.Fatalf("final failure safe=%q facts=%+v, want %+v", preparer.failSafe, preparer.failFacts, want)
				}
				if facts, ok := reported(); ok {
					t.Fatalf("worker reported facts without a repository commit: %+v", facts)
				}
			}
		})
	}
}
