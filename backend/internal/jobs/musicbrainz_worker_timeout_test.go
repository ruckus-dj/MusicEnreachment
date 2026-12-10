package jobs

import (
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestMusicBrainzWorkersLeaveRoomForRequestDeadline(t *testing.T) {
	if musicbrainz.RequestTimeout != 60*time.Second {
		t.Fatalf("MusicBrainz request deadline = %s, want 60s", musicbrainz.RequestTimeout)
	}
	for name, budget := range map[string]time.Duration{
		"fetch":       (&ProviderFetchWorker{}).Timeout(&river.Job[service.ProviderFetchOperationArgs]{JobRow: &rivertype.JobRow{}}),
		"artist card": (&ProviderArtistCardWorker{}).Timeout(nil),
		"catalog":     (&ProviderCatalogEntityWorker{}).Timeout(nil),
	} {
		if budget <= musicbrainz.RequestTimeout {
			t.Errorf("%s worker budget %s does not leave room for the request deadline", name, budget)
		}
	}
}
