package jobs

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/uptrace/bun/driver/pgdriver"
)

const deliveryErrorPrefix = "delivery:"

// River logs and persists returned error strings. Replace them after the worker
// has used the original error to settle any domain state. Preserve River's
// cancellation, interruption, snooze, and retry behavior.
func diagnoseDelivery(logger *slog.Logger) river.WorkerMiddlewareFunc {
	return func(ctx context.Context, job *rivertype.JobRow, work func(context.Context) error) error {
		start := time.Now()
		if job.AttemptedAt != nil {
			// A provider-operation worker can replace this context with its
			// stronger execution-epoch identity after claiming the operation.
			delivery := provideractivity.JobDelivery(job.ID, job.Attempt, *job.AttemptedAt)
			ctx = provideractivity.WithDelivery(ctx, delivery)
			provideractivity.MarkStageForDelivery(delivery, "")
			defer provideractivity.ClearDelivery(delivery)
		}
		attrs := deliveryAttributes(job, job.Attempt)
		ctx, settledOutcome := deliverydiagnostic.WithOutcome(ctx)
		// ScheduledAt is eligibility time, not the creation time. Don't include
		// the time before a scheduled job is due in its worker queue wait.
		queueWait := slog.Int64("duration_ms", max(start.Sub(job.ScheduledAt), 0).Milliseconds())
		logger.LogAttrs(ctx, slog.LevelDebug, "background delivery", append(attrs,
			slog.String("stage", "worker_queue"), queueWait)...)
		defer func() {
			if recover() != nil {
				// Let River retain its normal panic recovery, but not the value
				// supplied by the worker (which could contain credentials).
				logDeliveryExecution(ctx, logger, attrs, start, "worker_panic", 0, nil)
				recordDeliveryReason(ctx, job, deliveryDiagnostic{Reason: "worker_panic"})
				panic(deliveryErrorPrefix + "worker_panic")
			}
		}()
		finishAction := observeWorkerAction(ctx, job.Kind)
		err := work(ctx)
		finishAction(err)
		reason, safeErr := safeDeliveryError(ctx, err)
		providerReason, status := deliveryProviderFailure(err)
		if reason != providerReason || status < 100 || status > 599 {
			status = 0
		}
		if outcome, settled := settledOutcome(); err == nil && settled {
			reason, status = outcome.Reason, outcome.HTTPStatus
			recordDeliveryReason(ctx, job, deliveryDiagnostic{Reason: reason, HTTPStatus: status, Failed: true})
		}
		logDeliveryExecution(ctx, logger, attrs, start, reason, status, err)
		if err != nil {
			var cancelled *river.JobCancelError
			recordDeliveryReason(ctx, job, deliveryDiagnostic{
				Reason: reason, HTTPStatus: status, Cancelled: errors.As(safeErr, &cancelled),
			})
		}
		return safeErr
	}
}

type deliveryDiagnostic struct {
	Reason      string    `json:"delivery_reason"`
	AttemptedAt time.Time `json:"delivery_attempted_at"`
	Attempt     int       `json:"delivery_attempt"`
	HTTPStatus  int       `json:"delivery_http_status,omitempty"`
	Cancelled   bool      `json:"delivery_cancelled,omitempty"`
	Failed      bool      `json:"delivery_failed,omitempty"`
}

func recordDeliveryReason(ctx context.Context, job *rivertype.JobRow, diagnostic deliveryDiagnostic) {
	if job.AttemptedAt == nil {
		return
	}
	// River atomically persists the one current output with settlement. Tie it
	// to the actual start, since snoozes can reuse the same attempt number.
	diagnostic.AttemptedAt, diagnostic.Attempt = *job.AttemptedAt, job.Attempt
	_ = river.RecordOutput(ctx, diagnostic)
}

// acknowledgeChildFailure is used only after the worker has durably handled
// the child's failure (for example by selecting the allowed cover fallback).
// It preserves the failure independently of River's successful acknowledgement.
func acknowledgeChildFailure(ctx context.Context, err error) {
	if err == nil {
		return
	}
	reason := classifyBackgroundError(err)
	code, status := deliveryProviderFailure(err)
	if reason != code || status < 100 || status > 599 {
		status = 0
	}
	deliverydiagnostic.ReportFailure(ctx, deliverydiagnostic.Outcome{Reason: reason, HTTPStatus: status})
}

func logDeliveryExecution(ctx context.Context, logger *slog.Logger, attrs []slog.Attr, start time.Time, reason string, status int, err error) {
	level := slog.LevelDebug
	if reason != "acknowledged" {
		level = slog.LevelInfo
	}
	attrs = append(attrs,
		slog.String("stage", "worker_execution"),
		slog.String("reason", reason),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()))
	if status != 0 {
		attrs = append(attrs, slog.Int("http_status", status))
	}
	var snoozed deliverySnooze
	if errors.As(err, &snoozed) {
		err = snoozed.reason
	}
	if code := deliverySQLState(err); code != "" {
		attrs = append(attrs, slog.String("sqlstate", code))
		if action := deliverydiagnostic.DatabaseActionOf(err); action != "" {
			attrs = append(attrs, slog.String("database_action", string(action)))
		}
	}
	logger.LogAttrs(ctx, level, "background delivery", attrs...)
}

// deliveryError deliberately does not unwrap arbitrary errors. River detects
// soft-stop cancellation with errors.Is, so retain that predicate without
// exposing the original error text to any logger or persisted error field.
type deliveryError struct {
	reason   string
	original error
}

func (err deliveryError) Error() string { return deliveryErrorPrefix + err.reason }

func (err deliveryError) Is(target error) bool { return errors.Is(err.original, target) }

func safeDeliveryError(ctx context.Context, err error) (string, error) {
	if err == nil {
		// Acknowledgement isn't business success: a worker can acknowledge a
		// failed or superseded operation after settling it durably.
		return "acknowledged", nil
	}
	var cancel *river.JobCancelError
	if errors.Is(context.Cause(ctx), rivertype.ErrJobCancelledRemotely) {
		return "cancelled", river.JobCancel(deliveryError{reason: "cancelled"})
	}
	if errors.As(err, &cancel) {
		reason := classifyBackgroundError(cancel.Unwrap())
		if reason == "reason_unknown" {
			reason = "cancelled"
		}
		return reason, river.JobCancel(deliveryError{reason: reason})
	}
	var snooze *river.JobSnoozeError
	if errors.As(err, &snooze) {
		// A timer is not evidence of why the worker needs a later delivery.
		reason := classifyBackgroundError(err)
		var diagnosed deliverySnooze
		if errors.As(err, &diagnosed) {
			reason = classifyBackgroundError(diagnosed.reason)
		}
		return reason, river.JobSnooze(snooze.Duration)
	}
	reason := classifyBackgroundError(err)
	return reason, deliveryError{reason: reason, original: err}
}

func classifyBackgroundError(err error) string {
	var databaseError interface{ SQLState() string }
	var postgresError pgdriver.Error
	var pathError *os.PathError
	var linkError *os.LinkError
	var networkError *net.OpError
	var responseFailure provideractivity.ResponseFailure
	switch {
	case errors.As(err, &responseFailure) && errors.Is(responseFailure.Cause, context.DeadlineExceeded) &&
		deliverydiagnostic.KnownReason(responseFailure.Code):
		return responseFailure.Code
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case databaseContention(err):
		return "database_contention"
	case errors.As(err, &databaseError), errors.As(err, &postgresError),
		errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone), errors.Is(err, sql.ErrTxDone):
		return "database_error"
	case errors.As(err, &pathError), errors.As(err, &linkError),
		errors.Is(err, errAmbiguousToolTarget), errors.Is(err, errMissingMoveRestoreLease):
		return "filesystem_error"
	case errors.As(err, &networkError):
		return "network_error"
	default:
		if code, _ := deliveryProviderFailure(err); deliverydiagnostic.KnownReason(code) {
			return code
		}
		if code := deliveryDomainReason(err); code != "" {
			return code
		}
		return "reason_unknown"
	}
}

// databaseContention reports a transient PostgreSQL lock or transaction
// conflict that the unaffected caller can retry. Bun's pgdriver.Error exposes
// its code through Field('C'), while pgx and other drivers expose SQLState().
func databaseContention(err error) bool {
	return contentionSQLState(deliverySQLState(err))
}

func deliverySQLState(err error) string {
	var databaseError interface{ SQLState() string }
	var postgresError pgdriver.Error
	var code string
	switch {
	case errors.As(err, &databaseError):
		code = databaseError.SQLState()
	case errors.As(err, &postgresError):
		code = postgresError.Field('C')
	}
	if len(code) != 5 {
		return ""
	}
	for _, c := range code {
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'Z':
		default:
			return ""
		}
	}
	return code
}

func contentionSQLState(code string) bool {
	switch code {
	case "55P03", "40001", "40P01": // lock_not_available, serialization_failure, deadlock_detected
		return true
	default:
		return false
	}
}

func deliveryAttributes(job *rivertype.JobRow, attempt int) []slog.Attr {
	attrs := []slog.Attr{
		slog.Int64("river_job_id", job.ID),
		slog.Int("river_attempt", attempt),
		slog.Int("max_attempts", job.MaxAttempts),
		slog.String("job_kind", job.Kind),
		slog.String("queue", job.Queue),
	}
	if job.AttemptedAt != nil {
		attrs = append(attrs, slog.Time("attempted_at", *job.AttemptedAt))
	}
	// Only recognized UUID fields are eligible for logging. Never serialize
	// the arguments or accept arbitrary strings that happen to end in "_id".
	var ids struct {
		OperationID      uuid.UUID `json:"operation_id"`
		ApplyOperationID uuid.UUID `json:"apply_operation_id"`
		WorkID           uuid.UUID `json:"work_id"`
		Delivery         uuid.UUID `json:"delivery"`
		RootID           uuid.UUID `json:"root_id"`
		RecheckID        uuid.UUID `json:"recheck_id"`
		HandoffID        uuid.UUID `json:"handoff_id"`
		EventID          uuid.UUID `json:"event_id"`
		OriginID         uuid.UUID `json:"origin_id"`
		PositionID       uuid.UUID `json:"position_id"`
		SourceID         uuid.UUID `json:"source_id"`
		ArtistID         uuid.UUID `json:"artist_id"`
		ArtistMBID       uuid.UUID `json:"artist_mbid"`
		ReleaseMBID      uuid.UUID `json:"release_mbid"`
		OutputEpoch      uuid.UUID `json:"output_epoch"`
		MBID             uuid.UUID `json:"mbid"`
	}
	// A malformed UUID cannot cause its raw value to be logged.
	_ = json.Unmarshal(job.EncodedArgs, &ids)
	for _, field := range []struct {
		key string
		id  uuid.UUID
	}{
		{"operation_id", ids.OperationID}, {"apply_operation_id", ids.ApplyOperationID},
		{"work_id", ids.WorkID}, {"delivery", ids.Delivery}, {"output_epoch", ids.OutputEpoch},
		{"root_id", ids.RootID}, {"recheck_id", ids.RecheckID}, {"handoff_id", ids.HandoffID},
		{"event_id", ids.EventID}, {"origin_id", ids.OriginID}, {"position_id", ids.PositionID},
		{"source_id", ids.SourceID}, {"artist_id", ids.ArtistID}, {"artist_mbid", ids.ArtistMBID},
		{"release_mbid", ids.ReleaseMBID}, {"mbid", ids.MBID},
	} {
		if field.id != uuid.Nil {
			attrs = append(attrs, slog.String(field.key, field.id.String()))
		}
	}
	return attrs
}

// Log actual retry scheduling from River's completion event, never an
// estimate based on a snooze timer or default retry policy.
func logDeliverySettlement(ctx context.Context, logger *slog.Logger, event *river.Event) {
	job := event.Job
	attempt := job.Attempt
	reason := "reason_unknown"
	status := 0
	var retry bool
	switch event.Kind {
	case river.EventKindJobCompleted:
		reason = "acknowledged"
	case river.EventKindJobCancelled:
		reason = "cancelled"
	case river.EventKindJobFailed:
		retry = job.State == rivertype.JobStateRetryable || job.State == rivertype.JobStateAvailable
		if n := len(job.Errors); n > 0 && job.Errors[n-1].Attempt == attempt {
			reason = recordedDeliveryReason(job.Errors[n-1].Error)
		}
	case river.EventKindJobSnoozed:
		attempt++ // River restores the previous attempt counter on snooze.
		retry = true
	case river.EventKindJobInterrupted:
		attempt++ // Ditto for an interruption.
		reason = "worker_interrupted"
		retry = true
	default:
		return
	}
	if event.Kind == river.EventKindJobSnoozed || event.Kind == river.EventKindJobFailed ||
		event.Kind == river.EventKindJobCancelled || event.Kind == river.EventKindJobCompleted {
		if diagnostic, ok := readDeliveryDiagnostic(job); ok {
			// A snooze has no error entry. Its committed output identifies the
			// reason, but only if it belongs to this exact execution.
			if event.Kind == river.EventKindJobSnoozed || event.Kind == river.EventKindJobCancelled && diagnostic.Cancelled ||
				event.Kind == river.EventKindJobCompleted && diagnostic.Failed {
				reason = diagnostic.Reason
			}
			if diagnostic.Reason == reason &&
				diagnostic.HTTPStatus >= 100 && diagnostic.HTTPStatus <= 599 {
				status = diagnostic.HTTPStatus
			}
		}
	}
	attrs := append(deliveryAttributes(job, attempt),
		slog.String("stage", "delivery_settlement"),
		slog.String("reason", reason),
		slog.String("delivery_state", string(job.State)))
	if event.JobStats != nil {
		attrs = append(attrs, slog.Int64("duration_ms", event.JobStats.CompleteDuration.Milliseconds()))
	}
	if retry {
		attrs = append(attrs, slog.Time("next_retry_at", job.ScheduledAt))
	}
	if status != 0 {
		attrs = append(attrs, slog.Int("http_status", status))
	}
	level := slog.LevelInfo
	if event.Kind == river.EventKindJobCompleted && reason == "acknowledged" {
		level = slog.LevelDebug
	}
	logger.LogAttrs(ctx, level, "background delivery", attrs...)
}

func recordedDeliveryReason(message string) string {
	reason, ok := strings.CutPrefix(message, deliveryErrorPrefix)
	if !ok {
		return "reason_unknown"
	}
	if deliverydiagnostic.KnownReason(reason) {
		return reason
	}
	return "reason_unknown"
}

func readDeliveryDiagnostic(job *rivertype.JobRow) (deliveryDiagnostic, bool) {
	var metadata struct {
		Output deliveryDiagnostic `json:"output"`
	}
	if job.AttemptedAt == nil || json.Unmarshal(job.Metadata, &metadata) != nil ||
		!metadata.Output.AttemptedAt.Equal(*job.AttemptedAt) || !deliverydiagnostic.KnownReason(metadata.Output.Reason) {
		return deliveryDiagnostic{}, false
	}
	return metadata.Output, true
}
