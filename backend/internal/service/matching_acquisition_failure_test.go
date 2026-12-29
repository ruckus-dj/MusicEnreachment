package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// TestMatchingAcquisitionFencesFailedProviderDependency verifies that a saved
// snapshot whose registered provider child settled with a terminal failure is
// fenced before any provider cache read, child preparation, or acquisition
// advance. The failed dependency must never be read as a successful step.
func TestMatchingAcquisitionFencesFailedProviderDependency(t *testing.T) {
	requestID := uuid.New()
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
		Revision: 1, Phase: "admitted", FailedProviderRequestID: &requestID,
	}}
	provider := &matchingAcquisitionProviderFixture{}
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})

	changed, acquired, err := acquisition.AdvanceDelivery(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}, 0)
	if changed || !acquired || !errors.Is(err, ErrMatchingAcquisitionProviderFailed) {
		t.Fatalf("failed dependency: changed=%t acquired=%t err=%v, want provider-failed sentinel", changed, acquired, err)
	}
	var failure MatchingAcquisitionDependencyFailure
	if !errors.As(err, &failure) || failure.RequestID != requestID {
		t.Fatalf("failed dependency: cause=%v err=%v, want request %s", failure.RequestID, err, requestID)
	}
	if len(repository.phases) != 0 || len(repository.children) != 0 || len(repository.parked) != 0 || len(provider.prepared) != 0 {
		t.Fatalf("failed dependency performed provider work: phases=%d children=%d parked=%d prepared=%d, want none",
			len(repository.phases), len(repository.children), len(repository.parked), len(provider.prepared))
	}

	for _, recording := range []bool{false, true} {
		missing := persistence.CurrentFallbackProviderFailure{Recording: recording}
		if finishFallbackAtDeadline(time.Time{}, missing) {
			t.Fatal("late provider failure triggered another read")
		}
		if got := currentFallbackProviderFacts(missing).Reason; got != "provider_result_missing" {
			t.Fatalf("missing fallback result (recording=%t): reason=%q", recording, got)
		}
		missing.RetryWindowExpired = true
		if !finishFallbackAtDeadline(time.Time{}, missing) {
			t.Fatal("expired acquisition did not request its final read")
		}
		if got := currentFallbackProviderFacts(missing).Reason; got != "retry_window_expired" {
			t.Fatalf("expired fallback window (recording=%t): reason=%q", recording, got)
		}
	}
	for _, cause := range []error{errors.New("read failed"), errors.New("dispatch failed"), context.Canceled} {
		if finishFallbackAtDeadline(time.Time{}, cause) {
			t.Fatalf("deadline masked %v", cause)
		}
	}
	if !finishFallbackAtDeadline(time.Time{}, persistence.CurrentFallbackInputMissing{}) {
		t.Fatal("missing card at cutoff bypassed final readiness check")
	}
}

func TestMatchingAcquisitionRejectsMalformedDiscography(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	repository, provider := matchingAcquisitionFailureCatalogFixture(artistID, []byte(`{"releases":[]}`))
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	changed, acquired, err := acquisition.AdvanceDelivery(t.Context(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}, 0)
	if changed || !acquired || !errors.Is(err, ErrInvalidMatchingAcquisitionResponse) {
		t.Fatalf("malformed discography: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
}

func TestMatchingAcquisitionWrongDiscographyKeyRequiresReplan(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	repository, provider := matchingAcquisitionFailureCatalogFixture(artistID, nil)
	var output map[string]any
	if err := json.Unmarshal(repository.snapshot.Output, &output); err != nil {
		t.Fatal(err)
	}
	output["next_cache_key"] = "artist-discography:" + uuid.NewString()
	repository.snapshot.Output, _ = json.Marshal(output)
	service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	changed, acquired, err := service.AdvanceDelivery(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}, 0)
	if changed || !acquired || !errors.Is(err, ErrMatchingAcquisitionReceiptMissing) || len(provider.prepared) != 0 {
		t.Fatalf("wrong discography key: changed=%t acquired=%t err=%v prepared=%d", changed, acquired, err, len(provider.prepared))
	}
}

func matchingAcquisitionFailureCatalogFixture(artistID string, payload []byte) (*matchingAcquisitionRepositoryFixture, *matchingAcquisitionProviderFixture) {
	cacheKey := "artist-discography:" + artistID
	output := map[string]any{
		"canonical_mode":  "canonical_artist_v1",
		"artist_mbid":     artistID,
		"next_offset":     0,
		"complete":        false,
		"next_request_id": uuid.New(),
		"next_cache_key":  cacheKey,
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		panic(err)
	}
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
		Intent:   persistence.MatchingAcquisitionIntent{SchemaVersion: 2},
		Revision: 2,
		Phase:    persistence.MatchingAcquisitionArtistCatalogPage,
		Input:    json.RawMessage(fmt.Sprintf(`{"artist_mbid":%q,"offset":0,"limit":%d}`, artistID, mbcatalog.ArtistDiscographyPageSize)),
		Output:   encoded,
	}}
	provider := &matchingAcquisitionProviderFixture{}
	repository.acceptArtistResponse(output["next_request_id"].(uuid.UUID), "provider_artist_release_browse", cacheKey, payload)
	return repository, provider
}

type deliveryAcquisitionRepository struct {
	*matchingAcquisitionRepositoryFixture
	current bool
}

func (repository *deliveryAcquisitionRepository) IsMatchingDeliveryCurrent(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error) {
	return repository.current, nil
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
			repository := &deliveryAcquisitionRepository{
				matchingAcquisitionRepositoryFixture: &matchingAcquisitionRepositoryFixture{
					snapshot: persistence.MatchingAcquisitionSnapshot{Intent: intent, Revision: 1, Phase: "unsupported_phase"},
				},
				current: test.current,
			}
			service := NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
			changed, acquired, err := service.AdvanceDelivery(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}, 0)
			if changed || !acquired || (err != nil) != test.wantError {
				t.Fatalf("AdvanceDelivery() = %t, %t, %v; want false, true, error=%t", changed, acquired, err, test.wantError)
			}
			if test.wantError && err.Error() != "matching acquisition phase is unsupported" {
				t.Fatalf("AdvanceDelivery() error = %v, want unsupported phase error", err)
			}
		})
	}
}
