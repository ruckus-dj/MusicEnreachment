package persistence

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
)

func TestMatchingLocalRecheckDueArgs(t *testing.T) {
	due := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	args := MatchingLocalRecheckDueArgs{RecheckID: uuid.New(), DueAt: due}
	opts := args.InsertOpts()
	if args.Kind() != MatchingLocalRecheckDueJobKind || opts.Queue != "matching-local-recheck" || !opts.ScheduledAt.Equal(due) || !opts.UniqueOpts.ByArgs {
		t.Fatalf("unexpected due job configuration: %#v", opts)
	}
	for _, state := range opts.UniqueOpts.ByState {
		if state == rivertype.JobStateCompleted || state == rivertype.JobStateDiscarded || state == rivertype.JobStateCancelled {
			t.Fatalf("terminal job state %s blocks a replay", state)
		}
	}
}
