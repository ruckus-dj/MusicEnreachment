package service

import (
	"errors"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMusicBrainzLookupIssueDoesNotExposeMismatchedReplacement(t *testing.T) {
	t.Parallel()

	fetch := ProviderFetchService{now: time.Now}
	cause := &musicbrainz.EntityReplacementError{Kind: "release", FromMBID: "different"}
	_, handled, err := fetch.musicBrainzLookupIssue(persistence.ProviderRefreshTicket{CacheKey: "release-lookup:requested"}, cause)
	var replacement *musicbrainz.EntityReplacementError
	if !handled || err == nil || errors.As(err, &replacement) {
		t.Fatalf("mismatched replacement: handled=%v error=%v", handled, err)
	}
	facts := deliverydiagnostic.FactsOf(err)
	if facts.Reason != "invalid_response" || facts.Action != deliverydiagnostic.ActionDecodeResponse {
		t.Fatalf("mismatched replacement diagnostic = %+v", facts)
	}
}
