package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingLocalCreateBody struct {
	RequestID                 uuid.UUID                          `json:"request_id"`
	ExpectedGroupRevision     string                             `json:"expected_group_revision"`
	ExpectedAuthorityRevision int64                              `json:"expected_authority_revision" minimum:"0"`
	Title                     string                             `json:"title"`
	ReleaseGroupTitle         string                             `json:"release_group_title"`
	Artist                    string                             `json:"artist"`
	PrimaryType               *string                            `json:"release_group_primary_type,omitempty"`
	SecondaryTypes            []string                           `json:"release_group_secondary_types,omitempty"`
	Language                  *string                            `json:"language,omitempty"`
	Script                    *string                            `json:"script,omitempty"`
	Genres                    []service.GenreCatalogItem         `json:"genres,omitempty"`
	Edition                   *localProviderEditionInput         `json:"edition,omitempty"`
	Tracks                    []service.MatchingLocalCreateTrack `json:"tracks" minItems:"1" nullable:"false"`
}

type matchingLocalCreateInput struct {
	GroupID uuid.UUID               `path:"group_id"`
	Body    matchingLocalCreateBody `json:"body"`
}

func matchingLocalCreateOperation() huma.Operation {
	return huma.Operation{
		OperationID: "create-incoming-group-local-release", Method: http.MethodPost,
		Path: "/incoming-groups/{group_id}/matching/local/create", Tags: []string{"Sources"},
		Summary: "Create a Local release and confirm all file assignments",
		Errors:  []int{http.StatusConflict, http.StatusUnprocessableEntity, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}
}

func matchingLocalCreateHandler(local service.MatchingLocalCreateService) func(context.Context, *matchingLocalCreateInput) (*matchingLocalOutput, error) {
	return func(ctx context.Context, input *matchingLocalCreateInput) (*matchingLocalOutput, error) {
		if local.Repository == nil {
			return nil, huma.Error503ServiceUnavailable("local matching is unavailable")
		}
		body := input.Body
		result, err := local.Create(ctx, input.GroupID, service.MatchingLocalCreateIntent{
			RequestID: body.RequestID, ExpectedGroupRevision: body.ExpectedGroupRevision,
			ExpectedAuthorityRevision: body.ExpectedAuthorityRevision, Artist: body.Artist, Tracks: body.Tracks,
			Release: localProviderWriteItem(localProviderWrite{
				Title: body.Title, ReleaseGroupTitle: body.ReleaseGroupTitle, PrimaryType: body.PrimaryType,
				SecondaryTypes: body.SecondaryTypes, Language: body.Language, Script: body.Script,
				Genres: body.Genres, Edition: body.Edition,
			}),
		})
		if err != nil {
			return nil, matchingLocalHTTPError(err)
		}
		return &matchingLocalOutput{Body: result}, nil
	}
}
