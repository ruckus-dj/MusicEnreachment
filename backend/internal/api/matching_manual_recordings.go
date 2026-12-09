package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingManualRecordingBody struct {
	ExpectedEvaluationRevision string    `json:"expected_evaluation_revision" minLength:"1"`
	ProviderReleaseID          uuid.UUID `json:"provider_release_id"`
}

type matchingManualRecordingPrepareInput struct {
	GroupID uuid.UUID `path:"group_id"`
	Body    matchingManualRecordingBody
}

type matchingManualRecordingStatusInput struct {
	GroupID                    uuid.UUID `path:"group_id"`
	ExpectedEvaluationRevision string    `query:"expected_evaluation_revision" required:"true" minLength:"1"`
	ProviderReleaseID          uuid.UUID `query:"provider_release_id" required:"true"`
}

type matchingManualRecordingOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         service.MatchingManualRecordingReadiness
}

func registerMatchingManualRecordings(api huma.API, manual *service.MatchingManualService) {
	const path = "/incoming-groups/{group_id}/matching/selected-edition-recordings"
	huma.Register(api, huma.Operation{OperationID: "prepare-incoming-group-matching-selected-edition-recordings", Method: http.MethodPost,
		Path: path, Summary: "Load missing recordings for the selected fallback edition", Tags: []string{"Sources"},
		Errors: []int{http.StatusConflict, http.StatusServiceUnavailable}},
		func(ctx context.Context, input *matchingManualRecordingPrepareInput) (*matchingManualRecordingOutput, error) {
			return matchingManualRecordingResponse(manual.SelectedEditionRecordingData(ctx, input.GroupID, input.Body.ExpectedEvaluationRevision, input.Body.ProviderReleaseID, true))
		})
	huma.Register(api, huma.Operation{OperationID: "get-incoming-group-matching-selected-edition-recordings", Method: http.MethodGet,
		Path: path, Summary: "Read live recording readiness for the selected fallback edition", Tags: []string{"Sources"},
		Errors: []int{http.StatusConflict, http.StatusServiceUnavailable}},
		func(ctx context.Context, input *matchingManualRecordingStatusInput) (*matchingManualRecordingOutput, error) {
			return matchingManualRecordingResponse(manual.SelectedEditionRecordingData(ctx, input.GroupID, input.ExpectedEvaluationRevision, input.ProviderReleaseID, false))
		})
}

func matchingManualRecordingResponse(result service.MatchingManualRecordingReadiness, err error) (*matchingManualRecordingOutput, error) {
	switch {
	case err == nil:
		return &matchingManualRecordingOutput{CacheControl: "no-store", Body: result}, nil
	case errors.Is(err, service.ErrMatchingManualRecordingRefused):
		return nil, huma.Error409Conflict(err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return nil, huma.Error503ServiceUnavailable("recording readiness could not be checked in time; retry the selected edition")
	case errors.Is(err, service.ErrMatchingManualRecordingUnavailable):
		return nil, huma.Error503ServiceUnavailable("selected edition recording recovery is unavailable")
	default:
		return nil, matchingManualHTTPError(err)
	}
}
