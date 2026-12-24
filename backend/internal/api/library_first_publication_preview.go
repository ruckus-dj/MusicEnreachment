package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type LibraryFirstPublicationPreviewInput struct {
	LibraryPublicationInput
	Workflow             string `query:"workflow"`
	LocationID           string `query:"location_id"`
	MediaVariantID       string `query:"media_variant_id"`
	StreamIndex          string `query:"stream_index"`
	Mode                 string `query:"mode"`
	ReceiptKind          string `query:"receipt_kind"`
	ReceiptRequestID     string `query:"receipt_request_id"`
	ReceiptTrackSourceID string `query:"receipt_track_source_id"`
}

type LibraryFirstPublicationPreviewOutput struct {
	Body LibraryFirstPublicationPreviewResponse `json:"body"`
}

// LibraryFirstPublicationPreviewResponse deliberately projects only fields
// intended for the API. In particular it does not expose the service's frozen
// publication inputs or installation/path details.
type LibraryFirstPublicationPreviewResponse struct {
	ReleaseID              uuid.UUID                                      `json:"release_id"`
	PositionID             uuid.UUID                                      `json:"position_id"`
	Epoch                  uuid.UUID                                      `json:"epoch"`
	ContextDigest          string                                         `json:"context_digest"`
	SelectedSource         *firstPublicationPreviewSource                 `json:"selected_source,omitempty"`
	SourceCandidates       []firstPublicationPreviewSource                `json:"source_candidates"`
	Transform              *firstPublicationPreviewTransform              `json:"transform,omitempty"`
	PathComponents         []string                                       `json:"path_components,omitempty"`
	ResolvedPathComponents []string                                       `json:"resolved_path_components,omitempty"`
	DesiredTags            map[string][]string                            `json:"desired_tags"`
	MetadataRevisions      map[string]int64                               `json:"metadata_revisions"`
	Warnings               []string                                       `json:"warnings"`
	Blockers               []string                                       `json:"blockers"`
	NativeStatus           string                                         `json:"native_status"`
	Mode                   string                                         `json:"mode"`
	CurrentComparison      *firstPublicationCurrentComparison             `json:"current_comparison,omitempty"`
	CoverPlan              *firstPublicationCoverPlan                     `json:"cover_plan,omitempty"`
	LyricsPlan             *service.FirstPublicationLyricsPlan            `json:"lyrics_plan,omitempty"`
	ConfirmationCapability *service.SourceRepublishConfirmationCapability `json:"confirmation_capability,omitempty"`
}

type libraryPublicationPreviewModeService interface {
	PreviewFirstSelectedMode(context.Context, uuid.UUID, uuid.UUID, *service.FirstPublicationSourceChoice, string) (service.FirstPublicationPreview, error)
}

type libraryMatchingReceiptPreviewService interface {
	PreviewFromMatchingReceipt(context.Context, uuid.UUID, uuid.UUID, persistence.MatchingReceiptPublicationSource, *service.FirstPublicationSourceChoice) (service.FirstPublicationPreview, error)
}

type librarySourceRepublishPreviewService interface {
	PreviewSourceRepublishRetainingSelection(context.Context, uuid.UUID, uuid.UUID, string) (service.FirstPublicationPreview, error)
}

type firstPublicationCurrentComparison struct {
	Status             string                          `json:"status"`
	Reason             string                          `json:"reason"`
	Generation         uuid.UUID                       `json:"generation"`
	TagDifferences     []firstPublicationTagDifference `json:"tag_differences"`
	RenderedComponents []string                        `json:"rendered_components"`
	ResolvedComponents []string                        `json:"resolved_components"`
	CurrentComponents  []string                        `json:"current_components"`
	RenderedMatches    bool                            `json:"rendered_matches"`
	ResolvedMatches    bool                            `json:"resolved_matches"`
	AudioStatus        string                          `json:"audio_status"`
	CoverStatus        string                          `json:"cover_status"`
	LyricsStatus       string                          `json:"lyrics_status"`
	AudioEvidence      *firstPublicationAudioEvidence  `json:"audio_evidence,omitempty"`
}

type firstPublicationAudioEvidence struct {
	SourceAuthorityStatus     string                `json:"source_authority_status"`
	SourceAuthorityRevision   uuid.UUID             `json:"source_authority_revision"`
	SourceAuthorityEpoch      uuid.UUID             `json:"source_authority_epoch"`
	SourceAuthorityGeneration uuid.UUID             `json:"source_authority_generation"`
	SourceLocationID          uuid.UUID             `json:"source_location_id"`
	MediaVariantID            domain.MediaVariantID `json:"media_variant_id" pattern:"^[0-9a-f]{64}$"`
	CanonicalSourceSHA256     string                `json:"canonical_source_sha256,omitempty"`
	SelectedSourceLocationID  uuid.UUID             `json:"selected_source_location_id"`
	SelectedMediaVariantID    domain.MediaVariantID `json:"selected_media_variant_id" pattern:"^[0-9a-f]{64}$"`
	SelectedSourceSHA256      string                `json:"selected_source_sha256,omitempty"`
}

type firstPublicationCoverPlan struct {
	AuthorityRevision   int64                               `json:"authority_revision"`
	AuthorityMode       string                              `json:"authority_mode"`
	AuthorityGeneration string                              `json:"authority_generation,omitempty"`
	ReleaseID           string                              `json:"release_id"`
	Original            *service.FirstPublicationCoverFacts `json:"original,omitempty"`
	Derivative          *service.FirstPublicationCoverFacts `json:"derivative,omitempty"`
	Derivation          string                              `json:"derivation"`
	FailureReason       string                              `json:"failure_reason,omitempty"`
}

type firstPublicationTagDifference struct {
	Key            string   `json:"key"`
	Desired        []string `json:"desired"`
	DesiredPresent bool     `json:"desired_present"`
	Current        []string `json:"current"`
	CurrentPresent bool     `json:"current_present"`
}

type firstPublicationPreviewTransform struct {
	Action          string `json:"action"`
	OutputContainer string `json:"output_container"`
	Extension       string `json:"extension"`
	Bitrate         int    `json:"bitrate"`
}

type firstPublicationPreviewSource struct {
	RootID                          uuid.UUID             `json:"root_id"`
	LocationID                      uuid.UUID             `json:"location_id"`
	MediaVariantID                  domain.MediaVariantID `json:"media_variant_id" pattern:"^[0-9a-f]{64}$"`
	StreamIndex                     int                   `json:"stream_index"`
	Codec                           string                `json:"codec"`
	Title                           string                `json:"title"`
	Language                        string                `json:"language"`
	Channels                        *int                  `json:"channels,omitempty"`
	RequiresExplicitStreamSelection bool                  `json:"requires_explicit_stream_selection"`
	AudioStreamCount                int                   `json:"audio_stream_count"`
	UnsupportedAudioStreamCount     int                   `json:"unsupported_audio_stream_count"`
}

func registerLibraryFirstPublicationPreview(api huma.API, dependencies Dependencies) {
	huma.Register(api, huma.Operation{
		OperationID: "get-library-first-publication-preview", Method: http.MethodGet,
		Path:    "/library/releases/{release_id}/positions/{position_id}/publication/preview",
		Summary: "Preview first publication for a library position", Tags: []string{"Library"},
	}, func(ctx context.Context, input *LibraryFirstPublicationPreviewInput) (*LibraryFirstPublicationPreviewOutput, error) {
		if err := requireSetupComplete(ctx, dependencies.Setup); err != nil {
			return nil, err
		}
		if dependencies.LibraryPublications == nil {
			return nil, huma.Error503ServiceUnavailable("library publication service is unavailable")
		}
		if input.Workflow != "" && input.Workflow != "first" && input.Workflow != "retained_same_path" && input.Workflow != "matching_receipt" {
			return nil, huma.Error400BadRequest("workflow must be first, retained_same_path, or matching_receipt")
		}
		receipt, receiptErr := matchingReceiptSourceFromQuery(input.ReceiptKind, input.ReceiptRequestID, input.ReceiptTrackSourceID)
		if receiptErr != nil {
			return nil, huma.Error400BadRequest(receiptErr.Error())
		}
		if input.Workflow != "matching_receipt" && receipt != nil {
			return nil, huma.Error400BadRequest("matching receipt is only accepted with the matching_receipt workflow")
		}
		if input.Workflow == "first" && input.Mode == "forced" {
			return nil, huma.Error400BadRequest("forced mode is not available for the first workflow")
		}
		if input.Workflow == "matching_receipt" {
			if input.Mode != "" && input.Mode != "ordinary" {
				return nil, huma.Error400BadRequest("matching_receipt workflow only supports ordinary mode")
			}
			if receipt == nil {
				return nil, huma.Error400BadRequest("matching_receipt workflow requires receipt_kind, receipt_request_id, and receipt_track_source_id")
			}
			choice, choiceErr := previewSourceChoiceFromQuery(input.LocationID, input.MediaVariantID, input.StreamIndex)
			if choiceErr != nil {
				return nil, huma.Error400BadRequest("source selection requires location_id, media_variant_id, and stream_index")
			}
			receiptService, ok := dependencies.LibraryPublications.(libraryMatchingReceiptPreviewService)
			if !ok {
				return nil, huma.Error503ServiceUnavailable("matching receipt publication preview is unavailable")
			}
			preview, err := receiptService.PreviewFromMatchingReceipt(ctx, input.ReleaseID, input.PositionID, *receipt, choice)
			if err != nil {
				return nil, firstPublicationPreviewError(err)
			}
			return &LibraryFirstPublicationPreviewOutput{Body: libraryFirstPublicationPreviewResponse(preview)}, nil
		}
		if input.Workflow == "retained_same_path" {
			if input.LocationID != "" || input.MediaVariantID != "" || input.StreamIndex != "" {
				return nil, huma.Error400BadRequest("retained_same_path workflow does not accept source selection")
			}
			mode := input.Mode
			if mode == "" {
				mode = "ordinary"
			}
			if mode != "ordinary" && mode != "forced" {
				return nil, huma.Error400BadRequest("mode must be ordinary or forced")
			}
			retainedService, ok := dependencies.LibraryPublications.(librarySourceRepublishPreviewService)
			if !ok {
				return nil, huma.Error503ServiceUnavailable("retained source republish preview is unavailable")
			}
			preview, err := retainedService.PreviewSourceRepublishRetainingSelection(ctx, input.ReleaseID, input.PositionID, mode)
			if err != nil {
				return nil, firstPublicationPreviewError(err)
			}
			return &LibraryFirstPublicationPreviewOutput{Body: libraryFirstPublicationPreviewResponse(preview)}, nil
		}
		choice, choiceErr := previewSourceChoiceFromQuery(input.LocationID, input.MediaVariantID, input.StreamIndex)
		if choiceErr != nil {
			return nil, huma.Error400BadRequest("source selection requires location_id, media_variant_id, and stream_index")
		}
		mode := input.Mode
		if mode == "" {
			mode = "ordinary"
		}
		if mode != "ordinary" && mode != "forced" {
			return nil, huma.Error400BadRequest("mode must be ordinary or forced")
		}
		var preview service.FirstPublicationPreview
		var err error
		if modeService, ok := dependencies.LibraryPublications.(libraryPublicationPreviewModeService); ok {
			preview, err = modeService.PreviewFirstSelectedMode(ctx, input.ReleaseID, input.PositionID, choice, mode)
		} else if mode == "forced" {
			return nil, huma.Error503ServiceUnavailable("CURRENT comparison preview is unavailable")
		} else if choice != nil {
			selectedService, ok := dependencies.LibraryPublications.(libraryPublicationSourceSelectionService)
			if !ok {
				return nil, huma.Error503ServiceUnavailable("explicit source selection is unavailable")
			}
			preview, err = selectedService.PreviewFirstSelected(ctx, input.ReleaseID, input.PositionID, choice)
		} else {
			preview, err = dependencies.LibraryPublications.PreviewFirst(ctx, input.ReleaseID, input.PositionID)
		}
		if err != nil {
			if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
				return nil, huma.Error409Conflict("selected source changed; refresh preview and retry")
			}
			if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
				return nil, huma.Error404NotFound("library publication position not found")
			}
			return nil, huma.Error500InternalServerError("first publication preview failed")
		}
		return &LibraryFirstPublicationPreviewOutput{Body: libraryFirstPublicationPreviewResponse(preview)}, nil
	})
}

func firstPublicationPreviewError(err error) error {
	if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		return huma.Error409Conflict("selected source changed; refresh preview and retry")
	}
	if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return huma.Error404NotFound("library publication position not found")
	}
	return huma.Error500InternalServerError("first publication preview failed")
}

func previewSourceChoiceFromQuery(locationID, variantID, streamIndex string) (*service.FirstPublicationSourceChoice, error) {
	if locationID == "" && variantID == "" && streamIndex == "" {
		return nil, nil
	}
	location, locationErr := uuid.Parse(locationID)
	var variant domain.MediaVariantID
	variantErr := variant.UnmarshalText([]byte(variantID))
	index, indexErr := strconv.Atoi(streamIndex)
	if locationErr != nil || variantErr != nil || indexErr != nil || location == uuid.Nil || index < 0 {
		return nil, errors.New("invalid source selection")
	}
	return &service.FirstPublicationSourceChoice{LocationID: location, MediaVariantID: variant, StreamIndex: index}, nil
}

// matchingReceiptSourceFromQuery parses the optional matching receipt selector.
// It returns nil when no receipt fields are supplied so callers can reject a
// receipt on workflows that do not accept one. A supplied selector must be
// complete: a known kind and both nonzero UUIDs.
func matchingReceiptSourceFromQuery(kind, requestIDRaw, trackSourceIDRaw string) (*persistence.MatchingReceiptPublicationSource, error) {
	if kind == "" && requestIDRaw == "" && trackSourceIDRaw == "" {
		return nil, nil
	}
	if kind != persistence.MatchingReceiptKindManual && kind != persistence.MatchingReceiptKindLocal {
		return nil, errors.New("receipt_kind must be manual or local")
	}
	requestID, requestErr := uuid.Parse(requestIDRaw)
	trackSourceID, sourceErr := uuid.Parse(trackSourceIDRaw)
	if requestErr != nil || sourceErr != nil || requestID == uuid.Nil || trackSourceID == uuid.Nil {
		return nil, errors.New("receipt_request_id and receipt_track_source_id must be nonzero UUIDs")
	}
	return &persistence.MatchingReceiptPublicationSource{Kind: kind, RequestID: requestID, TrackSourceID: trackSourceID}, nil
}

func previewSourceChoice(locationID *uuid.UUID, variantID *domain.MediaVariantID, streamIndex *int) (*service.FirstPublicationSourceChoice, error) {
	count := 0
	if locationID != nil {
		count++
	}
	if variantID != nil {
		count++
	}
	if streamIndex != nil {
		count++
	}
	if count == 0 {
		return nil, nil
	}
	if count != 3 || *locationID == uuid.Nil || *streamIndex < 0 {
		return nil, errors.New("incomplete source selection")
	}
	return &service.FirstPublicationSourceChoice{LocationID: *locationID, MediaVariantID: *variantID, StreamIndex: *streamIndex}, nil
}

func libraryFirstPublicationPreviewResponse(preview service.FirstPublicationPreview) LibraryFirstPublicationPreviewResponse {
	response := LibraryFirstPublicationPreviewResponse{
		ReleaseID: preview.ReleaseID, PositionID: preview.PositionID, Epoch: preview.Epoch,
		ContextDigest: preview.ContextDigest, PathComponents: append([]string(nil), preview.PathComponents...),
		ResolvedPathComponents: append([]string(nil), preview.ResolvedPathComponents...),
		DesiredTags:            clonePreviewTags(preview.DesiredTags.Tags),
		MetadataRevisions:      preview.MetadataRevisions, Warnings: append([]string{}, preview.Warnings...),
		Blockers: append([]string{}, preview.Blockers...), NativeStatus: preview.NativeStatus,
		Mode: preview.Mode, ConfirmationCapability: preview.ConfirmationCapability,
	}
	if preview.LyricsPlan != nil {
		plan := *preview.LyricsPlan
		plan.CurrentLyrics = clonePreviewTagValues(preview.LyricsPlan.CurrentLyrics)
		plan.CurrentLyricsFields = make(map[string][]string, len(preview.LyricsPlan.CurrentLyricsFields))
		for key, values := range preview.LyricsPlan.CurrentLyricsFields {
			plan.CurrentLyricsFields[key] = clonePreviewTagValues(values)
		}
		response.LyricsPlan = &plan
	}
	if preview.CoverPlan != nil {
		plan := preview.CoverPlan
		response.CoverPlan = &firstPublicationCoverPlan{AuthorityRevision: plan.AuthorityRevision, AuthorityMode: plan.AuthorityMode, AuthorityGeneration: plan.AuthorityGeneration,
			ReleaseID: plan.ReleaseID, Original: plan.Original, Derivative: plan.Derivative, Derivation: plan.Derivation, FailureReason: plan.FailureReason}
	}
	if preview.CurrentComparison != nil {
		comparison := preview.CurrentComparison
		response.CurrentComparison = &firstPublicationCurrentComparison{
			Status: comparison.Status, Reason: comparison.Reason, Generation: comparison.Generation,
			RenderedComponents: append([]string(nil), comparison.RenderedComponents...),
			ResolvedComponents: append([]string(nil), comparison.ResolvedComponents...),
			CurrentComponents:  append([]string(nil), comparison.CurrentComponents...),
			RenderedMatches:    comparison.RenderedMatches, ResolvedMatches: comparison.ResolvedMatches,
			AudioStatus: comparison.AudioStatus, CoverStatus: comparison.CoverStatus, LyricsStatus: comparison.LyricsStatus,
		}
		if evidence := comparison.AudioEvidence; evidence != nil {
			response.CurrentComparison.AudioEvidence = &firstPublicationAudioEvidence{
				SourceAuthorityStatus: evidence.SourceAuthorityStatus, SourceAuthorityRevision: evidence.SourceAuthorityRevision,
				SourceAuthorityEpoch: evidence.SourceAuthorityEpoch, SourceAuthorityGeneration: evidence.SourceAuthorityGeneration,
				SourceLocationID: evidence.SourceLocationID, MediaVariantID: evidence.MediaVariantID,
				CanonicalSourceSHA256: evidence.CanonicalSourceSHA256, SelectedSourceLocationID: evidence.SelectedSourceLocationID,
				SelectedMediaVariantID: evidence.SelectedMediaVariantID, SelectedSourceSHA256: evidence.SelectedSourceSHA256,
			}
		}
		response.CurrentComparison.TagDifferences = make([]firstPublicationTagDifference, 0, len(comparison.TagDifferences))
		for _, difference := range comparison.TagDifferences {
			response.CurrentComparison.TagDifferences = append(response.CurrentComparison.TagDifferences, firstPublicationTagDifference{
				Key: difference.Key, Desired: clonePreviewTagValues(difference.Desired), DesiredPresent: difference.DesiredPresent,
				Current: clonePreviewTagValues(difference.Current), CurrentPresent: difference.CurrentPresent,
			})
		}
	}
	response.SourceCandidates = make([]firstPublicationPreviewSource, 0, len(preview.SourceCandidates))
	for _, candidate := range preview.SourceCandidates {
		response.SourceCandidates = append(response.SourceCandidates, firstPublicationPreviewSource{
			RootID: candidate.RootID, LocationID: candidate.LocationID, MediaVariantID: candidate.MediaVariantID,
			StreamIndex: candidate.StreamIndex, Codec: candidate.Codec, Title: candidate.Title, Language: candidate.Language,
			Channels:                        candidate.Quality.Channels,
			RequiresExplicitStreamSelection: candidate.RequiresExplicitStreamSelection,
			AudioStreamCount:                candidate.AudioStreamCount,
			UnsupportedAudioStreamCount:     candidate.UnsupportedAudioStreamCount,
		})
	}
	if preview.SelectedSource != nil {
		response.SelectedSource = &firstPublicationPreviewSource{
			RootID: preview.SelectedSource.RootID, LocationID: preview.SelectedSource.LocationID,
			MediaVariantID: preview.SelectedSource.MediaVariantID,
			StreamIndex:    preview.SelectedSource.StreamIndex, Codec: preview.SelectedSource.Codec,
			Title: preview.SelectedSource.Title, Language: preview.SelectedSource.Language,
			Channels:                        preview.SelectedSource.Quality.Channels,
			RequiresExplicitStreamSelection: preview.SelectedSource.RequiresExplicitStreamSelection,
			AudioStreamCount:                preview.SelectedSource.AudioStreamCount,
			UnsupportedAudioStreamCount:     preview.SelectedSource.UnsupportedAudioStreamCount,
		}
	}
	if preview.Transform != nil {
		response.Transform = &firstPublicationPreviewTransform{
			Action: string(preview.Transform.Action), OutputContainer: string(preview.Transform.OutputContainer),
			Extension: preview.Transform.Extension, Bitrate: preview.Transform.Bitrate,
		}
	}
	return response
}

func clonePreviewTagValues(values []string) []string {
	if values == nil {
		return nil
	}
	return append(make([]string, 0, len(values)), values...)
}

func clonePreviewTags(tags map[string][]string) map[string][]string {
	clone := make(map[string][]string, len(tags))
	for key, values := range tags {
		if values == nil {
			clone[key] = nil
			continue
		}
		clone[key] = make([]string, len(values))
		copy(clone[key], values)
	}
	return clone
}
