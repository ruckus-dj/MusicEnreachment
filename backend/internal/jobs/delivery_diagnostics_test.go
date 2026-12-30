package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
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
		{"lock not available", pgdriver.NewError(map[byte]string{'C': "55P03", 'M': secret}), "database_contention"},
		{"serialization failure", &pgconn.PgError{Code: "40001", Message: secret}, "database_contention"},
		{"wrapped deadlock", fmt.Errorf("%s: %w", secret, &pgconn.PgError{Code: "40P01", Message: secret}), "database_contention"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			job := base
			err := diagnoseDelivery(logger, nil)(t.Context(), &job, func(context.Context) error { return tt.err })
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
	_ = diagnoseDelivery(logger, nil)(t.Context(), job, func(context.Context) error { panic("secret-panic") })
}

func TestFailedDeliveryDiagnosticsAreVisibleAtInfoLevel(t *testing.T) {
	t.Parallel()

	const secret = "private database detail"
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"unclassified", errors.New(secret), `"reason":"reason_unknown"`},
		{"contention snooze", snoozeDelivery(time.Second, &pgconn.PgError{Code: "55P03", Message: secret}), `"sqlstate":"55P03"`},
		{"safe action", deliverydiagnostic.WithDatabaseAction(&pgconn.PgError{Code: "55P03", Message: secret}, deliverydiagnostic.LockPublicationBindingOwner), `"database_action":"lock_publication_binding_owner"`},
		{"unknown action", deliverydiagnostic.WithDatabaseAction(&pgconn.PgError{Code: "55P03", Message: secret}, secret), `"reason":"database_contention"`},
		{"invalid code", &pgconn.PgError{Code: secret, Message: secret}, `"reason":"database_error"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			job := &rivertype.JobRow{ID: 82, Attempt: 3}
			_ = diagnoseDelivery(logger, nil)(t.Context(), job, func(context.Context) error { return tt.err })
			output := logs.String()
			if !strings.Contains(output, tt.want) || strings.Contains(output, secret) || strings.Contains(output, `"stage":"worker_queue"`) {
				t.Fatalf("unexpected diagnostics: %s", output)
			}
		})
	}
}

func TestDeliveryDiagnosticsTracksTransportWithoutOperation(t *testing.T) {
	t.Parallel()
	started := time.Now().UTC()
	job := &rivertype.JobRow{ID: 73, Attempt: 2, AttemptedAt: &started, ScheduledAt: started}
	for _, queue := range []string{"matching-local", "provider-musicbrainz"} {
		job.Queue = queue
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		if err := diagnoseDelivery(logger, nil)(t.Context(), job, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		logDeliverySettlement(t.Context(), logger, &river.Event{Kind: river.EventKindJobCompleted, Job: job})
		ref := (deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: started}).Reference()
		if strings.Count(logs.String(), ref) != 2 || !strings.Contains(logs.String(), "\"queue_wait_ms\":") ||
			!strings.Contains(logs.String(), "\"duration_ms\":") || !strings.Contains(logs.String(), "delivery_settlement") {
			t.Fatalf("successful %s timing: %s", queue, logs.String())
		}
	}
	delivery := provideractivity.JobDelivery(job.ID, job.Attempt, started)
	var endWait func(error)
	if err := diagnoseDelivery(slog.Default(), nil)(t.Context(), job, func(ctx context.Context) error {
		if observed, ok := provideractivity.DeliveryFromContext(ctx); !ok || observed != delivery {
			t.Fatalf("unexpected delivery: %+v, %v", observed, ok)
		}
		endWait = provideractivity.ObserveWait(ctx, provideractivity.StageWaitingHTTPSlot)
		if stage, ok := provideractivity.CurrentStage(delivery); !ok || stage != provideractivity.StageWaitingHTTPSlot {
			t.Fatalf("true slot wait is not tracked: %q, %v", stage, ok)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	endWait(nil)
	if stage, ok := provideractivity.CurrentStage(delivery); ok {
		t.Fatalf("completed job still has a provider stage: %q", stage)
	}
}

func TestUnknownDeliveryFailureKeepsLastConfirmedStage(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	started := time.Now()
	job := &rivertype.JobRow{ID: 73, Attempt: 2, AttemptedAt: &started}
	err := diagnoseDelivery(logger, nil)(t.Context(), job, func(ctx context.Context) error {
		finish := provideractivity.ObserveExecution(ctx, provideractivity.StagePreparingFile)
		cause := errors.New("private marker name")
		finish(cause)
		return cause
	})
	if err == nil || err.Error() != "delivery:reason_unknown" {
		t.Fatalf("unexpected River error: %v", err)
	}
	if got := logs.String(); strings.Contains(got, "private marker name") ||
		!strings.Contains(got, `"execution_stage":"preparing_file"`) ||
		!strings.Contains(got, `"next_step":"inspect_logs"`) {
		t.Fatalf("missing or unsafe diagnostic: %s", got)
	}
}

func TestSettledOutcomeRedactsUnrecognizedDiagnosticWithoutRetry(t *testing.T) {
	t.Parallel()
	const secret = "https://provider.invalid/?token=my-secret"
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	job := &rivertype.JobRow{ID: 73, Attempt: 2}
	err := diagnoseDelivery(logger, nil)(t.Context(), job, func(ctx context.Context) error {
		deliverydiagnostic.ReportFailure(ctx, deliverydiagnostic.Outcome{Reason: secret, HTTPStatus: 503})
		return nil
	})
	if err != nil {
		t.Fatalf("settled failure must not make River retry: %v", err)
	}
	output := logs.String()
	if strings.Contains(output, secret) || !strings.Contains(output, `"http_status":503`) ||
		!strings.Contains(output, `"reason":"reason_unknown"`) {
		t.Fatalf("diagnostic lost or unsafe: %s", output)
	}
}

func TestDeliveryDiagnosticReferenceAndUnclassifiedFailureMarker(t *testing.T) {
	t.Parallel()

	const secret = "unclassified private provider detail"
	unknown := deliverydiagnostic.Facts{Reason: secret, HTTPStatus: 503}
	start := time.Date(2026, 12, 12, 12, 34, 56, 123456000, time.UTC)
	for i, tt := range []struct {
		name       string
		err        error
		outcome    bool
		eventKind  river.EventKind
		wantMarker bool
	}{
		{
			name: "unclassified error", err: deliverydiagnostic.WithFacts(errors.New(secret), unknown),
			eventKind: river.EventKindJobFailed, wantMarker: true,
		},
		{
			name: "unclassified business failure acknowledged", outcome: true,
			eventKind: river.EventKindJobCompleted, wantMarker: true,
		},
		{
			name: "resource wait", err: snoozeDelivery(time.Second, errDeliveryResourceBusy),
			eventKind: river.EventKindJobSnoozed,
		},
		{
			name: "unclassified snooze", err: snoozeDelivery(time.Second, errors.New(secret)),
			eventKind: river.EventKindJobSnoozed,
		},
		{
			name: "interrupted", err: deliverydiagnostic.WithFacts(context.Canceled, unknown),
			eventKind: river.EventKindJobInterrupted,
		},
		{
			name: "stage failure followed by normal acknowledgement", eventKind: river.EventKindJobCompleted,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			stamp := deliverydiagnostic.ExecutionStamp{JobID: int64(73 + i), Attempt: 2, AttemptedAt: start}
			job := &rivertype.JobRow{ID: stamp.JobID, Attempt: stamp.Attempt, AttemptedAt: &start}
			err := diagnoseDelivery(logger, nil)(t.Context(), job, func(ctx context.Context) error {
				finish := provideractivity.ObserveExecution(ctx, provideractivity.StagePreparingFile)
				finish(errors.New(secret))
				if tt.outcome {
					deliverydiagnostic.ReportCommittedFailure(ctx, unknown)
				}
				return tt.err
			})
			if (err == nil) != (tt.err == nil) {
				t.Fatalf("unexpected worker result: %v", err)
			}
			if tt.eventKind == river.EventKindJobSnoozed || tt.eventKind == river.EventKindJobInterrupted {
				job.Attempt--
			}
			if tt.wantMarker {
				// The committed event also contains the failure, but cannot count it again.
				output := deliverydiagnostic.DeliveryOutput{
					Facts: deliverydiagnostic.Facts{
						Reason: "reason_unknown", Stage: deliverydiagnostic.StagePreparingFile, HTTPStatus: 503,
					},
					Failed: tt.outcome,
				}
				var encodeErr error
				job.Metadata, encodeErr = json.Marshal(map[string]any{"output": output.SafeFor(stamp)})
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
			}
			logDeliverySettlement(t.Context(), logger, &river.Event{Kind: tt.eventKind, Job: job})
			if strings.Contains(logs.String(), secret) {
				t.Fatalf("raw reason leaked: %s", logs.String())
			}
			var execution, settlement, markers int
			for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
				var fields struct {
					Stage          string `json:"stage"`
					Reference      string `json:"diagnostic_ref"`
					Unclassified   bool   `json:"unclassified_failure"`
					Reason         string `json:"reason"`
					ExecutionStage string `json:"execution_stage"`
					HTTPStatus     int    `json:"http_status"`
				}
				if err := json.Unmarshal([]byte(line), &fields); err != nil {
					t.Fatal(err)
				}
				switch fields.Stage {
				case "worker_execution":
					execution++
				case "delivery_settlement":
					settlement++
					if tt.wantMarker && fields.Reason != "reason_unknown" {
						t.Errorf("settlement lost the selected reason: %s", line)
					}
				}
				if fields.Stage == "worker_execution" || fields.Stage == "delivery_settlement" {
					if fields.Reference != stamp.Reference() {
						t.Errorf("wrong execution reference: %s", line)
					}
				}
				if fields.Unclassified {
					markers++
					if fields.Stage != "worker_execution" || fields.Reason != "reason_unknown" ||
						fields.ExecutionStage != "preparing_file" || fields.HTTPStatus != 503 {
						t.Errorf("wrong marker location or facts: %s", line)
					}
				}
			}
			if execution != 1 || settlement != 1 || markers > 1 || (markers == 1) != tt.wantMarker {
				t.Fatalf("unexpected execution, settlement, or marker counts: %s", logs.String())
			}
		})
	}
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

func TestDeliverySettlementCorrelatesConfirmedProviderReasonWithSchedule(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	scheduled := started.Add(time.Minute)
	for _, tt := range []struct {
		name       string
		event      river.EventKind
		started    time.Time
		reason     string
		wantReason string
		httpStatus int
		wantStatus bool
	}{
		{"cooldown snooze", river.EventKindJobSnoozed, started, "provider_cooldown", "provider_cooldown", 0, false},
		{"http retry", river.EventKindJobFailed, started, "http_status", "http_status", 503, true},
		{"same attempt counter but older snooze", river.EventKindJobSnoozed, started.Add(-time.Minute), "provider_cooldown", "reason_unknown", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attempt := 2
			if tt.event == river.EventKindJobSnoozed {
				attempt++
			}
			metadata, err := json.Marshal(map[string]deliveryDiagnostic{"output": {
				Facts:       deliverydiagnostic.Facts{Reason: tt.reason, HTTPStatus: tt.httpStatus},
				AttemptedAt: tt.started, Attempt: attempt,
			}})
			if err != nil {
				t.Fatal(err)
			}
			job := &rivertype.JobRow{
				ID: 42, Attempt: 2, AttemptedAt: &started, ScheduledAt: scheduled, Metadata: metadata,
				State: rivertype.JobStateRetryable, Errors: []rivertype.AttemptError{{Attempt: 2, Error: deliveryErrorPrefix + tt.reason}},
			}
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			logDeliverySettlement(t.Context(), logger, &river.Event{Kind: tt.event, Job: job})
			output := logs.String()
			if !strings.Contains(output, `"reason":"`+tt.wantReason+`"`) ||
				strings.Contains(output, `"http_status":503`) != tt.wantStatus ||
				!strings.Contains(output, `"next_retry_at":"2026-12-12T10:01:00Z"`) {
				t.Fatalf("unexpected settlement: %s", output)
			}
		})
	}
}
