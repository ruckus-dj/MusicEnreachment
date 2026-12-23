package service

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type retrievalAcquisitionRepository struct {
	*matchingAcquisitionRepositoryFixture
	current *bool
}

func (repository *retrievalAcquisitionRepository) IsMatchingDeliveryCurrent(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error) {
	return repository.current == nil || *repository.current, nil
}

func TestMatchingDiscographyPreservesRankingHints(t *testing.T) {
	artistID, releaseID := uuid.NewString(), uuid.NewString()
	catalog := persistence.ArtistDiscographySnapshot{
		Key:         persistence.ArtistDiscographyKey{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config", ArtistMBID: artistID},
		ReleaseKeys: []string{releaseID},
		ReleaseHints: []persistence.ArtistDiscographyReleaseHint{{ReleaseID: releaseID, Title: "Title", Disambiguation: "Edition",
			Date: "2001", ArtistCredit: "Artist & Other", ArtistCredits: []string{"Artist", "Other"}, CatalogNumbers: []string{"CAT"}}},
		ContentRevision: 3, LastVerifiedAt: time.Now(),
	}
	payload, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	_, candidates, err := parseMatchingDiscography(payload, artistID)
	if err != nil {
		t.Fatal(err)
	}
	want := MatchingRetrievalCandidate{ID: releaseID, Title: "Title", Disambiguation: "Edition", Date: "2001",
		ArtistCredit: "Artist & Other", ArtistCredits: []string{"Artist", "Other"}, CatalogNumbers: []string{"CAT"}}
	if !reflect.DeepEqual(candidates[releaseID], want) {
		t.Fatalf("candidate = %+v, want %+v", candidates[releaseID], want)
	}
}

func TestMatchingAcquisitionUnsupportedPhaseIgnoresStaleDeliveryOnly(t *testing.T) {
	for _, test := range []struct {
		name      string
		current   bool
		wantError bool
	}{
		{name: "stale delivery", current: false},
		{name: "active delivery", current: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2}
			repository := &retrievalAcquisitionRepository{
				matchingAcquisitionRepositoryFixture: &matchingAcquisitionRepositoryFixture{
					snapshot: persistence.MatchingAcquisitionSnapshot{Intent: intent, Revision: 1, Phase: "unsupported_phase"},
				},
				current: &test.current,
			}
			service := NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
			changed, acquired, err := service.Advance(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1})
			if changed || !acquired || (err != nil) != test.wantError {
				t.Fatalf("Advance() = %t, %t, %v; want false, true, error=%t", changed, acquired, err, test.wantError)
			}
			if test.wantError && err.Error() != "matching acquisition phase is unsupported" {
				t.Fatalf("Advance() error = %v, want unsupported phase error", err)
			}
		})
	}
}
