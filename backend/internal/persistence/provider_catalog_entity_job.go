package persistence

import (
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

type MusicBrainzCatalogEntityArgs struct {
	SourceID              uuid.UUID `json:"source_id" river:"unique"`
	ConfigurationIdentity string    `json:"configuration_identity" river:"unique"`
	EntityKind            string    `json:"entity_kind" river:"unique"`
	MBID                  string    `json:"mbid" river:"unique"`
	RecordingIDs          []string  `json:"recording_ids,omitempty" river:"unique"`
	Manual                bool      `json:"manual,omitempty" river:"unique"`
	TTL                   bool      `json:"ttl,omitempty" river:"unique"`
}

// MarshalJSON ensures River's ByArgs uniqueness uses the canonical MBID.
func (args MusicBrainzCatalogEntityArgs) MarshalJSON() ([]byte, error) {
	type jobArgs MusicBrainzCatalogEntityArgs
	args.MBID = strings.ToLower(strings.TrimSpace(args.MBID))
	return json.Marshal(jobArgs(args))
}

func (MusicBrainzCatalogEntityArgs) Kind() string { return "musicbrainz_catalog_entity_v1" }

func (MusicBrainzCatalogEntityArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue: MusicBrainzFetchQueue, Priority: 4, MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}
}
