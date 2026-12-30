package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type editionDeltaFixture struct {
	t       *testing.T
	source  persistence.AutomaticFallbackProviderSource
	delta   *persistence.MusicBrainzEditionDelta
	readErr error
	reject  error
	reads   int
	calls   int
	acks    int
	reviews int
}

func (f *editionDeltaFixture) ReadyEditionDelta(context.Context, persistence.AutomaticFallbackProviderSource, time.Time) (*persistence.MusicBrainzEditionDelta, error) {
	f.reads++
	return f.delta, f.readErr
}

func (f *editionDeltaFixture) RecheckPublishedEditions(ctx context.Context, code string, id uuid.UUID, identity string, delta *persistence.MusicBrainzEditionDelta) error {
	f.calls++
	if ctx != f.t.Context() || code != "musicbrainz" || id != f.source.ID || identity != f.source.ConfigurationIdentity ||
		delta.Kind != f.delta.Kind || delta.ListMBID != f.delta.ListMBID || delta.Revision != f.delta.Revision || !slices.Equal(delta.Keys, []string{"first", "second"}) {
		return errors.New("wrong edition recheck context or candidates")
	}
	delta.Keys[0] = "changed by consumer"
	return f.reject
}

func (f *editionDeltaFixture) ReviewUnboundArtists(_ context.Context, source persistence.AutomaticFallbackProviderSource, delta persistence.MusicBrainzEditionDelta, _ persistence.PublishedChangeScorer) error {
	f.reviews++
	if source != f.source || delta.Kind != "artist" || delta.Keys[0] != "first" {
		return errors.New("wrong unbound artist delivery")
	}
	return nil
}

func (f *editionDeltaFixture) AcknowledgeEditionDelta(_ context.Context, source persistence.AutomaticFallbackProviderSource, delta persistence.MusicBrainzEditionDelta, _ persistence.PublishedChangeScorer) error {
	f.acks++
	if f.calls != 3 || source != f.source || delta.Kind != f.delta.Kind || delta.ListMBID != f.delta.ListMBID ||
		delta.Revision != f.delta.Revision || !slices.Equal(delta.Keys, []string{"first", "second"}) {
		return errors.New("wrong edition acknowledgement")
	}
	return nil
}

func TestDeliverEditionDelta(t *testing.T) {
	f := &editionDeltaFixture{t: t, source: persistence.AutomaticFallbackProviderSource{ID: uuid.New(), ConfigurationIdentity: "config"}}
	sweep := &MusicBrainzTTLSweep{}
	deliver := func(want error, reads, calls, acks int) {
		t.Helper()
		err := sweep.deliverEditionDelta(t.Context(), f, f.source, time.Unix(60, 0))
		if !errors.Is(err, want) || f.reads != reads || f.calls != calls || f.acks != acks {
			t.Fatalf("reads=%d calls=%d acks=%d err=%v", f.reads, f.calls, f.acks, err)
		}
	}
	deliver(nil, 0, 0, 0)
	sweep.Rechecker = f
	deliver(nil, 1, 0, 0)
	f.delta = &persistence.MusicBrainzEditionDelta{Kind: "release_group", ListMBID: uuid.NewString(), Revision: 2, Keys: []string{"first", "second"}}
	f.readErr = errors.New("read failed")
	deliver(f.readErr, 2, 0, 0)
	f.readErr = nil
	f.reject = errors.New("not accepted")
	deliver(f.reject, 3, 1, 0)
	f.reject = persistence.ErrMatchingRecordingCardsUnavailable
	deliver(nil, 4, 2, 0)
	f.reject = nil
	deliver(nil, 5, 3, 1)
	f.delta.Kind = "artist"
	f.reject = persistence.ErrEditionScoreBlocked
	deliver(nil, 6, 4, 1)
	if f.reviews != 1 {
		t.Fatalf("unbound reviews behind failed incumbent = %d", f.reviews)
	}
}
