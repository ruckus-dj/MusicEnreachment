package persistence

import (
	"testing"

	"github.com/riverqueue/river"
)

func TestMusicBrainzFetchOptsUsesCapturedHost(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		endpoint string
		queue    string
	}{
		{name: "public", endpoint: "https://musicbrainz.org/ws/2", queue: MusicBrainzPublicFetchQueue},
		{name: "public subdomain alias", endpoint: "https://MIRROR.MUSICBRAINZ.ORG.:8443/ws/2", queue: MusicBrainzPublicFetchQueue},
		{name: "self-hosted", endpoint: "http://musicbrainz.internal:5000/example/ws/2", queue: MusicBrainzSelfHostedFetchQueue},
		{name: "lookalike host is not public", endpoint: "https://notmusicbrainz.org/ws/2", queue: MusicBrainzSelfHostedFetchQueue},
		{name: "unknown defaults to public", queue: MusicBrainzPublicFetchQueue},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := river.InsertOpts{Queue: "caller-queue", MaxAttempts: 7}
			got := musicBrainzFetchOpts(test.endpoint, &original)
			if got.Queue != test.queue || got.MaxAttempts != original.MaxAttempts || original.Queue != "caller-queue" {
				t.Fatalf("routed options = %+v, original = %+v, want queue %q with options preserved", got, original, test.queue)
			}
		})
	}
}
