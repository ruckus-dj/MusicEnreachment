package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestSelectCanonicalArtistReview(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	artist := "00000000-0000-0000-0000-000000000001"
	data := persistence.MatchingCanonicalData{
		Dependencies: persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         scope,
			Discographies: []persistence.MatchingCanonicalDiscographyRef{{ArtistMBID: artist, ContentRevision: 1}},
		},
		Discographies: []persistence.ArtistDiscographySnapshot{{
			Key:             persistence.ArtistDiscographyKey{ProviderSourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity, ArtistMBID: artist},
			ContentRevision: 1, LastVerifiedAt: time.Now(),
		}},
	}
	data.Entities = append(data.Entities, canonicalShortlistEntity("artist", artist, `{"name":"Artist"}`))
	for i := 2; i <= 12; i++ {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		title := "Other"
		if i == 12 {
			title = "Best"
		}
		data.Discographies[0].ReleaseKeys = append(data.Discographies[0].ReleaseKeys, id)
		data.Entities = append(data.Entities, canonicalShortlistEntity("release", id, fmt.Sprintf(`{"title":%q}`, title)))
	}
	for _, entity := range data.Entities {
		data.Dependencies.Entities = append(data.Dependencies.Entities, entity.Ref)
	}
	captured := []persistence.MatchingAcquisitionCapturedMember{{MemberID: uuid.New(), Tags: []byte(`{"ALBUM":["Best"]}`)}}
	selection, err := selectCanonicalArtistReview(data, scope, artist, captured)
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.ReleaseIDs) != 10 || selection.ReleaseIDs[0] != "00000000-0000-0000-0000-000000000012" {
		t.Fatalf("unexpected selection: %v", selection.ReleaseIDs)
	}
	if len(selection.Dependencies.Entities) != 12 {
		t.Fatal("selection must retain every header dependency, not just the shortlist")
	}
	data.Entities = data.Entities[:len(data.Entities)-1]
	if _, err := selectCanonicalArtistReview(data, scope, artist, captured); err == nil {
		t.Fatal("missing header accepted")
	}
}
