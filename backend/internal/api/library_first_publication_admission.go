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

type LibraryFirstPublicationAdmissionInput struct {
	LibraryPublicationInput
	Body struct {
		Workflow           string                      `json:"workflow,omitempty"`
		Mode               string                      `json:"mode,omitempty"`
		PreviewDigest      string                      `json:"preview_digest" pattern:"^[0-9a-fA-F]{64}$" minLength:"64" maxLength:"64"`
		ExpectedEpoch      uuid.UUID                   `json:"expected_epoch"`
		ExpectedGeneration *uuid.UUID                  `json:"expected_generation,omitempty"`
		LocationID         *uuid.UUID                  `json:"location_id,omitempty"`
		MediaVariantID     *uuid.UUID                  `json:"media_variant_id,omitempty"`
		StreamIndex        *int                        `json:"stream_index,omitempty" minimum:"0"`
		Receipt            *LibraryMatchingReceiptBody `json:"receipt,omitempty"`
	}
}

// LibraryMatchingReceiptBody selects the saved manual or Local confirmation
// receipt that must bind the exact source association being admitted.
type LibraryMatchingReceiptBody struct {
	Kind          string    `json:"kind"`
	RequestID     uuid.UUID `json:"request_id"`
	TrackSourceID uuid.UUID `json:"track_source_id"`
}

func (receipt *LibraryMatchingReceiptBody) publicationSource() (*persistence.MatchingReceiptPublicationSource, error) {
	if receipt.Kind != persistence.MatchingReceiptKindManual && receipt.Kind != persistence.MatchingReceiptKindLocal {
		return nil, errors.New("receipt kind must be manual or local")
	}
	if receipt.RequestID == uuid.Nil || receipt.TrackSourceID == uuid.Nil {
		return nil, errors.New("receipt request_id and track_source_id must be nonzero UUIDs")
	}
	return &persistence.MatchingReceiptPublicationSource{Kind: receipt.Kind, RequestID: receipt.RequestID, TrackSourceID: receipt.TrackSourceID}, nil
}

type librarySourceRepublishAdmissionService interface {
	AdmitSourceRepublishRetainingSelection(context.Context, uuid.UUID, uuid.UUID, service.SourceRepublishConfirmation) (uuid.UUID, error)
}

type libraryMatchingReceiptAdmissionService interface {
	AdmitFromMatchingReceipt(context.Context, uuid.UUID, uuid.UUID, service.FirstPublicationConfirmation) (uuid.UUID, error)
}

type LibraryFirstPublicationAdmissionOutput struct {
	Body LibraryFirstPublicationAdmissionResponse
}

// Only an admitted publication has a Publication snapshot. A preparation
// response is not permission to install or replace the previewed audio.
type LibraryFirstPublicationAdmissionResponse struct {
	Publication *OperationResponse            `json:"publication,omitempty"`
	Preparation *PublicationPreparationStatus `json:"preparation,omitempty"`
}

type PublicationPreparationStatus struct {
	Kind      string             `json:"kind" enum:"artwork,discography,lyrics"`
	State     string             `json:"state"`
	Operation *OperationResponse `json:"operation,omitempty"`
}

func registerLibraryFirstPublicationAdmission(api huma.API, dependencies Dependencies) {
	huma.Register(api, huma.Operation{
		OperationID: "start-library-first-publication", Method: http.MethodPost,
		Path:    "/library/releases/{release_id}/positions/{position_id}/publication",
		Summary: "Start first publication for a library position", Tags: []string{"Library"},
		DefaultStatus: http.StatusAccepted,
	}, func(ctx context.Context, input *LibraryFirstPublicationAdmissionInput) (*LibraryFirstPublicationAdmissionOutput, error) {
		if err := requireSetupComplete(ctx, dependencies.Setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(dependencies.Setup); err != nil {
			return nil, err
		}
		if dependencies.LibraryPublications == nil || dependencies.Operations == nil {
			return nil, huma.Error503ServiceUnavailable("library publication service is unavailable")
		}
		workflow := input.Body.Workflow
		if workflow != "" && workflow != "first" && workflow != "retained_same_path" && workflow != "matching_receipt" {
			return nil, huma.Error400BadRequest("workflow must be first, retained_same_path, or matching_receipt")
		}
		if input.Body.Mode != "" && input.Body.Mode != "ordinary" && input.Body.Mode != "forced" {
			return nil, huma.Error400BadRequest("mode must be ordinary or forced")
		}
		var receipt *persistence.MatchingReceiptPublicationSource
		if input.Body.Receipt != nil {
			if workflow != "matching_receipt" {
				return nil, huma.Error400BadRequest("matching receipt is only accepted with the matching_receipt workflow")
			}
			parsed, parseErr := input.Body.Receipt.publicationSource()
			if parseErr != nil {
				return nil, huma.Error400BadRequest(parseErr.Error())
			}
			receipt = parsed
		}
		if workflow == "matching_receipt" {
			if input.Body.Mode != "" && input.Body.Mode != "ordinary" {
				return nil, huma.Error400BadRequest("matching_receipt workflow only supports ordinary mode")
			}
			if receipt == nil {
				return nil, huma.Error400BadRequest("matching_receipt workflow requires a receipt")
			}
			if input.Body.ExpectedEpoch == uuid.Nil {
				return nil, huma.Error400BadRequest("matching_receipt workflow requires expected_epoch")
			}
			if input.Body.ExpectedGeneration != nil && *input.Body.ExpectedGeneration == uuid.Nil {
				return nil, huma.Error400BadRequest("expected_generation must be a nonzero UUID when provided")
			}
			choice, choiceErr := previewSourceChoice(input.Body.LocationID, input.Body.MediaVariantID, input.Body.StreamIndex)
			if choiceErr != nil || choice == nil {
				return nil, huma.Error400BadRequest("matching_receipt workflow requires location_id, media_variant_id, and stream_index")
			}
			receiptService, ok := dependencies.LibraryPublications.(libraryMatchingReceiptAdmissionService)
			if !ok {
				return nil, huma.Error503ServiceUnavailable("matching receipt publication admission is unavailable")
			}
			id, err := receiptService.AdmitFromMatchingReceipt(ctx, input.ReleaseID, input.PositionID, service.FirstPublicationConfirmation{
				PreviewDigest:      input.Body.PreviewDigest,
				ExpectedEpoch:      input.Body.ExpectedEpoch,
				ExpectedGeneration: input.Body.ExpectedGeneration,
				SourceChoice:       choice,
				Receipt:            receipt,
			})
			return publicationAdmissionOutput(ctx, dependencies.Operations, id, err)
		}
		if workflow == "retained_same_path" {
			if input.Body.Mode == "" || input.Body.ExpectedEpoch == uuid.Nil || input.Body.ExpectedGeneration == nil || *input.Body.ExpectedGeneration == uuid.Nil {
				return nil, huma.Error400BadRequest("retained_same_path workflow requires mode, expected_epoch, and expected_generation")
			}
			if input.Body.LocationID != nil || input.Body.MediaVariantID != nil || input.Body.StreamIndex != nil {
				return nil, huma.Error400BadRequest("retained_same_path workflow does not accept source selection")
			}
			retainedService, ok := dependencies.LibraryPublications.(librarySourceRepublishAdmissionService)
			if !ok {
				return nil, huma.Error503ServiceUnavailable("retained source republish admission is unavailable")
			}
			id, err := retainedService.AdmitSourceRepublishRetainingSelection(ctx, input.ReleaseID, input.PositionID, service.SourceRepublishConfirmation{
				PreviewDigest: input.Body.PreviewDigest, ExpectedEpoch: input.Body.ExpectedEpoch,
				ExpectedGeneration: *input.Body.ExpectedGeneration, Mode: input.Body.Mode,
			})
			return publicationAdmissionOutput(ctx, dependencies.Operations, id, err)
		}
		if workflow == "first" && input.Body.Mode == "forced" {
			return nil, huma.Error400BadRequest("forced mode is not available for the first workflow")
		}
		choice, choiceErr := previewSourceChoice(input.Body.LocationID, input.Body.MediaVariantID, input.Body.StreamIndex)
		if choiceErr != nil {
			return nil, huma.Error400BadRequest("source selection requires location_id, media_variant_id, and stream_index")
		}
		id, err := dependencies.LibraryPublications.AdmitFirst(ctx, input.ReleaseID, input.PositionID, service.FirstPublicationConfirmation{
			PreviewDigest: input.Body.PreviewDigest,
			ExpectedEpoch: input.Body.ExpectedEpoch,
			SourceChoice:  choice,
		})
		return publicationAdmissionOutput(ctx, dependencies.Operations, id, err)
	})
}

func publicationAdmissionOutput(
	ctx context.Context,
	operations *service.Operations,
	id uuid.UUID,
	err error,
) (*LibraryFirstPublicationAdmissionOutput, error) {
	output := &LibraryFirstPublicationAdmissionOutput{}
	if errors.Is(err, service.ErrProviderArtworkPending) {
		output.Body.Preparation = &PublicationPreparationStatus{Kind: "artwork", State: "pending"}
		return output, nil
	}
	if errors.Is(err, service.ErrPublicationArtworkPrepared) {
		output.Body.Preparation = &PublicationPreparationStatus{Kind: "artwork", State: "ready"}
		return output, nil
	}
	var discography *service.PublicationDiscographyPendingError
	if errors.As(err, &discography) {
		return publicationPreparationOutput(ctx, operations, "discography", discography.OperationID)
	}
	var lyrics *service.PublicationLyricsPendingError
	if errors.As(err, &lyrics) {
		return publicationPreparationOutput(ctx, operations, "lyrics", lyrics.OperationID)
	}
	if err != nil {
		return nil, firstPublicationAdmissionError(err)
	}
	snapshot, err := operations.Snapshot(ctx, id)
	if err != nil {
		return nil, huma.Error500InternalServerError("failed to read queued first publication")
	}
	response := operationResponse(snapshot)
	output.Body.Publication = &response
	return output, nil
}

func publicationPreparationOutput(
	ctx context.Context,
	operations *service.Operations,
	kind string,
	id uuid.UUID,
) (*LibraryFirstPublicationAdmissionOutput, error) {
	snapshot, err := operations.Snapshot(ctx, id)
	if err != nil {
		return nil, huma.Error500InternalServerError("failed to read publication preparation")
	}
	response := operationResponse(snapshot)
	operations.Notify(id)
	return &LibraryFirstPublicationAdmissionOutput{Body: LibraryFirstPublicationAdmissionResponse{
		Preparation: &PublicationPreparationStatus{Kind: kind, State: response.State, Operation: &response},
	}}, nil
}

func firstPublicationAdmissionError(err error) error {
	switch {
	case errors.Is(err, persistence.ErrPublicationPositionNotFound):
		return huma.Error404NotFound("library publication position not found")
	case errors.Is(err, service.ErrLibraryPublicationConflict), errors.Is(err, persistence.ErrPublicationAdmissionConflict):
		return huma.Error409Conflict("library publication changed; refresh and retry")
	case errors.Is(err, service.ErrLibraryPublicationUnavailable):
		return huma.Error409Conflict("first publication is temporarily unavailable")
	case errors.Is(err, service.ErrPublicationArtistDiscography):
		return huma.Error503ServiceUnavailable("first publication requires the primary artist's complete discography; verify the primary artist and MusicBrainz, then retry")
	case errors.Is(err, service.ErrPublicationArtwork):
		return huma.Error503ServiceUnavailable("first publication artwork is still being prepared; retry shortly")
	default:
		return huma.Error500InternalServerError("first publication admission failed")
	}
}
