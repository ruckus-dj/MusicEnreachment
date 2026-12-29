package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const catalogMatchRoot = "/library/releases/{release_id}/catalog-match"

type CatalogMatchDraft struct {
	Provider  string                         `json:"provider" enum:"local,musicbrainz"`
	EditionID uuid.UUID                      `json:"edition_id"`
	Pairs     []persistence.CatalogMatchPair `json:"pairs" nullable:"false"`
}

func (draft CatalogMatchDraft) intent(release uuid.UUID) persistence.CatalogMatchIntent {
	return persistence.CatalogMatchIntent{
		ReleaseID: release, Provider: draft.Provider, EditionID: draft.EditionID, Pairs: draft.Pairs,
	}
}

type catalogMatchInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      CatalogMatchDraft
}

type catalogMatchConfirmInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      struct {
		CatalogMatchDraft
		Token        string    `json:"token" pattern:"^[0-9a-f]{64}$"`
		RequestID    uuid.UUID `json:"request_id"`
		AcceptManual bool      `json:"accept_manual"`
	}
}

type catalogMatchReceiptInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	RequestID uuid.UUID `path:"request_id"`
}

type catalogMatchReceiptOutput struct {
	Body persistence.CatalogMatchReceipt
}

type CatalogMatchCandidate struct {
	persistence.CatalogMatchPreview
	// Shadow the embedded token so even an empty string is absent on the wire.
	Token string `json:"token,omitempty"`
}

type CatalogMatchPreviewResponse persistence.CatalogMatchPreview

func (CatalogMatchCandidate) TransformSchema(r huma.Registry, schema *huma.Schema) *huma.Schema {
	delete(schema.Properties, "token")
	return catalogMatchSchema(r, schema)
}

func (CatalogMatchPreviewResponse) TransformSchema(r huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Properties["token"].Pattern = "^[0-9a-f]{64}$"
	return catalogMatchSchema(r, schema)
}

// Huma cannot attach nullable to an object reference. Allow null at these
// use sites only, without changing the shared MetadataSourceKey schema.
func catalogMatchSchema(r huma.Registry, schema *huma.Schema) *huma.Schema {
	for _, name := range []string{"positions", "targets", "blockers"} {
		schema.Properties[name].Nullable = false
	}
	schema.Properties["before_edition"].Nullable = true
	position := r.SchemaFromRef(schema.Properties["positions"].Items.Ref)
	target := r.SchemaFromRef(schema.Properties["targets"].Items.Ref)
	position.Properties["score"].Nullable = true
	for _, name := range []string{"assignment_before", "assignment_after"} {
		field := position.Properties[name]
		field.Nullable = true
		field.Enum = []any{"automatic", "manual", nil}
	}
	nullable := func(object *huma.Schema, names ...string) {
		for _, name := range names {
			if field := object.Properties[name]; field.Ref != "" {
				object.Properties[name] = &huma.Schema{AnyOf: []*huma.Schema{field, {Type: "null"}}}
			}
		}
	}
	nullable(position, "before", "after", "album", "pin", "current", "pending_source", "current_recording", "proposed_recording")
	nullable(target, "recording")
	return schema
}

func registerCatalogMatch(api huma.API, rematch *service.LibraryReleaseRematch) {
	operation := func(id, path, summary string) huma.Operation {
		return huma.Operation{
			OperationID: id, Method: http.MethodPost, Path: catalogMatchRoot + path,
			Summary: summary, Tags: []string{"Library"}, Errors: []int{400, 404, 409, 500, 503},
			Middlewares: huma.Middlewares{func(ctx huma.Context, next func(huma.Context)) {
				ctx.SetHeader("Cache-Control", "no-store")
				next(ctx)
			}},
		}
	}
	registerCatalogMatchSearch(api, rematch, operation)
	registerCatalogMatchRefresh(api, rematch, operation)
	type candidateOutput struct {
		Body CatalogMatchCandidate
	}
	type previewOutput struct {
		Body CatalogMatchPreviewResponse
	}
	candidate := operation("get-catalog-match-candidate", "/candidate", "Suggest catalog tracks for unassigned positions")
	huma.Register(api, candidate, func(ctx context.Context, input *catalogMatchInput) (*candidateOutput, error) {
		result, err := rematch.CatalogMatchCandidate(ctx, input.Body.intent(input.ReleaseID))
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &candidateOutput{Body: CatalogMatchCandidate{CatalogMatchPreview: result}}, nil
	})
	preview := operation("preview-catalog-match", "/preview", "Preview the submitted catalog pairs without filling gaps")
	huma.Register(api, preview, func(ctx context.Context, input *catalogMatchInput) (*previewOutput, error) {
		result, err := rematch.PreviewCatalogMatch(ctx, input.Body.intent(input.ReleaseID))
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &previewOutput{Body: CatalogMatchPreviewResponse(result)}, nil
	})
	confirm := operation("confirm-catalog-match", "/confirm", "Confirm a complete catalog match preview")
	huma.Register(api, confirm, func(ctx context.Context, input *catalogMatchConfirmInput) (*catalogMatchReceiptOutput, error) {
		body := input.Body
		result, err := rematch.ConfirmCatalogMatch(ctx, persistence.CatalogMatchConfirmation{
			CatalogMatchIntent: body.intent(input.ReleaseID), Token: body.Token,
			RequestID: body.RequestID, AcceptManual: body.AcceptManual,
		})
		if err != nil {
			return nil, catalogMatchConfirmError(err)
		}
		return &catalogMatchReceiptOutput{Body: result}, nil
	})
	receipt := operation("get-catalog-match-receipt", "/receipts/{request_id}", "Read a committed catalog match for this release")
	receipt.Method = http.MethodGet
	receipt.Errors = []int{400, 404, 500, 503}
	huma.Register(api, receipt, func(ctx context.Context, input *catalogMatchReceiptInput) (*catalogMatchReceiptOutput, error) {
		result, err := rematch.ReadCatalogMatchReceipt(ctx, input.ReleaseID, input.RequestID)
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &catalogMatchReceiptOutput{Body: result}, nil
	})
}

func catalogMatchConfirmError(err error) error {
	if errors.Is(err, persistence.ErrCatalogPriorityBusy) {
		return huma.Error503ServiceUnavailable("catalog_match_confirm_busy")
	}
	return catalogMatchError(err)
}

func catalogMatchError(err error) error {
	switch {
	case errors.Is(err, persistence.ErrCatalogMatchInvalid):
		return huma.Error400BadRequest("catalog_match_invalid")
	case errors.Is(err, persistence.ErrCatalogMatchStale), errors.Is(err, persistence.ErrPublicationAdmissionConflict),
		errors.Is(err, persistence.ErrIncomingMatchConflict), errors.Is(err, persistence.ErrLibraryReleaseRematchConflict):
		return huma.Error409Conflict("catalog_match_stale")
	case errors.Is(err, persistence.ErrCatalogMatchBusy):
		return huma.Error409Conflict("catalog_match_busy")
	case errors.Is(err, persistence.ErrCatalogMatchRequest):
		return huma.Error409Conflict("catalog_match_request_reused")
	case errors.Is(err, persistence.ErrCatalogMatchApproval):
		return huma.Error409Conflict("catalog_match_approval_required")
	case errors.Is(err, persistence.ErrCatalogMatchBlocked), errors.Is(err, persistence.ErrCatalogDisabled),
		errors.Is(err, service.ErrMusicBrainzConfigurationMissing),
		errors.Is(err, persistence.ErrMatchingAlbumReview), errors.Is(err, catalog.ErrIncomplete):
		return huma.Error409Conflict("catalog_match_blocked")
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, persistence.ErrLibraryReleaseNotFound):
		return huma.Error404NotFound("catalog_match_not_found")
	case errors.Is(err, service.ErrLibraryReleaseRematchUnavailable), errors.Is(err, persistence.ErrCatalogPriorityBusy),
		errors.Is(err, persistence.ErrMatchingLocalCatalogLocked):
		return huma.Error503ServiceUnavailable("catalog_match_unavailable")
	default:
		return huma.Error500InternalServerError("catalog_match_failed")
	}
}
