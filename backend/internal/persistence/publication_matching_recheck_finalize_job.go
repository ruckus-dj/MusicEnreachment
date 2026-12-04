package persistence

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

const MatchingRecheckMovedFinalizeJobKind = "matching_recheck_moved_finalize_v1"

// MatchingRecheckMovedFinalizeArgs identifies a receipt set, not cleanup authority.
type MatchingRecheckMovedFinalizeArgs struct {
	RecheckID   uuid.UUID `json:"recheck_id"`
	OutputEpoch uuid.UUID `json:"output_epoch"`
}

func (MatchingRecheckMovedFinalizeArgs) Kind() string {
	return MatchingRecheckMovedFinalizeJobKind
}

func (MatchingRecheckMovedFinalizeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MaintenanceQueue, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}
