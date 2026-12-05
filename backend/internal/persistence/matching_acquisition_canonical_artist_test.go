package persistence

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

type canonicalArtistTestArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
	Discography bool      `json:"discography,omitempty"`
}

func (canonicalArtistTestArgs) Kind() string { return "provider_fetch_v1" }

func TestCanonicalArtistLookupChild(t *testing.T) {
	artist := uuid.NewString()
	source := matchingAcquisitionSourceFence{SourceID: uuid.New(), ProviderID: uuid.New(), Identity: "config", Endpoint: "endpoint"}
	id := uuid.New()
	key := "artist-lookup:" + artist
	op := &Operation{ID: id, Kind: "provider_artist_lookup", State: "queued", ProviderSourceID: &source.SourceID,
		ProviderID: &source.ProviderID, ProviderConfigurationIdentity: &source.Identity, ProviderEndpoint: source.Endpoint,
		ProviderCacheKey: &key, InputSnapshot: json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q}`, artist))}
	phase := MatchingAcquisitionPhase{Input: json.RawMessage(fmt.Sprintf(`{"artist_mbid":%q}`, artist)),
		Output: json.RawMessage(fmt.Sprintf(`{"canonical_mode":"canonical_artist_v1","artist_mbid":%q,"next_request_id":%q,"next_cache_key":%q}`, artist, id, key))}
	children := []MatchingProviderRequest{{Operation: op, Args: canonicalArtistTestArgs{OperationID: id}}}
	if err := validateCanonicalArtistLookupChild(children, source, phase); err != nil {
		t.Fatal(err)
	}
	children[0].Args = canonicalArtistTestArgs{OperationID: uuid.New()}
	if err := validateCanonicalArtistLookupChild(children, source, phase); err == nil {
		t.Fatal("foreign River operation accepted")
	}
}

func TestCanonicalArtistSearchUsesTopIdentityNotName(t *testing.T) {
	id := uuid.NewString()
	payload := json.RawMessage(fmt.Sprintf(`{"artists":[{"id":%q,"name":null},{"id":%q,"name":"other"}]}`, id, uuid.NewString()))
	output := json.RawMessage(fmt.Sprintf(`{"artist_mbid":%q}`, id))
	if !responseIsTopArtist(payload, output) {
		t.Fatal("top artist identity should not depend on search name")
	}
}
