package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingAcquisitionRepositoryFixture struct {
	snapshot        persistence.MatchingAcquisitionSnapshot
	phases          []persistence.MatchingAcquisitionPhase
	children        []int
	parked          []persistence.MatchingAcquisitionPhase
	artistResponses map[uuid.UUID]*persistence.MatchingArtistResponse
}

func (repository *matchingAcquisitionRepositoryFixture) GetMatchingArtistResponse(_ context.Context, _ uuid.UUID, requestID uuid.UUID) (*persistence.MatchingArtistResponse, error) {
	return repository.artistResponses[requestID], nil
}

// acceptArtistResponse registers the immutable accepted response named by a
// durable request identity. Tests seed it from the phase output that requested
// the child, never from a later provider cache read.
func (repository *matchingAcquisitionRepositoryFixture) acceptArtistResponse(requestID uuid.UUID, kind, cacheKey string, payload []byte) {
	if repository.artistResponses == nil {
		repository.artistResponses = make(map[uuid.UUID]*persistence.MatchingArtistResponse)
	}
	repository.artistResponses[requestID] = &persistence.MatchingArtistResponse{Kind: kind, CacheKey: cacheKey, Payload: payload}
}

func (repository *matchingAcquisitionRepositoryFixture) GetMatchingAcquisitionMetadataCapture(context.Context, uuid.UUID, string) ([]persistence.MatchingAcquisitionCapturedMember, string, bool, error) {
	return []persistence.MatchingAcquisitionCapturedMember{{MemberID: uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), Tags: json.RawMessage(`{"ALBUMARTIST":["Fixture Artist"]}`)}}, "fixture-capture-digest", true, nil
}

func (repository *matchingAcquisitionRepositoryFixture) ParkMatchingAcquisitionForDelivery(_ context.Context, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ int64, phase persistence.MatchingAcquisitionPhase) (bool, error) {
	repository.parked = append(repository.parked, phase)
	return true, nil
}

func (repository *matchingAcquisitionRepositoryFixture) GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error) {
	return repository.snapshot, true, nil
}

func (repository *matchingAcquisitionRepositoryFixture) AdvanceMatchingAcquisitionForDelivery(_ context.Context, _ persistence.RiverInserter, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ int64, phase persistence.MatchingAcquisitionPhase, children []persistence.MatchingProviderRequest) (bool, error) {
	repository.phases = append(repository.phases, phase)
	repository.children = append(repository.children, len(children))
	repository.snapshot.Revision, repository.snapshot.Phase = phase.Revision, phase.Phase
	repository.snapshot.Input, repository.snapshot.Output = phase.Input, phase.Output
	return true, nil
}

type matchingAcquisitionProviderFixture struct {
	prepared []persistence.Operation
}

func (provider *matchingAcquisitionProviderFixture) PrepareOperation(_ context.Context, kind, artist string, offset, limit int, _ bool) (*persistence.Operation, error) {
	var key string
	discography := kind == "artist_discography"
	switch kind {
	case "artist_lookup":
		key = "artist-lookup:" + artist
	case "recording_lookup":
		key = "recording-lookup:" + artist
	case "artist_discography":
		key = "artist-discography:" + artist
		kind = "artist_release_browse"
	default:
		return nil, fmt.Errorf("unexpected acquisition operation %q", kind)
	}
	operation := persistence.Operation{
		ID: uuid.New(), Kind: "provider_" + kind, State: "queued", ProviderCacheKey: &key,
		InputSnapshot: json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q,"offset":%d,"limit":%d,"discography":%t}`, artist, offset, limit, discography)),
	}
	provider.prepared = append(provider.prepared, operation)
	return &provider.prepared[len(provider.prepared)-1], nil
}

func TestMatchingAcquisitionCanonicalArtistUsesCardName(t *testing.T) {
	const artistID = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name       string
		searchName string
		cardName   string
		wantPark   bool
	}{
		{name: "search matches card does not", searchName: "Fixture Artist", cardName: "Different Performer", wantPark: true},
		{name: "search differs card matches", searchName: "Different Performer", cardName: "Fixture Artist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestID, runID := uuid.New(), uuid.New()
			key := "artist-search:0:100:artist"
			intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{
				OperationID: requestID, Kind: "provider_artist_search", CacheKey: key, Input: json.RawMessage(`{"query":"artist"}`),
			}}}
			repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
				Intent: intent, Phase: "admitted", Output: json.RawMessage(`{"canonical_mode":"canonical_artist_v1"}`),
			}}
			search, _ := json.Marshal(map[string]any{"artists": []map[string]string{{"id": artistID, "name": tc.searchName}}})
			repository.acceptArtistResponse(requestID, "provider_artist_search", key, search)
			provider := &matchingAcquisitionProviderFixture{}
			service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
			if _, _, err := service.AdvanceDelivery(context.Background(), runID, 1, 1, persistence.MatchingDeliveryClaim{}, 0); err != nil {
				t.Fatal(err)
			}
			if repository.snapshot.Phase != "artist_card_lookup" || len(provider.prepared) != 1 {
				t.Fatalf("expected artist card lookup, got phase %q and %d operations", repository.snapshot.Phase, len(provider.prepared))
			}
			child := provider.prepared[0]
			payload, _ := json.Marshal(map[string]string{"id": artistID, "name": tc.cardName, "sort-name": tc.cardName})
			repository.acceptArtistResponse(child.ID, "provider_artist_lookup", *child.ProviderCacheKey, payload)
			repository.artistResponses[child.ID].Canonical = &persistence.MatchingCanonicalDependencies{
				SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
				Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"},
				Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "artist", MBID: artistID, ContentRevision: 1}},
			}
			if _, _, err := service.AdvanceDelivery(context.Background(), runID, 1, 1, persistence.MatchingDeliveryClaim{}, 0); err != nil {
				t.Fatal(err)
			}
			if tc.wantPark {
				if len(repository.parked) != 1 || len(provider.prepared) != 1 {
					t.Fatalf("expected park without discography, got %d parks, %d operations", len(repository.parked), len(provider.prepared))
				}
			} else if repository.snapshot.Phase != persistence.MatchingAcquisitionArtistCatalogPage || len(provider.prepared) != 2 {
				t.Fatalf("expected discography, got phase %q and %d operations", repository.snapshot.Phase, len(provider.prepared))
			}
		})
	}
}

type matchingAcquisitionRiverFixture struct{}

func (matchingAcquisitionRiverFixture) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, nil
}

func TestAcceptedArtistResponseRequiresOwnedReceipt(t *testing.T) {
	runID, requestID := uuid.New(), uuid.New()
	key := "artist-search:0:100:artist"
	repository := &matchingAcquisitionRepositoryFixture{}
	service := NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
	legacy := persistence.MatchingAcquisitionIntent{SchemaVersion: 1}
	if _, err := service.acceptedArtistResponse(context.Background(), legacy, runID, requestID, "provider_artist_search", key); err == nil {
		t.Fatal("legacy acquisition used an unowned cache response")
	}
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2}
	payload := []byte(`{"artists":[]}`)
	repository.acceptArtistResponse(uuid.New(), "provider_artist_search", key, payload)
	if _, err := service.acceptedArtistResponse(context.Background(), intent, runID, requestID, "provider_artist_search", key); err == nil {
		t.Fatal("another request's receipt satisfied the requested response")
	}
	repository.acceptArtistResponse(requestID, "provider_artist_search", key, payload)
	service = NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
	if _, err := service.acceptedArtistResponse(context.Background(), intent, runID, requestID, "provider_artist_search", key); err != nil {
		t.Fatalf("owned receipt unavailable after restart: %v", err)
	}
}
