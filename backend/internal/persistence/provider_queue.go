package persistence

import (
	"time"

	"github.com/riverqueue/river"
)

const MusicBrainzFetchQueue = "provider-musicbrainz"
const MusicBrainzTTLBackgroundJobKind = "musicbrainz_ttl_fetch_v1"

// MusicBrainzForegroundJobKinds may claim the protected slot and interrupt
// optional discography work at its next durable page boundary.
func MusicBrainzForegroundJobKinds() []string {
	return []string{"provider_fetch_v1", "operation_v1", (MatchingEvaluationWakeArgs{}).Kind(),
		MatchingLocalRecheckFetchJobKind, (FallbackArtistCatalogArgs{}).Kind()}
}

// MusicBrainzFetchOpts routes all MusicBrainz work to the same physical queue.
// Endpoint-specific request limits are enforced by the transport.
func MusicBrainzFetchOpts(endpoint string, options *river.InsertOpts) *river.InsertOpts {
	var routed river.InsertOpts
	if options != nil {
		routed = *options
	}
	routed.Queue = MusicBrainzFetchQueue
	return &routed
}

// MusicBrainzLookupAttemptLimit bounds transient failures on a direct lookup.
const MusicBrainzLookupAttemptLimit = 3

const MusicBrainzLookupRetryWindow = 10 * time.Minute
