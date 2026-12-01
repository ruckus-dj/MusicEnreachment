package persistence

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

const MatchingApplyOperationKind = "matching_apply_v1"

// MatchingApplyOperationArgs deliberately contains only the durable operation
// identifier. The immutable snapshot is the worker's source of truth.
type MatchingApplyOperationArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (MatchingApplyOperationArgs) Kind() string { return MatchingApplyOperationKind }

// InsertOpts routes every apply admission and retry to the local matching pool.
// Applying a saved matching result does not produce audio, so it must not take
// the publication worker.
func (MatchingApplyOperationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MatchingLocalQueue}
}

var _ river.JobArgs = MatchingApplyOperationArgs{}
