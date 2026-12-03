package publication

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

// TrackArgs is the source-free, durable identity for one publication delivery.
// Execution details are always reloaded from the persisted publication attempt.
// First-audio preparation and later installation reuse this identity and differ
// only by their River queue.
type TrackArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (TrackArgs) Kind() string { return "publish_track_v1" }

// Queue is the fixed single-slot installer pool. It also holds sequential
// publication shapes that cannot safely prepare a private candidate: rewrites,
// audio upgrades, source republishes and matching-recheck moves.
const Queue = "publication"

// PreparationQueue is the configurable first-audio preparation pool. A job on
// this queue only builds a private candidate and hands installation to Queue.
const PreparationQueue = "publication-preparation"

func (TrackArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue}
}

// TrackInsertOpts overrides the shared identity's default installer queue. It
// is used when admission deliberately routes first-audio work to preparation.
func TrackInsertOpts(queue string) *river.InsertOpts {
	return &river.InsertOpts{Queue: queue}
}

var _ river.JobArgs = TrackArgs{}
