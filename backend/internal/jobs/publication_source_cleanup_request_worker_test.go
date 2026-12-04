package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPublicationSourceCleanupRequestWorker(t *testing.T) {
	origin := uuid.New()
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name   string
		result persistence.PublicationSourceCleanupAdmissionResult
		err    error
	}{
		{name: "retired or missing"},
		{name: "admitted", result: persistence.PublicationSourceCleanupAdmissionResult{OperationID: uuid.New()}},
		{name: "blocked", result: persistence.PublicationSourceCleanupAdmissionResult{Blockers: []string{"source is held"}}},
		{name: "failure", err: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := NewPublicationSourceCleanupRequestWorker(func(_ context.Context, got uuid.UUID) (persistence.PublicationSourceCleanupAdmissionResult, error) {
				if got != origin {
					t.Fatalf("origin = %s, want %s", got, origin)
				}
				return tc.result, tc.err
			})
			err := worker.Work(context.Background(), &river.Job[persistence.PublicationSourceCleanupRequestArgs]{Args: persistence.PublicationSourceCleanupRequestArgs{OriginID: origin}})
			if !errors.Is(err, tc.err) {
				t.Fatalf("Work error = %v, want %v", err, tc.err)
			}
		})
	}
}

func TestPublicationSourceCleanupRequestWorkerSnoozesToolInstallation(t *testing.T) {
	origin := uuid.New()
	worker := NewPublicationSourceCleanupRequestWorker(func(_ context.Context, got uuid.UUID) (persistence.PublicationSourceCleanupAdmissionResult, error) {
		if got != origin {
			t.Fatalf("origin = %s, want %s", got, origin)
		}
		return persistence.PublicationSourceCleanupAdmissionResult{}, fmt.Errorf("admit cleanup: %w", persistence.ErrToolInstallationActive)
	})
	err := worker.Work(context.Background(), &river.Job[persistence.PublicationSourceCleanupRequestArgs]{Args: persistence.PublicationSourceCleanupRequestArgs{OriginID: origin}})
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) {
		t.Fatalf("installation conflict = %v, want retained snoozed delivery", err)
	}
}
