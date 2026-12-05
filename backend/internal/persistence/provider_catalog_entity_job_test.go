package persistence

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
)

func TestMusicBrainzCatalogEntityArgs(t *testing.T) {
	args := MusicBrainzCatalogEntityArgs{
		SourceID: uuid.New(), ConfigurationIdentity: "identity", EntityKind: "recording",
		MBID: "  AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE  ",
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	var decoded MusicBrainzCatalogEntityArgs
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.MBID != strings.ToLower(strings.TrimSpace(args.MBID)) {
		t.Fatalf("unexpected canonical MBID %q", decoded.MBID)
	}
	opts := args.InsertOpts()
	if args.Kind() != "musicbrainz_catalog_entity_v1" || opts.Queue != MusicBrainzFetchQueue ||
		opts.Priority != 4 || !opts.UniqueOpts.ByArgs || opts.MaxAttempts != 5 {
		t.Fatalf("unexpected kind or options: %s %+v", args.Kind(), opts)
	}
	want := map[rivertype.JobState]bool{
		rivertype.JobStateAvailable: true, rivertype.JobStatePending: true, rivertype.JobStateRunning: true,
		rivertype.JobStateRetryable: true, rivertype.JobStateScheduled: true,
		rivertype.JobStateDiscarded: true,
	}
	for _, state := range opts.UniqueOpts.ByState {
		delete(want, state)
	}
	if len(want) != 0 || len(opts.UniqueOpts.ByState) != 6 {
		t.Fatalf("unexpected unique states: %v", opts.UniqueOpts.ByState)
	}
}
