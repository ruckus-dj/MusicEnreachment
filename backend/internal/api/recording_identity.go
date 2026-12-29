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

const recordingIdentityRoot = "/library/releases/{release_id}/recording-identity"

type RecordingIdentityDraft struct {
	RecordingID uuid.UUID `json:"recording_id"`
	Provider    string    `json:"provider" enum:"local,musicbrainz"`
	CurrentID   uuid.UUID `json:"current_id"`
	TargetID    uuid.UUID `json:"target_id"`
}

func (draft RecordingIdentityDraft) intent(releaseID uuid.UUID) persistence.RecordingIdentityIntent {
	return persistence.RecordingIdentityIntent{
		ReleaseID: releaseID, RecordingID: draft.RecordingID, Provider: draft.Provider,
		CurrentID: draft.CurrentID, TargetID: draft.TargetID,
	}
}

type RecordingIdentityLookup RecordingIdentityDraft

func (RecordingIdentityLookup) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Properties["provider"].Enum = []any{"musicbrainz"}
	return schema
}

type RecordingIdentityLookupResponse struct {
	OperationID uuid.UUID `json:"operation_id"`
}

type RecordingIdentityConfirm struct {
	RecordingIdentityDraft
	Token        string    `json:"token" pattern:"^[0-9a-f]{64}$"`
	RequestID    uuid.UUID `json:"request_id"`
	AcceptManual bool      `json:"accept_manual"`
}

type RecordingIdentityPreviewResponse persistence.RecordingIdentityPreview

func (RecordingIdentityPreviewResponse) TransformSchema(r huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Properties["token"].Pattern = "^[0-9a-f]{64}$"
	schema.Properties["positions"].Nullable = false
	schema.Properties["blockers"].Nullable = false
	blocker := r.SchemaFromRef(schema.Properties["blockers"].Items.Ref)
	blocker.Properties["code"].Enum = []any{
		"source_unavailable", "target_unverified", "binding_changed", "target_owned",
		"foreign_position", "manual_conflict", "missing_snapshot", "active_publication",
		"pending_unverified", "projection_unverified", "path_conflict", "review_pending",
	}
	position := r.SchemaFromRef(schema.Properties["positions"].Items.Ref)
	current := r.SchemaFromRef(position.Properties["current"].Ref)
	effects := r.SchemaFromRef(position.Properties["effects"].Ref)
	projection := r.SchemaFromRef(effects.Properties["before"].Ref)
	projection.Properties["relative_path"].Nullable = true
	for _, object := range []*huma.Schema{current, projection} {
		tags := object.Properties["tags"]
		tags.Nullable = false
		if values, ok := tags.AdditionalProperties.(*huma.Schema); ok {
			values.Nullable = false
		}
	}
	// Keep null local to these references. The same objects are required elsewhere.
	nullable := func(object *huma.Schema, names ...string) {
		for _, name := range names {
			field := object.Properties[name]
			object.Properties[name] = &huma.Schema{AnyOf: []*huma.Schema{field, {Type: "null"}}}
		}
	}
	nullable(position, "live", "album", "pin", "effective", "current", "pending_source", "provider_recording")
	nullable(current, "source")
	nullable(effects, "before", "after")
	return schema
}

func registerRecordingIdentity(api huma.API, rematch *service.LibraryReleaseRematch) {
	operation := func(id, path, summary string) huma.Operation {
		return huma.Operation{
			OperationID: id, Method: http.MethodPost, Path: recordingIdentityRoot + path,
			Summary: summary, Tags: []string{"Library"}, Errors: []int{400, 404, 409, 500, 503},
			Middlewares: huma.Middlewares{func(ctx huma.Context, next func(huma.Context)) {
				ctx.SetHeader("Cache-Control", "no-store")
				next(ctx)
			}},
		}
	}
	type lookupInput struct {
		ReleaseID uuid.UUID `path:"release_id" format:"uuid"`
		Body      RecordingIdentityLookup
	}
	type lookupOutput struct {
		Body RecordingIdentityLookupResponse
	}
	lookup := operation("lookup-recording-identity", "/lookup", "Acquire a MusicBrainz recording card for a new preview")
	lookup.DefaultStatus = http.StatusAccepted
	huma.Register(api, lookup, func(ctx context.Context, input *lookupInput) (*lookupOutput, error) {
		id, err := rematch.StartRecordingIdentityLookup(ctx, RecordingIdentityDraft(input.Body).intent(input.ReleaseID))
		if err != nil {
			return nil, recordingIdentityError(err)
		}
		return &lookupOutput{Body: RecordingIdentityLookupResponse{OperationID: id}}, nil
	})
	type previewInput struct {
		ReleaseID uuid.UUID `path:"release_id" format:"uuid"`
		Body      RecordingIdentityDraft
	}
	type previewOutput struct {
		Body RecordingIdentityPreviewResponse
	}
	preview := operation("preview-recording-identity", "/preview", "Preview a recording binding change across all releases")
	huma.Register(api, preview, func(ctx context.Context, input *previewInput) (*previewOutput, error) {
		result, err := rematch.PreviewRecordingIdentity(ctx, input.Body.intent(input.ReleaseID))
		if err != nil {
			return nil, recordingIdentityError(err)
		}
		return &previewOutput{Body: RecordingIdentityPreviewResponse(result)}, nil
	})
	type confirmInput struct {
		ReleaseID uuid.UUID `path:"release_id" format:"uuid"`
		Body      RecordingIdentityConfirm
	}
	type receiptOutput struct {
		Body persistence.RecordingIdentityReceipt
	}
	confirm := operation("confirm-recording-identity", "/confirm", "Confirm the recording binding change for all positions")
	huma.Register(api, confirm, func(ctx context.Context, input *confirmInput) (*receiptOutput, error) {
		body := input.Body
		result, err := rematch.ConfirmRecordingIdentity(ctx, persistence.RecordingIdentityConfirmation{
			RecordingIdentityIntent: body.intent(input.ReleaseID), Token: body.Token,
			RequestID: body.RequestID, AcceptManual: body.AcceptManual,
		})
		if err != nil {
			return nil, recordingIdentityConfirmError(err)
		}
		return &receiptOutput{Body: result}, nil
	})
	type receiptInput struct {
		ReleaseID uuid.UUID `path:"release_id" format:"uuid"`
		RequestID uuid.UUID `path:"request_id" format:"uuid"`
	}
	receipt := operation("get-recording-identity-receipt", "/receipts/{request_id}", "Read a committed recording change by its original release")
	receipt.Method = http.MethodGet
	receipt.Errors = []int{400, 404, 500, 503}
	huma.Register(api, receipt, func(ctx context.Context, input *receiptInput) (*receiptOutput, error) {
		result, err := rematch.ReadRecordingIdentityReceipt(ctx, input.ReleaseID, input.RequestID)
		if err != nil {
			return nil, recordingIdentityError(err)
		}
		return &receiptOutput{Body: result}, nil
	})
}

func recordingIdentityConfirmError(err error) error {
	if errors.Is(err, persistence.ErrCatalogPriorityBusy) {
		return huma.Error503ServiceUnavailable("recording_identity_confirm_busy")
	}
	return recordingIdentityError(err)
}

func recordingIdentityError(err error) error {
	switch {
	case errors.Is(err, persistence.ErrRecordingIdentityInvalid):
		return huma.Error400BadRequest("recording_identity_invalid")
	case errors.Is(err, persistence.ErrRecordingIdentityRequest):
		return huma.Error409Conflict("recording_identity_request_reused")
	case errors.Is(err, persistence.ErrRecordingIdentityApproval):
		return huma.Error409Conflict("recording_identity_approval_required")
	case errors.Is(err, persistence.ErrRecordingIdentityStale), errors.Is(err, persistence.ErrPublicationAdmissionConflict),
		errors.Is(err, persistence.ErrIncomingMatchConflict), errors.Is(err, persistence.ErrLibraryReleaseRematchConflict):
		return huma.Error409Conflict("recording_identity_stale")
	case errors.Is(err, persistence.ErrRecordingIdentityBlocked), errors.Is(err, persistence.ErrCatalogDisabled),
		errors.Is(err, service.ErrMusicBrainzConfigurationMissing), errors.Is(err, persistence.ErrMusicBrainzTTLCooling),
		errors.Is(err, persistence.ErrMatchingAlbumReview), errors.Is(err, catalog.ErrIncomplete):
		return huma.Error409Conflict("recording_identity_blocked")
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, persistence.ErrLibraryReleaseNotFound):
		return huma.Error404NotFound("recording_identity_not_found")
	case errors.Is(err, service.ErrLibraryReleaseRematchUnavailable), errors.Is(err, persistence.ErrCatalogPriorityBusy),
		errors.Is(err, persistence.ErrMatchingLocalCatalogLocked):
		return huma.Error503ServiceUnavailable("recording_identity_unavailable")
	default:
		return huma.Error500InternalServerError("recording_identity_failed")
	}
}
