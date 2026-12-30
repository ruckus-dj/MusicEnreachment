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
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun/driver/pgdriver"
)

const (
	deliveryErrorPrefix            = "delivery:"
	deliveryDiagnosticWriteTimeout = 2 * time.Second
)

type operationDiagnosticStore interface {
	FindOwner(context.Context, deliverydiagnostic.ExecutionStamp, uuid.UUID) (persistence.OperationDiagnosticOwner, bool, error)
	Record(context.Context, persistence.OperationDiagnosticOwner, deliverydiagnostic.ExecutionStamp, deliverydiagnostic.Facts, bool) (bool, error)
	RecordOutput(context.Context, deliverydiagnostic.ExecutionStamp, deliverydiagnostic.DeliveryOutput) error
}

// River logs and persists returned error strings. Replace them after the worker
// has used the original error to settle any domain state. Preserve River's
// cancellation, interruption, snooze, and retry behavior.
func diagnoseDelivery(logger *slog.Logger, operationDiagnostics operationDiagnosticStore) river.WorkerMiddlewareFunc {
	return func(ctx context.Context, job *rivertype.JobRow, work func(context.Context) error) error {
		start := time.Now()
		stamp := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt}
		if job.AttemptedAt != nil {
			stamp.AttemptedAt = *job.AttemptedAt
			ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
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
		queueWait := max(start.Sub(job.ScheduledAt), 0).Milliseconds()
		logger.LogAttrs(ctx, slog.LevelDebug, "background delivery", append(attrs,
			slog.String("stage", "worker_queue"), slog.Int64("duration_ms", queueWait))...)
		attrs = append(attrs, slog.Int64("queue_wait_ms", queueWait))
		recordOutput := func(diagnostic deliveryDiagnostic) error {
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryDiagnosticWriteTimeout)
			defer cancel()
			return recordDeliveryReason(writeCtx, logger, operationDiagnostics, job, stamp, diagnostic)
		}
		var owner persistence.OperationDiagnosticOwner
		var owned bool
		if id := diagnosticOperationID(job); operationDiagnostics != nil && stamp.Valid() && id != uuid.Nil {
			var err error
			owner, owned, err = operationDiagnostics.FindOwner(ctx, stamp, id)
			if err != nil {
				facts, safeErr := safeDeliveryError(ctx, err)
				if facts.Stage == "" {
					facts.Stage = deliverydiagnostic.StageReadingState
				}
				logDeliveryExecution(ctx, logger, attrs, job.Queue, start, facts, err)
				_ = recordOutput(deliveryDiagnostic{Facts: facts})
				return safeErr
			}
		}
		persistOperation := func(facts deliverydiagnostic.Facts, failed bool) (bool, error) {
			if !owned {
				return false, nil
			}
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryDiagnosticWriteTimeout)
			defer cancel()
			saved, err := operationDiagnostics.Record(writeCtx, owner, stamp, facts, failed)
			if err != nil {
				logger.LogAttrs(ctx, slog.LevelWarn, "operation diagnostic could not be saved", attrs...)
			}
			return saved, err
		}
		defer func() {
			if recover() != nil {
				// Let River retain its normal panic recovery, but not the value
				// supplied by the worker (which could contain credentials).
				facts := executionFacts(ctx, deliverydiagnostic.Facts{Reason: "worker_panic", Impact: deliverydiagnostic.ImpactFailed})
				logDeliveryExecution(ctx, logger, attrs, job.Queue, start, facts, nil)
				_, _ = persistOperation(facts, false) // The failure to persist is logged; it cannot replace the panic.
				_ = recordOutput(deliveryDiagnostic{Facts: facts})
				panic(deliveryErrorPrefix + "worker_panic")
			}
		}()
		finishAction := observeWorkerAction(ctx, job.Kind)
		err := work(ctx)
		finishAction(err)
		facts, safeErr := safeDeliveryError(ctx, err)
		outcome, settled := settledOutcome()
		if settled && (err == nil || deliverydiagnostic.FailureWasPersisted(ctx)) {
			facts = executionFacts(ctx, outcome)
			if facts.Impact == "" {
				facts.Impact = deliverydiagnostic.ImpactFailed
			}
		}
		if err == nil && settled {
			var outputErr error
			if !deliverydiagnostic.RiverFailureWasPersisted(ctx) {
				outputErr = recordOutput(deliveryDiagnostic{Facts: facts, Failed: true})
			}
			// A business failure must not be acknowledged if its diagnostic could
			// not be saved. Redelivery re-enters the existing domain fences.
			if !deliverydiagnostic.FailureWasPersisted(ctx) {
				saved, saveErr := persistOperation(facts, true)
				if !saved && saveErr == nil {
					saveErr = outputErr
				}
				if saveErr != nil {
					_, safeErr = safeDeliveryError(ctx, saveErr)
				}
			}
		}
		logDeliveryExecution(ctx, logger, attrs, job.Queue, start, facts, err)
		if err != nil {
			var cancelled *river.JobCancelError
			if !deliverydiagnostic.FailureWasPersisted(ctx) {
				_, _ = persistOperation(facts, false) // River still persists its original control outcome.
			}
			if !deliverydiagnostic.RiverFailureWasPersisted(ctx) {
				_ = recordOutput(deliveryDiagnostic{
					Facts: facts, Cancelled: errors.As(safeErr, &cancelled),
				})
			}
		} else if !settled {
			_, _ = persistOperation(deliverydiagnostic.Facts{}, false) // Only a confirmed domain success clears the slot.
		}
		return safeErr
	}
}

type deliveryDiagnostic = deliverydiagnostic.DeliveryOutput

func recordDeliveryReason(ctx context.Context, logger *slog.Logger, store operationDiagnosticStore, job *rivertype.JobRow, stamp deliverydiagnostic.ExecutionStamp, diagnostic deliveryDiagnostic) error {
	if job.AttemptedAt == nil {
		return nil
	}
	diagnostic.Object = diagnosticWorkObject(job)
	var err error
	if store == nil {
		err = river.RecordOutput(ctx, diagnostic.SafeFor(stamp))
	} else {
		err = store.RecordOutput(ctx, stamp, diagnostic)
	}
	if err != nil {
		logger.LogAttrs(ctx, slog.LevelWarn, "River delivery diagnostic could not be recorded", deliveryAttributes(job, job.Attempt)...)
	}
	if store == nil {
		return nil // Middleware-only callers don't have a real River work context.
	}
	return err
}

func diagnosticOperationID(job *rivertype.JobRow) uuid.UUID {
	var args struct {
		OperationID uuid.UUID `json:"operation_id"`
	}
	if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
		return uuid.Nil
	}
	return args.OperationID
}

// acknowledgeChildFailure is used only after the worker has durably handled
// the child's failure (for example by selecting the allowed cover fallback).
// It preserves the failure independently of River's successful acknowledgement.
func acknowledgeChildFailure(ctx context.Context, err error) {
	if err == nil {
		return
	}
	deliverydiagnostic.ReportFailure(ctx, describeDeliveryCause(err))
}

func detailedDeliveryQueue(queue string) bool {
	return queue == persistence.MatchingLocalQueue || queue == persistence.MusicBrainzFetchQueue
}

func logDeliveryExecution(ctx context.Context, logger *slog.Logger, attrs []slog.Attr, queue string, start time.Time, facts deliverydiagnostic.Facts, err error) {
	// Count only the selected execution failure, never an intermediate
	// stage failure or its later River settlement event.
	failed := facts.Impact == deliverydiagnostic.ImpactFailed || facts.Impact == deliverydiagnostic.ImpactFallback
	interrupted := errors.Is(err, context.Canceled) ||
		ctx.Err() == context.Canceled && errors.Is(err, context.Cause(ctx))
	if facts.Reason == deliverydiagnostic.ReasonUnknown && failed && !interrupted {
		attrs = append(attrs, slog.Bool("unclassified_failure", true))
	}
	level := slog.LevelDebug
	if facts.Reason != "acknowledged" || detailedDeliveryQueue(queue) {
		level = slog.LevelInfo
	}
	attrs = append(attrs,
		slog.String("stage", "worker_execution"),
		slog.String("reason", facts.Reason),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()))
	if facts.Reason == "album_position_busy" {
		if owner := deliveryPositionOwnerOperationID(err); owner != uuid.Nil {
			attrs = append(attrs, slog.String("owner_operation_id", owner.String()))
		}
	}
	logger.LogAttrs(ctx, level, "background delivery", appendDiagnosticAttrs(attrs, facts)...)
}

func deliveryPositionOwnerOperationID(err error) uuid.UUID {
	primary, _ := deliverydiagnostic.SplitCleanup(err)
	var snoozed deliverySnooze
	if errors.As(primary, &snoozed) {
		return deliveryPositionOwnerOperationID(snoozed.reason)
	}
	var busy service.AutomaticAlbumPositionBusy
	if errors.As(primary, &busy) {
		return busy.OwnerOperationID
	}
	return uuid.Nil
}

func appendDiagnosticAttrs(attrs []slog.Attr, facts deliverydiagnostic.Facts) []slog.Attr {
	for _, field := range []struct{ key, value string }{
		{"action", string(facts.Action)}, {"execution_stage", string(facts.Stage)}, {"role", string(facts.Role)},
		{"sqlstate", facts.SQLState}, {"database_action", string(facts.DatabaseAction)}, {"impact", string(facts.Impact)},
		{"retry_condition", string(facts.RetryCondition)}, {"next_step", string(facts.NextStep)},
	} {
		if field.value != "" {
			attrs = append(attrs, slog.String(field.key, field.value))
		}
	}
	if facts.HTTPStatus != 0 {
		attrs = append(attrs, slog.Int("http_status", facts.HTTPStatus))
	}
	if facts.OSCode != 0 {
		attrs = append(attrs, slog.Int("os_code", facts.OSCode))
	}
	if cleanup := facts.Cleanup; cleanup != nil {
		cleanupAttrs := appendDiagnosticAttrs([]slog.Attr{slog.String("reason", cleanup.Reason)}, *cleanup)
		attrs = append(attrs, slog.Attr{Key: "cleanup", Value: slog.GroupValue(cleanupAttrs...)})
	}
	return attrs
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

func safeDeliveryError(ctx context.Context, err error) (deliverydiagnostic.Facts, error) {
	if err == nil {
		// Acknowledgement isn't business success: a worker can acknowledge a
		// failed or superseded operation after settling it durably.
		return deliverydiagnostic.Facts{Reason: "acknowledged"}, nil
	}
	facts := describeDeliveryCause(err)
	var cancel *river.JobCancelError
	if errors.Is(context.Cause(ctx), rivertype.ErrJobCancelledRemotely) {
		facts.Reason, facts.Impact = "cancelled", deliverydiagnostic.ImpactCancelled
		return executionFacts(ctx, facts), river.JobCancel(deliveryError{reason: "cancelled"})
	}
	if errors.As(err, &cancel) {
		if facts.Reason == "reason_unknown" {
			facts.Reason = "cancelled"
		}
		facts.Impact = deliverydiagnostic.ImpactCancelled
		return executionFacts(ctx, facts), river.JobCancel(deliveryError{reason: facts.Reason, original: err})
	}
	var snooze *river.JobSnoozeError
	if errors.As(err, &snooze) {
		facts.Impact = deliverydiagnostic.ImpactDeferred
		switch facts.Reason {
		case "resource_busy", "album_position_busy", "publication_staging_quota_locked",
			"publication_staging_capacity_full", "publication_staging_writer_busy":
			facts.Impact, facts.RetryCondition = deliverydiagnostic.ImpactWaiting, deliverydiagnostic.RetryResourceAvailable
		case "dependency_pending":
			facts.Impact, facts.RetryCondition = deliverydiagnostic.ImpactWaiting, deliverydiagnostic.RetryDependencyReady
		}
		if facts.NextStep == "" {
			facts.NextStep = deliverydiagnostic.NextWait
		}
		return executionFacts(ctx, facts), river.JobSnooze(snooze.Duration)
	}
	if facts.Impact == "" {
		facts.Impact = deliverydiagnostic.ImpactFailed
	}
	return executionFacts(ctx, facts), deliveryError{reason: facts.Reason, original: err}
}

func classifyBackgroundError(err error) string {
	return describeDeliveryCause(err).Reason
}

func classifyDeliveryCause(err error) string {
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
		return ""
	}
}

// databaseContention reports a transient PostgreSQL lock or transaction
// conflict that the unaffected caller can retry.
func databaseContention(err error) bool {
	return deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err))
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
		stamp := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: attempt, AttemptedAt: *job.AttemptedAt}
		if ref := stamp.Reference(); ref != "" {
			attrs = append(attrs, slog.String("diagnostic_ref", ref))
		}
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
	var facts deliverydiagnostic.Facts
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
		if diagnostic, ok := readDeliveryDiagnostic(job, attempt); ok {
			// A snooze has no error entry. Other events retain their known
			// control reason if the diagnostic reason is unavailable.
			if event.Kind == river.EventKindJobSnoozed ||
				event.Kind == river.EventKindJobCancelled && diagnostic.Cancelled && diagnostic.Reason != "reason_unknown" ||
				event.Kind == river.EventKindJobCompleted && diagnostic.Failed ||
				event.Kind == river.EventKindJobFailed && reason == "reason_unknown" {
				reason = diagnostic.Reason
			}
			facts = diagnostic.Facts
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
	level := slog.LevelInfo
	if event.Kind == river.EventKindJobCompleted && reason == "acknowledged" && !detailedDeliveryQueue(job.Queue) {
		level = slog.LevelDebug
	}
	logger.LogAttrs(ctx, level, "background delivery", appendDiagnosticAttrs(attrs, facts)...)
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
