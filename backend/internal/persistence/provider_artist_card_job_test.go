package persistence

import (
	"slices"
	"testing"

	"github.com/riverqueue/river/rivertype"
)

func TestMusicBrainzArtistCardJobRoutesAndDeduplicatesOnlyActiveStates(t *testing.T) {
	opts := (MusicBrainzArtistCardArgs{}).InsertOpts()
	if opts.Queue != MusicBrainzFetchQueue || opts.MaxAttempts < 2 || !opts.UniqueOpts.ByArgs {
		t.Fatalf("artist card options = %+v", opts)
	}
	for _, state := range []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
		rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	} {
		if !slices.Contains(opts.UniqueOpts.ByState, state) {
			t.Errorf("missing active state %q", state)
		}
	}
	for _, state := range []rivertype.JobState{rivertype.JobStateCompleted, rivertype.JobStateDiscarded} {
		if slices.Contains(opts.UniqueOpts.ByState, state) {
			t.Errorf("terminal state %q blocks a new admission", state)
		}
	}
}
