package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationDiscographyWorkerFetcher struct {
	replan        bool
	ensureErr     error
	completeCalls int
	failCalls     int
	failure       string
	handoffErr    error
}

func (fetch *publicationDiscographyWorkerFetcher) EnsureArtistDiscographyForDelivery(context.Context, persistence.PublicationAlbumDiscographyArgs) (bool, error) {
	return fetch.replan, fetch.ensureErr
}

func (fetch *publicationDiscographyWorkerFetcher) CompleteArtistDiscographyHandoff(context.Context, persistence.PublicationAlbumDiscographyArgs) (bool, error) {
	fetch.completeCalls++
	return true, fetch.handoffErr
}

func (fetch *publicationDiscographyWorkerFetcher) FailArtistDiscographyHandoff(_ context.Context, _ persistence.PublicationAlbumDiscographyArgs, failure string) (bool, error) {
	fetch.failCalls++
	fetch.failure = failure
	return true, fetch.handoffErr
}

func publicationDiscographyTestJob(attempt, maxAttempts int) *river.Job[persistence.PublicationAlbumDiscographyArgs] {
	return &river.Job[persistence.PublicationAlbumDiscographyArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Attempt: attempt, MaxAttempts: maxAttempts},
		Args: persistence.PublicationAlbumDiscographyArgs{
			ApplyOperationID: uuid.New(), AlbumDelivery: uuid.New(), ArtistMBID: "artist-mbid", Owner: uuid.New(),
		},
	}
}

func TestPublicationAlbumDiscographyWorkerReplansOnConfigurationChange(t *testing.T) {
	fetch := &publicationDiscographyWorkerFetcher{replan: true}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	if err := worker.Work(context.Background(), publicationDiscographyTestJob(1, 3)); err != nil {
		t.Fatal(err)
	}
	if fetch.completeCalls != 1 || fetch.failCalls != 0 {
		t.Fatalf("handoff calls = complete:%d fail:%d", fetch.completeCalls, fetch.failCalls)
	}
}

func TestPublicationAlbumDiscographyWorkerResumesAfterSuccessfulFetch(t *testing.T) {
	fetch := &publicationDiscographyWorkerFetcher{}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	if err := worker.Work(context.Background(), publicationDiscographyTestJob(1, 3)); err != nil {
		t.Fatal(err)
	}
	if fetch.completeCalls != 1 {
		t.Fatalf("handoff calls = %d", fetch.completeCalls)
	}
}

func TestPublicationAlbumDiscographyWorkerRetriesTransientError(t *testing.T) {
	fetch := &publicationDiscographyWorkerFetcher{ensureErr: musicbrainz.ErrTemporarilyUnavailable}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	err := worker.Work(context.Background(), publicationDiscographyTestJob(1, 3))
	if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("Work() error = %v", err)
	}
	if fetch.completeCalls != 0 || fetch.failCalls != 0 {
		t.Fatalf("transient delivery resumed the album early: complete:%d fail:%d", fetch.completeCalls, fetch.failCalls)
	}
}

func TestPublicationAlbumDiscographyWorkerSnoozesTransientFinalAttempt(t *testing.T) {
	fetch := &publicationDiscographyWorkerFetcher{ensureErr: musicbrainz.ErrTemporarilyUnavailable}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	err := worker.Work(context.Background(), publicationDiscographyTestJob(3, 3))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != publicationAutoAlbumTransientSnooze {
		t.Fatalf("Work() error = %v, want %s snooze", err, publicationAutoAlbumTransientSnooze)
	}
	if fetch.failCalls != 0 {
		t.Fatal("transient provider outage was converted into an album failure")
	}
}

func TestPublicationAlbumDiscographyWorkerHandsTerminalFailureToAlbum(t *testing.T) {
	fetch := &publicationDiscographyWorkerFetcher{ensureErr: errors.New("invalid artist")}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	if err := worker.Work(context.Background(), publicationDiscographyTestJob(3, 3)); err != nil {
		t.Fatal(err)
	}
	if fetch.failCalls != 1 || fetch.failure == "" {
		t.Fatalf("terminal handoff = calls:%d failure:%q", fetch.failCalls, fetch.failure)
	}
}

func TestPublicationAlbumDiscographyWorkerSnoozesWhenTerminalHandoffFails(t *testing.T) {
	handoffFailure := errors.New("database unavailable")
	fetch := &publicationDiscographyWorkerFetcher{ensureErr: errors.New("invalid artist"), handoffErr: handoffFailure}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	err := worker.Work(context.Background(), publicationDiscographyTestJob(3, 3))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != publicationAutoAlbumTransientSnooze {
		t.Fatalf("Work() error = %v, want handoff snooze", err)
	}
}

func TestPublicationAlbumDiscographyWorkerReplansEvenWhenChangedTargetAlsoFails(t *testing.T) {
	fetch := &publicationDiscographyWorkerFetcher{replan: true, ensureErr: errors.New("configuration changed")}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	if err := worker.Work(context.Background(), publicationDiscographyTestJob(3, 3)); err != nil {
		t.Fatal(err)
	}
	if fetch.completeCalls != 1 || fetch.failCalls != 0 {
		t.Fatalf("replan calls = complete:%d fail:%d", fetch.completeCalls, fetch.failCalls)
	}
}

func TestPublicationAlbumDiscographyWorkerRetriesHandoffFailure(t *testing.T) {
	handoffFailure := errors.New("database unavailable")
	fetch := &publicationDiscographyWorkerFetcher{handoffErr: handoffFailure}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	if err := worker.Work(context.Background(), publicationDiscographyTestJob(1, 3)); !errors.Is(err, handoffFailure) {
		t.Fatalf("Work() error = %v", err)
	}
}

func TestPublicationAlbumDiscographyWorkerNextRetryStaysShort(t *testing.T) {
	job := publicationDiscographyTestJob(3, 5)
	got := time.Until((&PublicationAlbumDiscographyWorker{}).NextRetry(job))
	if got <= 0 || got > publicationAutoAlbumRetryMax+publicationAutoAlbumRetryEpsilon+time.Second {
		t.Fatalf("retry delay = %s", got)
	}
}
