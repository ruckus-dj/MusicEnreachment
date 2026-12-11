package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun/driver/pgdriver"
)

func TestDeliveryDiagnosticsRedactWorkerErrorsAndArguments(t *testing.T) {
	t.Parallel()
	const secret = "https://provider.invalid/?token=my-secret"
	const operation = "f330fdd9-32e3-436a-a28e-e210eaa443f7"
	attemptedAt := time.Now()
	base := rivertype.JobRow{
		ID: 82, Kind: "example_job", Queue: "example_queue", Attempt: 1,
		AttemptedAt: &attemptedAt, ScheduledAt: attemptedAt.Add(-time.Second),
		EncodedArgs: []byte(`{"operation_id":"` + operation + `","provider_url":"` + secret + `","source_id":"` + secret + `"}`),
	}
	for _, tt := range []struct {
		name   string
		err    error
		reason string
	}{
		{"unknown", errors.New(secret), "reason_unknown"},
		{"deadline", fmt.Errorf("%s: %w", secret, context.DeadlineExceeded), "deadline_exceeded"},
		{"cancellation", fmt.Errorf("%s: %w", secret, context.Canceled), "cancelled"},
		{"explicit cancellation", river.JobCancel(errors.New(secret)), "cancelled"},
		{"snooze", fmt.Errorf("%s: %w", secret, river.JobSnooze(time.Minute)), "reason_unknown"},
		{"filesystem", &os.PathError{Op: "open", Path: secret, Err: os.ErrNotExist}, "filesystem_error"},
		{"database", pgdriver.NewError(map[byte]string{'C': "23000", 'M': secret}), "database_error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			job := base
			err := diagnoseDelivery(logger)(t.Context(), &job, func(context.Context) error { return tt.err })
			if err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("unsafe or lost worker error: %v", err)
			}
			if errors.Is(tt.err, context.Canceled) && !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation predicate lost")
			}
			if errors.Is(tt.err, &river.JobCancelError{}) && !errors.Is(err, &river.JobCancelError{}) {
				t.Fatal("explicit cancellation lost")
			}
			var snooze *river.JobSnoozeError
			if errors.Is(tt.err, &river.JobSnoozeError{}) && (!errors.As(err, &snooze) || snooze.Duration != time.Minute) {
				t.Fatal("snooze duration changed")
			}
			output := logs.String()
			if strings.Contains(output, secret) || strings.Contains(output, "provider_url") || strings.Contains(output, "source_id") {
				t.Fatalf("worker diagnostics leaked arguments or error: %s", output)
			}
			for _, field := range []string{
				`"river_job_id":82`, `"river_attempt":1`, `"operation_id":"` + operation + `"`,
				`"attempted_at":`,
				`"stage":"worker_queue"`, `"stage":"worker_execution"`, `"reason":"` + tt.reason + `"`, `"duration_ms":`,
			} {
				if !strings.Contains(output, field) {
					t.Errorf("missing %s in %s", field, output)
				}
			}
		})
	}
}

func TestDeliveryDiagnosticsRedactPanic(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	job := &rivertype.JobRow{ID: 1, Attempt: 1}
	defer func() {
		if got := recover(); got != deliveryErrorPrefix+"worker_panic" {
			t.Errorf("River panic recovery got %v", got)
		}
		if strings.Contains(logs.String(), "secret-panic") {
			t.Errorf("panic leaked: %s", &logs)
		}
	}()
	_ = diagnoseDelivery(logger)(t.Context(), job, func(context.Context) error { panic("secret-panic") })
}

func TestDeliverySettlementUsesCommittedRetryAndRedactsUnrecognizedError(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	now := time.Date(2026, 12, 12, 12, 34, 56, 0, time.UTC)
	job := &rivertype.JobRow{
		ID: 13, Attempt: 2, State: rivertype.JobStateRetryable, ScheduledAt: now,
		Errors: []rivertype.AttemptError{{Attempt: 2, Error: "delivery:database_error-with-secret"}},
	}
	logDeliverySettlement(t.Context(), logger, &river.Event{Kind: river.EventKindJobFailed, Job: job})
	output := logs.String()
	if strings.Contains(output, "secret") || !strings.Contains(output, `"reason":"reason_unknown"`) ||
		!strings.Contains(output, `"next_retry_at":"2026-12-12T12:34:56Z"`) {
		t.Fatalf("unexpected settlement: %s", output)
	}
	logs.Reset()
	job.State = rivertype.JobStateDiscarded
	job.Errors[0].Error = "delivery:database_error"
	logDeliverySettlement(t.Context(), logger, &river.Event{Kind: river.EventKindJobFailed, Job: job})
	output = logs.String()
	if strings.Contains(output, "next_retry_at") || !strings.Contains(output, `"delivery_state":"discarded"`) ||
		!strings.Contains(output, `"reason":"database_error"`) {
		t.Fatalf("unexpected terminal settlement: %s", output)
	}
}
