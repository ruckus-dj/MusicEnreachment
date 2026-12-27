package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingReviewHTTPReader struct {
	snapshot   *persistence.IncomingMatchReviewSnapshot
	release    catalogdb.MatchingRelease
	calls      int
	inputCalls int
}

func (reader *matchingReviewHTTPReader) GetReviewSnapshot(context.Context, uuid.UUID) (*persistence.IncomingMatchReviewSnapshot, error) {
	reader.calls++
	return reader.snapshot, nil
}

func (reader *matchingReviewHTTPReader) ReadMatchingReviewInputs(context.Context, uuid.UUID, string, []string, []string) ([]persistence.IncomingGroupingCapture, persistence.ProviderMatchingSnapshot, error) {
	reader.inputCalls++
	return []persistence.IncomingGroupingCapture{{
		VariantID: &reader.snapshot.Members[0], CaptureAnalysisID: new(uuid.New()), Ready: true, Fingerprint: new("fp"),
		ProbeResult: json.RawMessage(`{"format":{"duration":"180"},"streams":[{"codec_type":"audio"}]}`),
		Tags:        json.RawMessage(`{}`), AcoustIDScores: map[string]float64{"recording": .8125},
	}}, persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{reader.release}}, nil
}

func TestMatchingReviewRegisteredRouteReadsSavedSnapshotAndValidatesGroupID(t *testing.T) {
	groupID, memberID, trackID := uuid.New(), domain.MediaVariantID{2}, uuid.New()
	releaseID := uuid.New()
	proposal, err := json.Marshal(map[string]any{
		"review_proposal": map[string]any{"version": 1, "group_id": groupID, "files": []any{map[string]any{
			"file_member_id": memberID, "raw_tags": map[string][]string{}, "diagnostics": []any{},
		}}, "releases": []any{map[string]any{
			"provider_release_id": releaseID, "release_id": "release", "title": "Album", "tracklist_complete": true,
			"positions": []any{map[string]any{"track_id": trackID, "medium": 1, "position": 1, "recording_id": "recording"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := &matchingReviewHTTPReader{snapshot: &persistence.IncomingMatchReviewSnapshot{
		Header:  &persistence.IncomingMatchEvaluationHeader{EvaluationRevision: "saved-revision", EvaluationEvidence: proposal},
		Members: []domain.MediaVariantID{memberID},
		AutomaticHistory: &persistence.IncomingMatchAutomaticHistory{
			Revision: "older-automatic-revision", Status: "no_results",
			Stages: []persistence.IncomingMatchAutomaticStage{
				{Stage: "artist", Query: `artist:"Fixture Artist"`, Count: new(0), Reason: "artist_search_no_results"},
			},
		},
	}, release: catalogdb.MatchingRelease{
		ID: releaseID, ProviderKey: "release", Name: "Album", Complete: true,
		Tracks: []catalogdb.MatchingReleaseTrack{{ID: trackID, Medium: 1, Position: 1, RecordingProviderKey: "recording", RecordingTitle: "Song"}},
	}}
	handler := HandlerWithDependencies(Dependencies{MatchingReview: service.NewMatchingReviewService(reader)})

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/incoming-groups/"+groupID.String()+"/matching", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET matching status = %d, body: %s", response.Code, response.Body.String())
	}
	for _, expected := range []string{
		`"evaluation_revision":"saved-revision"`, `"release_confidence":0.875,`, `"assignment_confidence":0.8125}`,
		`"automatic_history":{"revision":"older-automatic-revision","status":"no_results","stages":[`,
		`"stage":"artist","query":"artist:\"Fixture Artist\"","count":0,"reason":"artist_search_no_results"`,
	} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("response missing %s: %s", expected, response.Body.String())
		}
	}
	if reader.calls != 1 || reader.inputCalls != 1 {
		t.Fatalf("snapshot/input reads = %d/%d, want 1/1", reader.calls, reader.inputCalls)
	}

	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, httptest.NewRequest(http.MethodGet, "/incoming-groups/not-a-uuid/matching", nil))
	if invalid.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid group ID status = %d, want Huma validation status 422; body: %s", invalid.Code, invalid.Body.String())
	}
	if reader.calls != 1 || reader.inputCalls != 1 {
		t.Fatalf("invalid group ID reached repository: snapshot/input reads = %d/%d", reader.calls, reader.inputCalls)
	}
}
