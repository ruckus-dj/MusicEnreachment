package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type enrichmentDispatchFixture struct {
	endpoint string
	identity string
	source   persistence.ProviderSource
	limit    int
	err      error
}

func (fixture *enrichmentDispatchFixture) ResolveMusicBrainzSource(_ context.Context, endpoint, identity string) (persistence.ProviderSource, error) {
	fixture.endpoint, fixture.identity = endpoint, identity
	return fixture.source, fixture.err
}

func (fixture *enrichmentDispatchFixture) DispatchMusicBrainzEnrichmentPage(_ context.Context, _ persistence.RiverInserter, source persistence.ProviderSource, limit int) (int, error) {
	fixture.source, fixture.limit = source, limit
	return 0, nil
}

func TestProviderEnrichmentDispatcherPinsCurrentSource(t *testing.T) {
	identity := uuid.NewString()
	store := &providerFactoryStore{values: map[string]string{
		settings.MusicBrainzModeKey: "public", settings.MusicBrainzConfigIdentityKey: identity,
	}}
	fixture := &enrichmentDispatchFixture{source: persistence.ProviderSource{ID: uuid.New()}}
	dispatcher := service.NewProviderEnrichmentDispatcher(settings.New(store, nil), fixture, nil)
	if err := dispatcher.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fixture.endpoint != musicbrainz.OfficialEndpoint || fixture.identity != identity || fixture.limit != 64 {
		t.Fatalf("dispatch endpoint=%q identity=%q limit=%d", fixture.endpoint, fixture.identity, fixture.limit)
	}
}

func TestProviderEnrichmentDispatcherMissingConfiguration(t *testing.T) {
	store := &providerFactoryStore{values: map[string]string{}}
	fixture := &enrichmentDispatchFixture{err: errors.New("must not resolve")}
	dispatcher := service.NewProviderEnrichmentDispatcher(settings.New(store, nil), fixture, nil)
	if err := dispatcher.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fixture.identity != "" || fixture.limit != 0 {
		t.Fatal("dispatched without a saved configuration")
	}
}
