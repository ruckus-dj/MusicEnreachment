//go:build integration

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

func TestPrepareWorkersWakesLegacyAlbumSnoozes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	dbURL := testpostgres.URL(t, db)
	register := func(workers *river.Workers) {
		river.AddWorker(workers, &PublicationAutoAlbumWorker{})
	}
	client, listener, err := PrepareWithWorkers(ctx, dbURL, db.DB, register)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	later := time.Now().Add(15 * time.Minute)
	snoozed, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{ApplyOperationID: uuid.New()}, &river.InsertOpts{
		Queue: "matching", ScheduledAt: later, Metadata: []byte(`{"snoozes":2}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	scheduled, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{ApplyOperationID: uuid.New()}, &river.InsertOpts{
		Queue: "matching", ScheduledAt: later,
	})
	if err != nil {
		t.Fatal(err)
	}

	restarted, restartedListener, err := PrepareWithWorkers(ctx, dbURL, db.DB, register)
	if err != nil {
		t.Fatal(err)
	}
	defer restartedListener.Close()
	got, err := restarted.JobGet(ctx, snoozed.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rivertype.JobStateAvailable || !got.ScheduledAt.Before(later) || got.Attempt != snoozed.Job.Attempt {
		t.Fatalf("snoozed album = state %s, scheduled %v, attempt %d", got.State, got.ScheduledAt, got.Attempt)
	}
	got, err = restarted.JobGet(ctx, scheduled.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rivertype.JobStateScheduled || !got.ScheduledAt.Equal(scheduled.Job.ScheduledAt) {
		t.Fatalf("non-snoozed album changed: state %s, scheduled %v", got.State, got.ScheduledAt)
	}
}

func TestAutomaticAlbumRetryYieldsToReadyWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	first, second := uuid.New(), uuid.New()
	albums := &serialAlbumFixture{first: first, attempts: make(chan uuid.UUID, 3)}
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewPublicationAutoAlbumWorker(albums, albums))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, id := range []uuid.UUID{first, second} {
		if _, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{ApplyOperationID: id},
			&river.InsertOpts{Queue: persistence.PublicationAutoAlbumQueue, MaxAttempts: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	for _, want := range []uuid.UUID{first, second, first} {
		select {
		case got := <-albums.attempts:
			if got != want {
				t.Fatalf("admission attempt = %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("album %s never reached admission: %v", want, ctx.Err())
		}
	}
}

type serialAlbumFixture struct {
	first    uuid.UUID
	failed   bool
	attempts chan uuid.UUID
}

func (*serialAlbumFixture) ReadPublicationAutoAlbum(_ context.Context, id uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	return &persistence.PublicationAutoAlbumRequest{ApplyOperationID: id}, nil
}

func (*serialAlbumFixture) CompletePublicationAutoAlbum(context.Context, uuid.UUID, bool) error {
	return nil
}

func (fixture *serialAlbumFixture) AdmitAutomaticAlbum(_ context.Context, request persistence.PublicationAutoAlbumRequest) error {
	fixture.attempts <- request.ApplyOperationID
	if request.ApplyOperationID == fixture.first && !fixture.failed {
		fixture.failed = true
		return errors.New("temporary test error")
	}
	return nil
}
