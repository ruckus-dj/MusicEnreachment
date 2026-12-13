package deliverydiagnostic

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ExecutionStamp identifies the actual execution picked up by a worker.
// Attempt alone is not unique: a snooze gives the counter back to River.
type ExecutionStamp struct {
	JobID       int64
	Attempt     int
	AttemptedAt time.Time
}

func (stamp ExecutionStamp) Valid() bool {
	return stamp.JobID > 0 && stamp.Attempt > 0 && !stamp.AttemptedAt.IsZero()
}

type executionStampKey struct{}

func WithExecutionStamp(ctx context.Context, stamp ExecutionStamp) context.Context {
	if !stamp.Valid() {
		return ctx
	}
	stamp.AttemptedAt = stamp.AttemptedAt.UTC()
	return context.WithValue(ctx, executionStampKey{}, stamp)
}

func ExecutionStampFromContext(ctx context.Context) (ExecutionStamp, bool) {
	stamp, ok := ctx.Value(executionStampKey{}).(ExecutionStamp)
	return stamp, ok
}

// WorkObject identifies a detached job's public-facing target or work item
// without keeping the original River arguments.
type WorkObject struct {
	Kind string    `json:"kind"`
	ID   uuid.UUID `json:"id"`
}

// DeliveryOutput is the single exact execution diagnostic attached to River.
type DeliveryOutput struct {
	Facts
	AttemptedAt time.Time   `json:"delivery_attempted_at"`
	Attempt     int         `json:"delivery_attempt"`
	Cancelled   bool        `json:"delivery_cancelled,omitempty"`
	Failed      bool        `json:"delivery_failed,omitempty"`
	Object      *WorkObject `json:"delivery_object,omitempty"`
}

func (output DeliveryOutput) SafeFor(stamp ExecutionStamp) DeliveryOutput {
	output.Facts = output.Safe()
	output.AttemptedAt, output.Attempt = stamp.AttemptedAt, stamp.Attempt
	if output.Object == nil || output.Object.ID == uuid.Nil {
		output.Object = nil
	} else {
		switch output.Object.Kind {
		case "position", "release_mbid", "artist", "artist_mbid", "catalog_mbid", "root", "recheck", "event", "origin", "album_delivery", "cleanup_retry":
			copy := *output.Object
			output.Object = &copy
		default:
			output.Object = nil
		}
	}
	return output
}
