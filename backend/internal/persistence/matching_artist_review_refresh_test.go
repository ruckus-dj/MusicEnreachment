package persistence

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
)

func TestArtistMatchingReviewProviderDriftKeepsTheTenReleaseScope(t *testing.T) {
	previous := IncomingMatchProviderFence{
		ProviderID: uuid.New(), ProviderSourceID: uuid.New(),
		Namespace: "musicbrainz", Endpoint: "https://musicbrainz.org",
		ConfigurationIdentity: "saved", AcceptedProjectionRevision: "before",
		CacheRevisions: make(map[string]*string),
	}
	next := previous
	next.CacheRevisions = make(map[string]*string)
	for index := range 10 {
		release := uuid.NewString()
		key := "release-lookup:" + release
		previous.ReleaseKeys = append(previous.ReleaseKeys, release)
		revision := fmt.Sprintf("revision-%d", index)
		previous.CacheRevisions[key] = &revision
		next.CacheRevisions[key] = &revision
		if index == 1 || index == 8 {
			fresh := revision + "-refreshed"
			next.CacheRevisions[key] = &fresh
		}
	}
	next.ReleaseKeys = append([]string(nil), previous.ReleaseKeys...)
	if drifted, err := artistMatchingReviewProviderDrifted(previous, next); err != nil || !drifted {
		t.Fatalf("two changed lookups: drifted=%v, error=%v", drifted, err)
	}
	if drifted, err := artistMatchingReviewProviderDrifted(next, next); err != nil || drifted {
		t.Fatalf("rebased lookup fence: drifted=%v, error=%v", drifted, err)
	}
	next.ReleaseKeys[1] = uuid.NewString()
	if drifted, err := artistMatchingReviewProviderDrifted(previous, next); err != nil || !drifted {
		t.Fatalf("changed shortlist must be treated as drift: drifted=%v err=%v", drifted, err)
	}
}

func TestCanonicalArtistReviewMembership(t *testing.T) {
	artist, first, second, outsider := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	deps := MatchingCanonicalDependencies{Entities: []MatchingCanonicalEntityRef{
		{Kind: "artist", MBID: artist, ContentRevision: 1},
		{Kind: "release", MBID: first, ContentRevision: 1},
		{Kind: "release", MBID: second, ContentRevision: 1},
	}}
	for _, tc := range []struct {
		name     string
		ids      []string
		selected []string
		deps     MatchingCanonicalDependencies
		valid    bool
	}{
		{"new current selection", []string{first, second}, []string{second}, deps, true},
		{"outside membership", []string{first, second}, []string{outsider}, deps, false},
		{"missing header", []string{first, second, outsider}, []string{second}, deps, false},
		{"duplicate membership", []string{first, first}, []string{first}, deps, false},
		{"missing artist", []string{first, second}, []string{first}, MatchingCanonicalDependencies{Entities: deps.Entities[1:]}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCanonicalArtistReviewMembership(artist, tc.ids, tc.deps, tc.selected)
			if (err == nil) != tc.valid {
				t.Fatalf("got error %v, valid %v", err, tc.valid)
			}
		})
	}
}
