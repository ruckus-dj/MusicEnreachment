package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type manualRecordingHTTPRepository struct {
	manualMatchingHTTPRepository
	prepare bool
	calls   int
}

func (repository *manualRecordingHTTPRepository) MatchingManualRecordingData(_ context.Context, groupID uuid.UUID, revision string, releaseID uuid.UUID, prepare bool) (persistence.MatchingManualRecordingReadiness, error) {
	repository.record(groupID, revision, releaseID, nil)
	repository.prepare = prepare
	repository.calls++
	if repository.err != nil {
		return persistence.MatchingManualRecordingReadiness{}, repository.err
	}
	state := "incomplete"
	if prepare {
		state = "pending"
	}
	return persistence.MatchingManualRecordingReadiness{State: state, MissingRecordingIDs: []string{"dddddddd-dddd-4ddd-8ddd-dddddddddddd"}}, nil
}

func TestMatchingManualSelectedEditionRecordingRoutes(t *testing.T) {
	repository := &manualRecordingHTTPRepository{}
	handler := HandlerWithDependencies(Dependencies{MatchingManual: service.NewMatchingManualService(repository)})
	group, release := uuid.New(), uuid.New()
	const revision = "evaluation revision"
	path := "/incoming-groups/" + group.String() + "/matching/selected-edition-recordings"
	query := url.Values{"expected_evaluation_revision": {revision}, "provider_release_id": {release.String()}}
	body := `{"expected_evaluation_revision":"` + revision + `","provider_release_id":"` + release.String() + `"}`
	for i, test := range []struct {
		method, target, body, state string
		prepare                     bool
	}{
		{http.MethodGet, path + "?" + query.Encode(), "", "incomplete", false},
		{http.MethodPost, path, body, "pending", true},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(test.method, test.target, strings.NewReader(test.body)))
		var result service.MatchingManualRecordingReadiness
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
			result.State != test.state || len(result.MissingRecordingIDs) != 1 {
			t.Fatalf("%s: status=%d headers=%+v body=%s", test.method, response.Code, response.Header(), response.Body)
		}
		if repository.calls != i+1 || repository.prepare != test.prepare || repository.groupID != group || repository.revision != revision ||
			repository.releaseID != release || repository.previewCalls != 0 || repository.confirmCalls != 0 {
			t.Fatalf("%s did not dispatch the exact recovery intent: %+v", test.method, repository)
		}
	}

	repository.err = persistence.ErrMatchingManualRecordingLayout
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	if refused.Code != http.StatusConflict || !strings.Contains(refused.Body.String(), "complete current layout") {
		t.Fatalf("refusal status=%d body=%s", refused.Code, refused.Body)
	}
}
