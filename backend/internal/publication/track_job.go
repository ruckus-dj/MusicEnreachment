package publication

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

// TrackArgs is the source-free, durable identity for one publication delivery.
// Execution details are always reloaded from the persisted publication attempt.
type TrackArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (TrackArgs) Kind() string { return "publish_track_v1" }

// Queue is the shared publication pool for track installations and publication
// reconciliation. Both perform audio/output work, so they share one worker
// limit instead of competing with matching or dispatch work.
const Queue = "publication"

func (TrackArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue}
}

var _ river.JobArgs = TrackArgs{}
