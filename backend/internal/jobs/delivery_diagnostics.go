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
	"github.com/uptrace/bun/driver/pgdriver"
)

const deliveryErrorPrefix = "delivery:"

// River logs and persists returned error strings. Replace them after the worker
// has used the original error to settle any domain state. Preserve River's
// cancellation, interruption, snooze, and retry behavior.
func diagnoseDelivery(logger *slog.Logger) river.WorkerMiddlewareFunc {
	return func(ctx context.Context, job *rivertype.JobRow, work func(context.Context) error) error {
		start := time.Now()
		attrs := deliveryAttributes(job, job.Attempt)
		// ScheduledAt is eligibility time, not the creation time. Don't include
		// the time before a scheduled job is due in its worker queue wait.
		queueWait := slog.Int64("duration_ms", max(start.Sub(job.ScheduledAt), 0).Milliseconds())
		logger.LogAttrs(ctx, slog.LevelDebug, "background delivery", append(attrs,
			slog.String("stage", "worker_queue"), queueWait)...)
		defer func() {
			if recover() != nil {
				// Let River retain its normal panic recovery, but not the value
				// supplied by the worker (which could contain credentials).
				logDeliveryExecution(ctx, logger, attrs, start, "worker_panic")
				recordDeliveryReason(ctx, job, "worker_panic")
				panic(deliveryErrorPrefix + "worker_panic")
			}
		}()
		err := work(ctx)
		reason, safeErr := safeDeliveryError(ctx, err)
		logDeliveryExecution(ctx, logger, attrs, start, reason)
		if err != nil {
			recordDeliveryReason(ctx, job, reason)
		}
		return safeErr
	}
}

func recordDeliveryReason(ctx context.Context, job *rivertype.JobRow, reason string) {
	if job.AttemptedAt == nil {
		return
	}
	// River atomically persists the one current output with settlement. Tie it
	// to the actual start, since snoozes can reuse the same attempt number.
	_ = river.RecordOutput(ctx, struct {
		DeliveryReason string    `json:"delivery_reason"`
		AttemptedAt    time.Time `json:"delivery_attempted_at"`
	}{reason, *job.AttemptedAt})
}

func logDeliveryExecution(ctx context.Context, logger *slog.Logger, attrs []slog.Attr, start time.Time, reason string) {
	level := slog.LevelDebug
	if reason != "acknowledged" && reason != "reason_unknown" {
		level = slog.LevelInfo
	}
	logger.LogAttrs(ctx, level, "background delivery", append(attrs,
		slog.String("stage", "worker_execution"),
		slog.String("reason", reason),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()))...)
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
	if errors.As(err, &cancel) || errors.Is(context.Cause(ctx), rivertype.ErrJobCancelledRemotely) {
		return "cancelled", river.JobCancel(deliveryError{reason: "cancelled"})
	}
	var snooze *river.JobSnoozeError
	if errors.As(err, &snooze) {
		// A timer is not evidence of why the worker needs a later delivery.
		return "reason_unknown", river.JobSnooze(snooze.Duration)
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
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.As(err, &databaseError), errors.As(err, &postgresError),
		errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone), errors.Is(err, sql.ErrTxDone):
		return "database_error"
	case errors.As(err, &pathError), errors.As(err, &linkError),
		errors.Is(err, errAmbiguousToolTarget), errors.Is(err, errMissingMoveRestoreLease):
		return "filesystem_error"
	case errors.As(err, &networkError):
		return "network_error"
	default:
		return "reason_unknown"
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
	level := slog.LevelInfo
	if event.Kind == river.EventKindJobCompleted {
		level = slog.LevelDebug
	}
	logger.LogAttrs(ctx, level, "background delivery", attrs...)
}

func recordedDeliveryReason(message string) string {
	reason, ok := strings.CutPrefix(message, deliveryErrorPrefix)
	if !ok {
		return "reason_unknown"
	}
	switch reason {
	case "cancelled", "deadline_exceeded", "database_error", "filesystem_error", "network_error", "worker_panic":
		return reason
	default:
		return "reason_unknown"
	}
}
