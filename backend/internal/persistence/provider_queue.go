package persistence

import (
	"net/url"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

const (
	MusicBrainzPublicFetchQueue     = "provider-musicbrainz-public"
	MusicBrainzSelfHostedFetchQueue = "provider-musicbrainz-self-hosted"
)

// MusicBrainzFetchOpts routes by the captured provider endpoint, not the
// current settings. A public host entered as self-hosted still uses the public
// queue and transport gate.
func MusicBrainzFetchOpts(endpoint string, options *river.InsertOpts) *river.InsertOpts {
	var routed river.InsertOpts
	if options != nil {
		routed = *options
	}
	routed.Queue = MusicBrainzPublicFetchQueue
	if parsed, err := url.Parse(endpoint); err == nil && parsed.Hostname() != "" && !musicbrainz.IsPublicHost(parsed.Hostname()) {
		routed.Queue = MusicBrainzSelfHostedFetchQueue
	}
	return &routed
}
