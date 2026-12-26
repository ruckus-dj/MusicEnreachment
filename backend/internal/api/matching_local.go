package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingLocalPreviewBody struct {
	ProviderReleaseID         uuid.UUID                         `json:"provider_release_id"`
	ExpectedGroupRevision     string                            `json:"expected_group_revision"`
	ExpectedAuthorityRevision int64                             `json:"expected_authority_revision"`
	Assignments               []service.MatchingLocalAssignment `json:"assignments"`
}

type matchingLocalConfirmBody struct {
	ProviderReleaseID         uuid.UUID                         `json:"provider_release_id"`
	ExpectedGroupRevision     string                            `json:"expected_group_revision"`
	ExpectedAuthorityRevision int64                             `json:"expected_authority_revision"`
	Assignments               []service.MatchingLocalAssignment `json:"assignments"`
	PreviewDigest             string                            `json:"preview_digest"`
	RequestID                 uuid.UUID                         `json:"request_id"`
}

type matchingLocalPreviewInput struct {
	GroupID uuid.UUID                `path:"group_id"`
	Body    matchingLocalPreviewBody `json:"body"`
}

type matchingLocalConfirmInput struct {
	GroupID uuid.UUID                `path:"group_id"`
	Body    matchingLocalConfirmBody `json:"body"`
}

type matchingLocalSuggestionsInput struct {
	GroupID   uuid.UUID `path:"group_id"`
	ReleaseID uuid.UUID `path:"release_id"`
}

type matchingLocalSuggestionsOutput struct {
	Body []service.MatchingReviewTrackAssignment `nullable:"false"`
}

type matchingLocalOutput struct{ Body service.MatchingLocalPreview }

func registerMatchingLocal(api huma.API, local *service.MatchingLocalService) {
	huma.Register(api, huma.Operation{OperationID: "get-incoming-group-local-matching-suggestions", Method: http.MethodGet,
		Path: "/incoming-groups/{group_id}/matching/local/{release_id}/suggestions", Summary: "Suggest file assignments for a selected Local release", Tags: []string{"Sources"}},
		func(ctx context.Context, input *matchingLocalSuggestionsInput) (*matchingLocalSuggestionsOutput, error) {
			if local == nil {
				return nil, huma.Error503ServiceUnavailable("local matching is unavailable")
			}
			result, err := local.Suggestions(ctx, input.GroupID, input.ReleaseID)
			if err != nil {
				return nil, matchingLocalHTTPError(err)
			}
			return &matchingLocalSuggestionsOutput{Body: result}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "preview-incoming-group-local-matching", Method: http.MethodPost,
		Path: "/incoming-groups/{group_id}/matching/local/preview", Summary: "Preview an explicit local release for an incoming group", Tags: []string{"Sources"}},
		func(ctx context.Context, input *matchingLocalPreviewInput) (*matchingLocalOutput, error) {
			if local == nil {
				return nil, huma.Error503ServiceUnavailable("local matching is unavailable")
			}
			result, err := local.Preview(ctx, input.GroupID, localMatchingIntent(input.Body))
			if err != nil {
				return nil, matchingLocalHTTPError(err)
			}
			return &matchingLocalOutput{Body: result}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "confirm-incoming-group-local-matching", Method: http.MethodPost,
		Path: "/incoming-groups/{group_id}/matching/local/confirm", Summary: "Confirm an explicit local release for an incoming group", Tags: []string{"Sources"}},
		func(ctx context.Context, input *matchingLocalConfirmInput) (*matchingLocalOutput, error) {
			if local == nil {
				return nil, huma.Error503ServiceUnavailable("local matching is unavailable")
			}
			result, err := local.Confirm(ctx, input.GroupID, localMatchingIntent(matchingLocalPreviewBody{
				ExpectedGroupRevision: input.Body.ExpectedGroupRevision, ExpectedAuthorityRevision: input.Body.ExpectedAuthorityRevision,
				ProviderReleaseID: input.Body.ProviderReleaseID, Assignments: input.Body.Assignments,
			}), input.Body.PreviewDigest, input.Body.RequestID)
			if err != nil {
				return nil, matchingLocalHTTPError(err)
			}
			return &matchingLocalOutput{Body: result}, nil
		})
}

func localMatchingIntent(body matchingLocalPreviewBody) service.MatchingLocalIntent {
	return service.MatchingLocalIntent{ExpectedGroupRevision: body.ExpectedGroupRevision, ExpectedAuthorityRevision: body.ExpectedAuthorityRevision,
		ProviderReleaseID: body.ProviderReleaseID, Assignments: body.Assignments}
}

func matchingLocalHTTPError(err error) error {
	switch {
	case errors.Is(err, service.ErrMatchingLocalInvalid):
		return huma.Error422UnprocessableEntity("invalid local matching request")
	case errors.Is(err, service.ErrMatchingLocalConflict):
		return huma.Error409Conflict("incoming group or matching authority changed")
	default:
		return huma.Error500InternalServerError("local matching failed")
	}
}
