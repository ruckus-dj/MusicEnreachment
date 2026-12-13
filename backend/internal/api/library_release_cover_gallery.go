package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type libraryReleaseCoverGalleryOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         service.ReleaseCoverGalleryStatus
}

type libraryReleaseCoverGalleryRetryInput struct {
	ReleaseID string `path:"release_id"`
	Body      struct {
		ExpectedReleaseMBID string                              `json:"expected_release_mbid" format:"uuid"`
		Targets             []service.ReleaseCoverGalleryTarget `json:"targets" minItems:"1" maxItems:"500"`
	}
}

type libraryReleaseCoverGalleryRetryOutput struct {
	Status int
	Body   struct {
		AcceptedCount int `json:"accepted_count" minimum:"1"`
	}
}

func registerLibraryReleaseCoverGallery(api huma.API, gallery *service.ReleaseCoverGallery) {
	const path = "/library/releases/{release_id}/cover/gallery"
	huma.Register(api, huma.Operation{
		OperationID: "get-library-release-cover-gallery", Method: http.MethodGet,
		Path: path, Summary: "Read cached release cover gallery progress", Tags: []string{"Library"},
		Errors: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *libraryReleaseCoverInput) (*libraryReleaseCoverGalleryOutput, error) {
		if gallery == nil {
			return nil, huma.Error503ServiceUnavailable("library release cover gallery is unavailable")
		}
		releaseID, err := uuid.Parse(input.ReleaseID)
		if err != nil || releaseID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid release ID")
		}
		result, err := gallery.Read(ctx, releaseID)
		if err != nil {
			return nil, libraryReleaseCoverGalleryError(err)
		}
		return &libraryReleaseCoverGalleryOutput{CacheControl: "no-store", Body: result}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "retry-library-release-cover-gallery", Method: http.MethodPost,
		Path: path + "/retry", Summary: "Retry exhausted release cover gallery images", Tags: []string{"Library"},
		DefaultStatus: http.StatusAccepted,
		Responses:     map[string]*huma.Response{"204": {Description: "No gallery images were eligible for retry"}},
		Errors: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
			http.StatusInternalServerError, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *libraryReleaseCoverGalleryRetryInput) (*libraryReleaseCoverGalleryRetryOutput, error) {
		if gallery == nil {
			return nil, huma.Error503ServiceUnavailable("library release cover gallery is unavailable")
		}
		releaseID, err := uuid.Parse(input.ReleaseID)
		if err != nil || releaseID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid release ID")
		}
		count, err := gallery.Retry(ctx, releaseID, input.Body.ExpectedReleaseMBID, input.Body.Targets)
		if err != nil {
			return nil, libraryReleaseCoverGalleryError(err)
		}
		if count == 0 {
			return &libraryReleaseCoverGalleryRetryOutput{Status: http.StatusNoContent}, nil
		}
		output := &libraryReleaseCoverGalleryRetryOutput{Status: http.StatusAccepted}
		output.Body.AcceptedCount = count
		return output, nil
	})
}

func libraryReleaseCoverGalleryError(err error) error {
	switch {
	case errors.Is(err, service.ErrReleaseCoverGalleryNotFound):
		return huma.Error404NotFound("library release not found")
	case errors.Is(err, service.ErrReleaseCoverGalleryConflict):
		return huma.Error409Conflict("release cover gallery binding changed or is no longer eligible")
	case errors.Is(err, service.ErrReleaseCoverGalleryInvalid):
		return huma.Error400BadRequest("invalid release cover gallery retry request")
	default:
		return huma.Error500InternalServerError("failed to process library release cover gallery")
	}
}
