package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type automaticAlbumPositionWorkerFixture struct {
	err        error
	completed  bool
	failed     bool
	diagnostic *deliverydiagnostic.Facts
}

func (fixture *automaticAlbumPositionWorkerFixture) AdmitAutomaticAlbumPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error {
	return fixture.err
}

func (fixture *automaticAlbumPositionWorkerFixture) CompleteAutomaticAlbumReadyPosition(_ context.Context, _ persistence.AutomaticAlbumPositionArgs, _ persistence.AutomaticAlbumJobExecution, failed bool, diagnostic *deliverydiagnostic.Facts) error {
	fixture.completed, fixture.failed, fixture.diagnostic = true, failed, diagnostic
	return nil
}

func TestAutomaticAlbumPositionWorkerReplansChangedInputs(t *testing.T) {
	t.Parallel()
	fixture := &automaticAlbumPositionWorkerFixture{err: service.ErrAutomaticAlbumCurrentInputsChanged}
	worker := NewAutomaticAlbumPositionWorker(fixture, fixture, nil)
	job := &river.Job[persistence.AutomaticAlbumPositionArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Attempt: 1, MaxAttempts: 2},
	}
	err := worker.Work(t.Context(), job)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != publicationAutoAlbumTransientSnooze || fixture.completed {
		t.Fatalf("changed inputs: err=%v completed=%t", err, fixture.completed)
	}
}

func TestAutomaticAlbumPositionWorkerReportsOnlyTerminalFailure(t *testing.T) {
	t.Parallel()
	failure := errors.New("private provider response")
	stale := fmt.Errorf("private grant: %w", persistence.ErrPublicationAlbumDeliveryStale)
	for _, tt := range []struct {
		name     string
		err      error
		wantErr  error
		attempt  int
		complete bool
		reason   string
		cancel   bool
	}{
		{name: "retry", err: failure, wantErr: failure, attempt: 1},
		{name: "terminal", err: failure, wantErr: failure, attempt: 2, complete: true, reason: "reason_unknown"},
		{name: "stale", err: stale, attempt: 2, complete: true},
		{
			name: "unclassified admission conflict is not proof of supersession",
			err:  persistence.ErrPublicationAdmissionConflict, wantErr: persistence.ErrPublicationAdmissionConflict, attempt: 1,
		},
		{
			name: "unclassified admission conflict is a final failure",
			err:  persistence.ErrPublicationAdmissionConflict, wantErr: persistence.ErrPublicationAdmissionConflict,
			attempt: 2, complete: true, reason: "inputs_changed",
		},
		{name: "satisfied grant", err: persistence.ErrAutomaticAlbumPositionSuperseded, attempt: 1, complete: true},
		{
			name:    "deterministic blocker does not use retries",
			err:     deliverydiagnostic.WithFacts(service.ErrAutomaticAlbumAdmissionBlocked, deliverydiagnostic.Facts{Reason: "invalid_input"}),
			wantErr: service.ErrAutomaticAlbumAdmissionBlocked,
			attempt: 1, complete: true, reason: "invalid_input", cancel: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := &automaticAlbumPositionWorkerFixture{err: tt.err}
			worker := NewAutomaticAlbumPositionWorker(fixture, fixture, nil)
			job := &river.Job[persistence.AutomaticAlbumPositionArgs]{
				JobRow: &rivertype.JobRow{ID: 1, Attempt: tt.attempt, MaxAttempts: 2},
			}
			err := worker.Work(t.Context(), job)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Work error = %v, want %v", err, tt.wantErr)
			}
			var cancelled *river.JobCancelError
			if errors.As(err, &cancelled) != tt.cancel {
				t.Fatalf("cancellation = %v, want %t", err, tt.cancel)
			}
			wantFailure := tt.reason != ""
			if fixture.completed != tt.complete || fixture.failed != wantFailure || (fixture.diagnostic != nil) != wantFailure {
				t.Fatalf("completion = %t, failure = %t, diagnostic = %+v", fixture.completed, fixture.failed, fixture.diagnostic)
			}
			if fixture.diagnostic != nil && (fixture.diagnostic.Reason != tt.reason || fixture.diagnostic.Impact != deliverydiagnostic.ImpactFailed) {
				t.Fatalf("expected a safe terminal diagnostic, got %+v", fixture.diagnostic)
			}
		})
	}
}
