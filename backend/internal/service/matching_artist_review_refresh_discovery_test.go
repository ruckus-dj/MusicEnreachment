package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestArtistReviewDependenciesIgnoreDiscoveryCache(t *testing.T) {
	sourceID, providerID := uuid.New(), uuid.New()
	revision := "old discovery"
	fence := persistence.IncomingMatchProviderFence{
		ProviderSourceID: sourceID, ProviderID: providerID, Namespace: "musicbrainz",
		Endpoint: "endpoint", ConfigurationIdentity: "config", AcceptedProjectionRevision: "projection",
		CacheRevisions: map[string]*string{"artist-search:0:1:test": &revision},
	}
	snapshot := persistence.ProviderMatchingSnapshot{
		Source: persistence.ProviderSource{
			ID: sourceID, ProviderID: providerID, Namespace: "musicbrainz",
			Endpoint: "endpoint", ConfigurationIdentity: "config",
		},
		AcceptedProjectionRevision: "projection",
	}
	same, unchanged := artistReviewProviderDependencies(fence, snapshot)
	if !same || !unchanged {
		t.Fatalf("discovery is not a cache dependency: same=%v unchanged=%v", same, unchanged)
	}
}
