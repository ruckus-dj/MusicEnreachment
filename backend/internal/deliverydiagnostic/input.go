package deliverydiagnostic

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

type requestKey struct{}

func WithRequestOrdinal(ctx context.Context, ordinal int, generation int64) context.Context {
	return context.WithValue(ctx, requestKey{}, []slog.Attr{
		slog.Int("request_ordinal", ordinal), slog.Int64("request_generation", generation),
	})
}

func GenerationChange(ctx context.Context, cause error, before, after int64) error {
	if before == after || cause == nil {
		return cause
	}
	logComparison(ctx, "request_generation", true, true, slog.Int64("before_generation", before), slog.Int64("after_generation", after))
	// A broad invalidation can supersede an unchanged group's request.
	return cause
}

type groupingDeadlineKey struct{}

// GroupingPass belongs to one synchronous pool callback, not to its waiters.
// Clean marker checks do not build a replacement or attempt a revision CAS.
type GroupingPass struct {
	Computations  int
	CASAttempts   int
	Conflicts     int
	Before, After int64
	Comparison    string
}

type groupingPassKey struct{}

func WithGroupingPass(ctx context.Context, pass *GroupingPass) context.Context {
	return context.WithValue(ctx, groupingPassKey{}, pass)
}

func CurrentGroupingPass(ctx context.Context) *GroupingPass {
	pass, _ := ctx.Value(groupingPassKey{}).(*GroupingPass)
	return pass
}

// WithGroupingDeadline limits optional diagnostics only, never the shared work.
func WithGroupingDeadline(ctx context.Context, deadline time.Time) context.Context {
	if deadline.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, groupingDeadlineKey{}, deadline)
}

func GroupingDeadline(ctx context.Context) time.Time {
	waiter, _ := ctx.Value(groupingDeadlineKey{}).(time.Time)
	if direct, ok := ctx.Deadline(); ok && (waiter.IsZero() || direct.Before(waiter)) {
		return direct
	}
	return waiter
}

type groupingChange struct {
	error
	before, after int64
	comparison    string
}

func (e groupingChange) Unwrap() error              { return e.error }
func (e groupingChange) GroupingComparison() string { return e.comparison }

// Shared grouping passes run outside the waiting worker's context.
func ReportGroupingChange(ctx context.Context, err error) {
	var change groupingChange
	if errors.As(err, &change) {
		attrs := []slog.Attr{slog.Int64("before_revision", change.before), slog.Int64("after_revision", change.after)}
		if comparison := change.GroupingComparison(); comparison != "" {
			attrs = append(attrs, slog.String("grouping_comparison", comparison))
		}
		logComparison(ctx, "grouping_revision", true, true, attrs...)
	}
}

func GroupingRevisionChange(ctx context.Context, cause error, before, after int64, comparison string) error {
	if before == after || cause == nil {
		return cause
	}
	switch comparison {
	case "", "significant", "incidental", "equal", "unconfirmed":
	default:
		comparison = "unconfirmed"
	}
	if pass := CurrentGroupingPass(ctx); pass != nil {
		pass.Before, pass.After, pass.Comparison = before, after, comparison
	}
	if comparison == "significant" {
		cause = inputChange{cause}
	}
	err := groupingChange{cause, before, after, comparison}
	ReportGroupingChange(ctx, err)
	return err
}

type inputChange struct{ error }

func (e inputChange) Unwrap() error { return e.error }

// InputChange records a single comparison before a retry loop can discard it.
// Only the classification travels with the error. Never retain the operands.
func InputChange(ctx context.Context, cause error, field string, beforePresent, afterPresent, different bool) error {
	if cause == nil || !ReportInputDifference(ctx, field, beforePresent, afterPresent, different) {
		return cause
	}
	// Each evaluation write issues a fresh UUID, even for identical inputs.
	// Keep any independent evidence already attached to the conflict.
	if field == "evaluation_revision" {
		return cause
	}
	return inputChange{cause}
}

func ReportInputDifference(ctx context.Context, field string, beforePresent, afterPresent, different bool) bool {
	if !different || !beforePresent && !afterPresent {
		return false
	}
	switch field {
	case "configured_path", "inventory_path", "source_root", "artifact_version", "source_size", "source_mtime", "relative_path",
		"lyrics_tags", "source_file", "source_version", "source_association", "lyrics_receipt", "cover_receipt", "metadata_source",
		"album_release", "scope_size", "local_layout", "album_scope", "dispatch_grant",
		"source_witness", "source_selection", "active_tools", "active_group_revision", "artist_query", "fallback_plan",
		"group_revision", "evaluation_revision", "artist_target", "effective_graph", "automatic_score_projection",
		"output_epoch", "lyrics_input", "output_root", "rendered_path", "desired_tags",
		"publication_inputs", "edition", "cover_choice", "lyrics_authority", "tool_selection":
	default:
		return false
	}
	logComparison(ctx, field, beforePresent, afterPresent)
	return true
}

func logComparison(ctx context.Context, field string, before, after bool, attrs ...slog.Attr) {
	logRequest(ctx, "delivery input comparison", append(attrs, slog.String("input_field", field),
		slog.Bool("before_present", before), slog.Bool("after_present", after), slog.Bool("different", true))...)
}

func ReportConflictSQLState(ctx context.Context, state string, synthetic bool) {
	if code := SafeSQLState(state); code != "" {
		if synthetic {
			logRequest(ctx, "catalog revision guard", slog.String("synthetic_sqlstate", code))
		} else {
			logRequest(ctx, "matching request conflict", slog.String("sqlstate", code))
		}
	}
}

func logRequest(ctx context.Context, message string, attrs ...slog.Attr) {
	stamp, ok := ExecutionStampFromContext(ctx)
	if !ok {
		return
	}
	request, _ := ctx.Value(requestKey{}).([]slog.Attr)
	attrs = append(attrs, request...)
	slog.LogAttrs(ctx, slog.LevelInfo, message, append(attrs, slog.String("diagnostic_ref", stamp.Reference()))...)
}

func HasInputChange(err error) bool {
	var change inputChange
	return errors.As(err, &change)
}
