package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingLocalHTTPRepository struct {
	intent    persistence.MatchingLocalIntent
	digest    string
	requestID uuid.UUID
	calls     int
}

func (r *matchingLocalHTTPRepository) ReadMatchingLocalSuggestionInput(context.Context, uuid.UUID, uuid.UUID) (persistence.MatchingLocalSuggestionInput, error) {
	return persistence.MatchingLocalSuggestionInput{}, nil
}

func (r *matchingLocalHTTPRepository) PreviewMatchingLocal(_ context.Context, group uuid.UUID, intent persistence.MatchingLocalIntent) (persistence.MatchingLocalPreview, error) {
	r.calls++
	r.intent = intent
	return persistence.MatchingLocalPreview{GroupID: group, GroupRevision: intent.ExpectedGroupRevision, PreviewDigest: "digest"}, nil
}
func (r *matchingLocalHTTPRepository) ConfirmMatchingLocal(_ context.Context, group uuid.UUID, intent persistence.MatchingLocalIntent, digest string, requestID uuid.UUID) (persistence.MatchingLocalPreview, error) {
	r.calls++
	r.intent, r.digest, r.requestID = intent, digest, requestID
	return persistence.MatchingLocalPreview{GroupID: group, GroupRevision: intent.ExpectedGroupRevision, PreviewDigest: digest}, nil
}
func TestMatchingLocalRoutesAcceptProviderReleaseAssignmentsAndReceiptIdentity(t *testing.T) {
	repository := &matchingLocalHTTPRepository{}
	service := service.NewMatchingLocalService(repository)
	router := chi.NewRouter()
	api := New(router)
	registerMatchingLocal(api, service)
	group, member, request, releaseID, trackID := uuid.New(), domain.MediaVariantID{2}, uuid.New(), uuid.New(), uuid.New()
	payload := map[string]any{"expected_group_revision": "r1", "expected_authority_revision": 0, "provider_release_id": releaseID.String(),
		"assignments": []any{map[string]any{"file_member_id": member.String(), "provider_track_id": trackID.String()}}}
	encoded, _ := json.Marshal(payload)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/incoming-groups/"+group.String()+"/matching/local/"+releaseID.String()+"/suggestions", nil))
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != "[]" || repository.calls != 0 {
		t.Fatalf("read-only suggestions: %d %s, writes=%d", response.Code, response.Body.String(), repository.calls)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/incoming-groups/"+group.String()+"/matching/local/preview", strings.NewReader(string(encoded))))
	if response.Code != http.StatusOK {
		t.Fatalf("preview status %d: %s", response.Code, response.Body.String())
	}
	if repository.calls != 1 || repository.intent.ProviderReleaseID != releaseID || len(repository.intent.Assignments) != 1 ||
		repository.intent.Assignments[0].ProviderTrackID != trackID || repository.intent.Assignments[0].FileMemberID != member {
		t.Fatalf("preview intent not forwarded: %+v", repository)
	}
	payload["preview_digest"], payload["request_id"] = "digest", request.String()
	encoded, _ = json.Marshal(payload)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/incoming-groups/"+group.String()+"/matching/local/confirm", strings.NewReader(string(encoded))))
	if response.Code != http.StatusOK {
		t.Fatalf("confirm status %d: %s", response.Code, response.Body.String())
	}
	if repository.calls != 2 || repository.digest != "digest" || repository.requestID != request {
		t.Fatalf("confirm identity not forwarded: %+v", repository)
	}
}
