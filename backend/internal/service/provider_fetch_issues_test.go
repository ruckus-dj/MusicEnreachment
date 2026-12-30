package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMusicBrainzLookupIssueDoesNotExposeMismatchedReplacement(t *testing.T) {
	t.Parallel()

	now := time.Now()
	fetch := ProviderFetchService{now: func() time.Time { return now }}
	t.Run("disabled catalog pauses the same delivery", func(t *testing.T) {
		for _, released := range []bool{true, false} {
			calls := 0
			err := fetch.pauseMusicBrainzDelivery(t.Context(), func(ctx context.Context, retryAt time.Time) (bool, error) {
				if ctx.Err() != nil || !retryAt.Equal(now.Add(time.Second)) {
					t.Fatalf("invalid release deadline %v", retryAt)
				}
				calls++
				if calls == 1 {
					return false, errors.New("transient journal failure")
				}
				return released, nil
			})
			var snooze *river.JobSnoozeError
			if calls != 2 || errors.As(err, &snooze) != released || released && snooze.Duration != time.Second ||
				!released && !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
				t.Fatalf("released=%t: %v", released, err)
			}
		}
	})
	cause := &musicbrainz.EntityReplacementError{Kind: "release", FromMBID: "different"}
	_, handled, err := fetch.musicBrainzLookupIssue(t.Context(), persistence.ProviderRefreshTicket{CacheKey: "release-lookup:requested"}, cause)
	var replacement *musicbrainz.EntityReplacementError
	if !handled || err == nil || errors.As(err, &replacement) {
		t.Fatalf("mismatched replacement: handled=%v error=%v", handled, err)
	}
	facts := deliverydiagnostic.FactsOf(err)
	if facts.Reason != "invalid_response" || facts.Action != deliverydiagnostic.ActionDecodeResponse {
		t.Fatalf("mismatched replacement diagnostic = %+v", facts)
	}
}
