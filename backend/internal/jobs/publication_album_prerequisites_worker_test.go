package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type automaticAlbumPositionWorkerFixture struct {
	err        error
	execution  persistence.AutomaticAlbumJobExecution
	completed  bool
	failed     bool
	diagnostic *deliverydiagnostic.Facts
}

func (fixture *automaticAlbumPositionWorkerFixture) AdmitAutomaticAlbumPosition(_ context.Context, _ persistence.AutomaticAlbumPositionArgs, execution persistence.AutomaticAlbumJobExecution) error {
	fixture.execution = execution
	return fixture.err
}

func (fixture *automaticAlbumPositionWorkerFixture) CompleteAutomaticAlbumReadyPosition(_ context.Context, _ persistence.AutomaticAlbumPositionArgs, _ persistence.AutomaticAlbumJobExecution, failed bool, diagnostic *deliverydiagnostic.Facts) error {
	fixture.completed, fixture.failed, fixture.diagnostic = true, failed, diagnostic
	return nil
}

func TestAutomaticAlbumPositionWorkerReplansChangedInputs(t *testing.T) {
	t.Parallel()
	for _, retry := range []albumRetryCase{
		{service.ErrAutomaticAlbumCurrentInputsChanged, "reason_unknown", "", publicationAutoAlbumTransientSnooze},
		{deliverydiagnostic.InputChange(t.Context(), service.ErrAutomaticAlbumCurrentInputsChanged, "rendered_path", true, true, true), "inputs_changed", "", publicationAutoAlbumTransientSnooze},
		{errors.Join(service.ErrAutomaticAlbumCurrentInputsChanged, persistence.ErrPublicationSlotClaimLost), "reason_unknown", "", publicationAutoAlbumTransientSnooze},
		{service.AutomaticAlbumPositionBusy{OwnerOperationID: uuid.New()}, "album_position_busy", "", time.Minute},
		{persistence.ErrPublicationAdmissionBusy, "resource_busy", "", 0},
		{persistence.ErrPublicationAdmissionConflict, "reason_unknown", "", 0},
		{errors.Join(persistence.ErrPublicationAdmissionConflict, &pgconn.PgError{Code: "40001"}), "database_contention", "40001", 0},
		{errors.Join(persistence.ErrPublicationAdmissionConflict, &pgconn.PgError{Code: "40P01"}), "database_contention", "40P01", 0},
	} {
		fixture := &automaticAlbumPositionWorkerFixture{err: retry.cause}
		worker := NewAutomaticAlbumPositionWorker(fixture, fixture, nil)
		job := &river.Job[persistence.AutomaticAlbumPositionArgs]{
			JobRow: &rivertype.JobRow{ID: 1, Attempt: 1, MaxAttempts: 2},
			Args:   persistence.AutomaticAlbumPositionArgs{ApplyOperationID: uuid.New(), Delivery: uuid.New(), PositionID: uuid.New()},
		}
		job.Kind = job.Args.Kind()
		exerciseAlbumRetry(t, job.JobRow, retry, func(ctx context.Context) error {
			err := worker.Work(ctx, job)
			want := persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
			if fixture.execution != want {
				t.Fatalf("position execution = %+v, want %+v", fixture.execution, want)
			}
			return err
		}, func() {
			if fixture.completed {
				t.Fatalf("retry settled position: %+v", retry)
			}
			fixture.err = nil
		})
		if !fixture.completed || fixture.failed || fixture.diagnostic != nil {
			t.Fatalf("redelivery after %+v: %+v", retry, fixture)
		}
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
			attempt: 2, complete: true, reason: "reason_unknown",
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
