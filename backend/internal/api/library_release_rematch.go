package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type libraryReleaseRematchSelection struct {
	OldMBID    uuid.UUID `json:"old_mbid"`
	TargetMBID uuid.UUID `json:"target_mbid"`
}

type libraryReleaseRematchLookupSelection struct {
	OldMBID         uuid.UUID  `json:"old_mbid"`
	TargetMBID      *uuid.UUID `json:"target_mbid,omitempty" nullable:"false"`
	SelectedRelease *string    `json:"selected_release,omitempty" nullable:"false" doc:"Release MBID or exact release page on musicbrainz.org or the configured MusicBrainz website."`
}

func (libraryReleaseRematchLookupSelection) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	for _, field := range []string{"target_mbid", "selected_release"} {
		schema.OneOf = append(schema.OneOf, &huma.Schema{
			Type:                 huma.TypeObject,
			AdditionalProperties: false,
			Required:             []string{"old_mbid", field},
			Properties: map[string]*huma.Schema{
				"old_mbid": schema.Properties["old_mbid"],
				field:      schema.Properties[field],
			},
		})
	}
	return schema
}

type libraryReleaseRematchStartInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      libraryReleaseRematchLookupSelection
}

type libraryReleaseRematchStartOutput struct {
	Body struct {
		OperationResponse
		TargetMBID uuid.UUID `json:"target_mbid"`
	}
}

type libraryReleaseRematchCandidateInput struct {
	ReleaseID  uuid.UUID `path:"release_id"`
	OldMBID    uuid.UUID `query:"old_mbid" required:"true"`
	TargetMBID uuid.UUID `query:"target_mbid" required:"true"`
}

type libraryReleaseRematchCandidateOutput struct {
	Body persistence.LibraryReleaseRematchCandidate
}

type libraryReleaseRematchChange struct {
	OldMBID     uuid.UUID                                     `json:"old_mbid"`
	TargetMBID  uuid.UUID                                     `json:"target_mbid"`
	Assignments []persistence.LibraryReleaseRematchAssignment `json:"assignments"`
}

type libraryReleaseRematchPreviewInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      libraryReleaseRematchChange
}

type libraryReleaseRematchPreviewOutput struct {
	Body struct {
		PreviewDigest string `json:"preview_digest"`
	}
}

type libraryReleaseRematchConfirmInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      struct {
		OldMBID       uuid.UUID                                     `json:"old_mbid"`
		TargetMBID    uuid.UUID                                     `json:"target_mbid"`
		Assignments   []persistence.LibraryReleaseRematchAssignment `json:"assignments"`
		RequestID     uuid.UUID                                     `json:"request_id"`
		PreviewDigest string                                        `json:"preview_digest" minLength:"64" maxLength:"64"`
	}
}

type libraryReleaseRematchConfirmOutput struct{}

func registerLibraryReleaseRematch(api huma.API, rematch *service.LibraryReleaseRematch, operations *service.Operations) {
	const root = "/library/releases/{release_id}/musicbrainz-rematch"
	errorStatuses := []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable}
	huma.Register(api, huma.Operation{
		OperationID: "start-library-release-rematch-lookup", Method: http.MethodPost, Path: root + "/lookup",
		Summary: "Look up a proposed MusicBrainz edition for manual rematching", Tags: []string{"Library"},
		DefaultStatus: http.StatusAccepted, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryReleaseRematchStartInput) (*libraryReleaseRematchStartOutput, error) {
		if rematch == nil || operations == nil {
			return nil, libraryReleaseRematchError(service.ErrLibraryReleaseRematchUnavailable)
		}
		lookup, err := rematch.Start(ctx, input.ReleaseID, input.Body.OldMBID, input.Body.TargetMBID, input.Body.SelectedRelease)
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		snapshot, err := operations.Snapshot(ctx, lookup.OperationID)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read the admitted MusicBrainz operation")
		}
		operations.Notify(lookup.OperationID)
		output := &libraryReleaseRematchStartOutput{}
		output.Body.OperationResponse = operationOutput(snapshot).Body
		output.Body.TargetMBID = lookup.TargetMBID
		return output, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "get-library-release-rematch-candidate", Method: http.MethodGet, Path: root + "/candidate",
		Summary: "Read a verified MusicBrainz edition and exact local positions", Tags: []string{"Library"}, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryReleaseRematchCandidateInput) (*libraryReleaseRematchCandidateOutput, error) {
		result, err := rematch.Candidate(ctx, persistence.LibraryReleaseRematchIntent{
			LocalID: input.ReleaseID, OldMBID: input.OldMBID, TargetMBID: input.TargetMBID,
		})
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		return &libraryReleaseRematchCandidateOutput{Body: result}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "preview-library-release-rematch", Method: http.MethodPost, Path: root + "/preview",
		Summary: "Preview explicit MusicBrainz release position assignments", Tags: []string{"Library"}, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryReleaseRematchPreviewInput) (*libraryReleaseRematchPreviewOutput, error) {
		result, err := rematch.Preview(ctx, persistence.LibraryReleaseRematchIntent{
			LocalID: input.ReleaseID, OldMBID: input.Body.OldMBID, TargetMBID: input.Body.TargetMBID, Assignments: input.Body.Assignments,
		})
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		output := &libraryReleaseRematchPreviewOutput{}
		output.Body.PreviewDigest = result
		return output, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "confirm-library-release-rematch", Method: http.MethodPost, Path: root + "/confirm",
		Summary: "Confirm an exact MusicBrainz release rematch preview", Tags: []string{"Library"},
		DefaultStatus: http.StatusNoContent, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryReleaseRematchConfirmInput) (*libraryReleaseRematchConfirmOutput, error) {
		err := rematch.Confirm(ctx, persistence.LibraryReleaseRematchIntent{
			LocalID: input.ReleaseID, OldMBID: input.Body.OldMBID, TargetMBID: input.Body.TargetMBID, Assignments: input.Body.Assignments,
		}, persistence.LibraryReleaseRematchConfirmation{
			RequestID: input.Body.RequestID, PreviewDigest: input.Body.PreviewDigest,
		})
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		return &libraryReleaseRematchConfirmOutput{}, nil
	})
}

func libraryReleaseRematchError(err error) error {
	switch {
	case errors.Is(err, service.ErrLibraryReleaseRematchInvalid):
		return huma.Error400BadRequest("invalid MusicBrainz rematch selection")
	case errors.Is(err, persistence.ErrLibraryReleaseNotFound):
		return huma.Error404NotFound("library release not found")
	case errors.Is(err, persistence.ErrLibraryReleaseRematchConflict):
		return huma.Error409Conflict("the proposed MusicBrainz rematch is not safe or its saved evidence changed")
	case errors.Is(err, service.ErrLibraryReleaseRematchUnavailable), errors.Is(err, service.ErrMusicBrainzConfigurationMissing):
		return huma.Error503ServiceUnavailable("library MusicBrainz rematch is unavailable")
	default:
		return huma.Error500InternalServerError("the MusicBrainz rematch could not be completed")
	}
}
