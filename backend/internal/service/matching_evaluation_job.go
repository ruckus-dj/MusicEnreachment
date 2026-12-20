package service

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type MatchingEvaluationOperationArgs struct {
	OperationID     uuid.UUID `json:"operation_id"`
	RecoveryVersion int       `json:"recovery_version,omitempty"`
}

func (MatchingEvaluationOperationArgs) Kind() string { return "matching_evaluation_v1" }

// InsertOpts routes matching starts and explicit retries to the local matching
// pool. Evaluation writes matching results, not audio, so it does not belong to
// the publication worker.
func (MatchingEvaluationOperationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: persistence.MatchingLocalQueue}
}

var _ river.JobArgs = MatchingEvaluationOperationArgs{}
