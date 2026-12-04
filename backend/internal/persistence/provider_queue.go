package persistence

import "github.com/riverqueue/river"

const MusicBrainzFetchQueue = "provider-musicbrainz"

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
