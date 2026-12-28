package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type CatalogSettingsRepository interface {
	ReadCatalogPolicies(context.Context) ([]persistence.CatalogPolicy, error)
	ReadCatalogSearchIntervals(context.Context) ([]persistence.CatalogSearchInterval, error)
	SetCatalogSearchInterval(context.Context, string, int, int) error
	PreviewCatalogPriorities(context.Context) (persistence.CatalogPriorityPreview, error)
	ConfirmCatalogPriorities(context.Context, uuid.UUID, string) (persistence.CatalogPriorityConfirmation, error)
	SetCatalogPolicy(context.Context, string, int, bool) error
	UpdateCatalogPolicies(context.Context, []persistence.CatalogPolicy, []persistence.CatalogPreference) error
	ReadMetadataSource(context.Context, uuid.UUID) (persistence.MetadataSource, error)
	ReadMetadataEditionSettings(context.Context, uuid.UUID, uuid.UUID) (persistence.MetadataEditionSettings, error)
	ConfirmAlbumReview(context.Context, uuid.UUID, string, uuid.UUID) error
	PreviewMetadataSource(context.Context, persistence.MetadataSourceIntent) (persistence.MetadataSourcePreview, error)
	PrepareMetadataSourceLyrics(context.Context, persistence.MetadataSourceIntent, string, bool) (int, error)
	ConfirmMetadataSource(context.Context, uuid.UUID, persistence.MetadataSourceIntent, string, bool) (persistence.MetadataSourceConfirmation, error)
	ReadMetadataSourceReceipt(context.Context, uuid.UUID, uuid.UUID) (persistence.MetadataSourceConfirmation, error)
}

type catalogPoliciesOutput struct{ Body []persistence.CatalogPolicy }

type catalogPreviewOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         persistence.CatalogPriorityPreview
}

type catalogConfirmInput struct {
	Body struct {
		RequestID uuid.UUID `json:"request_id"`
		Token     string    `json:"token" pattern:"^[0-9a-f]{64}$"`
	}
}

type catalogConfirmOutput struct {
	Body persistence.CatalogPriorityConfirmation
}

type catalogPoliciesUpdate struct {
	Expected []persistence.CatalogPolicy     `json:"expected" minItems:"2" maxItems:"2"`
	Desired  []persistence.CatalogPreference `json:"desired" minItems:"2" maxItems:"2"`
}

type CatalogTarget struct {
	Code string `path:"code" enum:"musicbrainz,local"`
}

type catalogSearchIntervalsOutput struct {
	Body []persistence.CatalogSearchInterval
}

type catalogSearchIntervalInput struct {
	CatalogTarget
	Body catalogSearchIntervalUpdate
}

type catalogSearchIntervalUpdate struct {
	ExpectedSearchIntervalHours int `json:"expected_search_interval_hours" minimum:"1" maximum:"2562047"`
	SearchIntervalHours         int `json:"search_interval_hours" minimum:"1" maximum:"2562047"`
}

type catalogPolicyInput struct {
	CatalogTarget
	Body catalogPolicyUpdate
}

type catalogPolicyUpdate struct {
	Priority int  `json:"priority" minimum:"1" maximum:"2147483647" doc:"Lower numbers rank first. MusicBrainz wins ties."`
	Enabled  bool `json:"enabled"`
}

type MetadataEditionTarget struct {
	ReleaseID  uuid.UUID `path:"release_id"`
	PositionID string    `query:"position_id" format:"uuid" doc:"Omit to address the album."`
}

// Only omission may leave an ID unset. A pointer would also accept JSON null.
type metadataSourceID struct{ uuid.UUID }

func (metadataSourceID) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: "string", Format: "uuid"}
}

func (id *metadataSourceID) UnmarshalJSON(data []byte) error {
	var value uuid.UUID
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value == uuid.Nil {
		return errors.New("expected a non-zero metadata source UUID")
	}
	id.UUID = value
	return nil
}

type MetadataSourceCommand struct {
	Scope             string           `json:"scope" enum:"album,position"`
	Action            string           `json:"action" enum:"pin,unpin"`
	PositionID        metadataSourceID `json:"position_id,omitempty" nullable:"false"`
	ProviderReleaseID metadataSourceID `json:"provider_release_id,omitempty" nullable:"false"`
}

func (command MetadataSourceCommand) intent(release uuid.UUID) (persistence.MetadataSourceIntent, error) {
	intent := persistence.MetadataSourceIntent{
		ReleaseID: release, PositionID: command.PositionID.UUID, ProviderReleaseID: command.ProviderReleaseID.UUID,
	}
	if release == uuid.Nil || (command.Scope != "album" && command.Scope != "position") ||
		(command.Action != "pin" && command.Action != "unpin") ||
		(command.Scope == "position") != (intent.PositionID != uuid.Nil) ||
		(command.Action == "pin") != (intent.ProviderReleaseID != uuid.Nil) {
		return intent, huma.Error400BadRequest("invalid metadata source scope or action")
	}
	return intent, nil
}

type metadataSourcePrepare struct {
	MetadataSourceCommand
	Token string `json:"token" pattern:"^[0-9a-f]{64}$"`
	Retry bool   `json:"retry,omitempty"`
}

type metadataSourceConfirm struct {
	MetadataSourceCommand
	RequestID           uuid.UUID `json:"request_id"`
	Token               string    `json:"token" pattern:"^[0-9a-f]{64}$"`
	AllowFullProjection bool      `json:"allow_full_projection,omitempty"`
}

type albumReviewConfirmation struct {
	Token string `json:"token" minLength:"64" maxLength:"64"`
}

type metadataSourceInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
}

type metadataSourceOutput struct{ Body persistence.MetadataSource }

type metadataEditionOutput struct {
	Body persistence.MetadataEditionSettings
}

func (target MetadataEditionTarget) position() (uuid.UUID, error) {
	if target.ReleaseID == uuid.Nil {
		return uuid.Nil, huma.Error400BadRequest("invalid release ID")
	}
	if target.PositionID == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(target.PositionID)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, huma.Error400BadRequest("invalid position ID")
	}
	return id, nil
}

func registerCatalogSettings(api huma.API, deps Dependencies) {
	store := deps.CatalogSettings
	check := func(ctx context.Context, write bool) error {
		if store == nil {
			return huma.Error503ServiceUnavailable("catalog settings are unavailable")
		}
		if !write {
			return nil
		}
		if err := requireSetupComplete(ctx, deps.Setup); err != nil {
			return err
		}
		return requireSupportedPlatform(deps.Setup)
	}
	const policies = "/settings/catalogs"
	huma.Register(api, huma.Operation{
		OperationID: "get-catalog-policies", Method: http.MethodGet, Path: policies,
		Summary: "Read catalog priorities and availability", Tags: []string{"Settings"},
	}, func(ctx context.Context, _ *struct{}) (*catalogPoliciesOutput, error) {
		if err := check(ctx, false); err != nil {
			return nil, err
		}
		values, err := store.ReadCatalogPolicies(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read catalog policies")
		}
		return &catalogPoliciesOutput{Body: values}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "get-catalog-search-intervals", Method: http.MethodGet, Path: policies + "/search-intervals",
		Summary: "Read catalog search intervals", Tags: []string{"Settings"},
		Errors: []int{http.StatusServiceUnavailable},
	}, func(ctx context.Context, _ *struct{}) (*catalogSearchIntervalsOutput, error) {
		if err := check(ctx, false); err != nil {
			return nil, err
		}
		values, err := store.ReadCatalogSearchIntervals(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read catalog search intervals")
		}
		return &catalogSearchIntervalsOutput{Body: values}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "update-catalog-search-interval", Method: http.MethodPut, Path: policies + "/{code}/search-interval",
		Summary: "Set catalog search interval", Tags: []string{"Settings"}, DefaultStatus: http.StatusNoContent,
		Errors: []int{http.StatusConflict, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *catalogSearchIntervalInput) (*struct{}, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		err := store.SetCatalogSearchInterval(ctx, input.Code, input.Body.ExpectedSearchIntervalHours, input.Body.SearchIntervalHours)
		if errors.Is(err, persistence.ErrCatalogSearchIntervalConflict) {
			return nil, huma.Error409Conflict("catalog search interval changed")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to save catalog search interval")
		}
		return nil, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "preview-catalog-priorities", Method: http.MethodGet, Path: policies + "/preview",
		Summary: "Preview saved catalog priorities for published albums", Tags: []string{"Settings"},
		Errors: []int{http.StatusServiceUnavailable},
	}, func(ctx context.Context, _ *struct{}) (*catalogPreviewOutput, error) {
		if err := check(ctx, false); err != nil {
			return nil, err
		}
		preview, err := store.PreviewCatalogPriorities(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to preview catalog priorities")
		}
		return &catalogPreviewOutput{CacheControl: "no-store", Body: preview}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "confirm-catalog-priorities", Method: http.MethodPost, Path: policies + "/confirm",
		Summary: "Apply previewed catalog priorities to published albums", Tags: []string{"Settings"},
		Errors: []int{http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *catalogConfirmInput) (*catalogConfirmOutput, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		if input.Body.RequestID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid request ID")
		}
		result, err := store.ConfirmCatalogPriorities(ctx, input.Body.RequestID, input.Body.Token)
		switch {
		case errors.Is(err, persistence.ErrCatalogPriorityBusy):
			return nil, huma.Error503ServiceUnavailable("catalog_priority_busy")
		case errors.Is(err, persistence.ErrLocalOutputUnconfirmed):
			return nil, huma.Error409Conflict("local_output_unconfirmed")
		case errors.Is(err, persistence.ErrPublicationAdmissionConflict):
			return nil, huma.Error409Conflict("catalog priority confirmation conflict")
		case err != nil:
			return nil, huma.Error500InternalServerError("failed to confirm catalog priorities")
		}
		return &catalogConfirmOutput{Body: result}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "update-catalog-policies", Method: http.MethodPut, Path: policies,
		Summary: "Reorder catalogs or toggle one catalog for new decisions", Tags: []string{"Settings"}, DefaultStatus: http.StatusNoContent,
		Errors: []int{http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *struct{ Body catalogPoliciesUpdate }) (*struct{}, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		err := store.UpdateCatalogPolicies(ctx, input.Body.Expected, input.Body.Desired)
		switch {
		case errors.Is(err, persistence.ErrCatalogPolicyInvalid):
			return nil, huma.Error400BadRequest("invalid catalog policy change")
		case errors.Is(err, persistence.ErrCatalogPolicyConflict):
			return nil, huma.Error409Conflict("catalog policies changed")
		case err != nil:
			return nil, huma.Error500InternalServerError("failed to save catalog policies")
		}
		return nil, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "update-catalog-policy", Method: http.MethodPut, Path: policies + "/{code}",
		Summary: "Set catalog policy for new decisions", Tags: []string{"Settings"}, DefaultStatus: http.StatusNoContent,
		Errors: []int{http.StatusConflict, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *catalogPolicyInput) (*struct{}, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		if err := store.SetCatalogPolicy(ctx, input.Code, input.Body.Priority, input.Body.Enabled); err != nil {
			return nil, huma.Error500InternalServerError("failed to save catalog policy")
		}
		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "confirm-album-review", Method: http.MethodPost, Path: "/library/releases/{release_id}/matching-review",
		Summary: "Confirm the current album matching", Tags: []string{"Library"},
		DefaultStatus: http.StatusNoContent, Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *struct {
		ReleaseID uuid.UUID `path:"release_id"`
		Body      albumReviewConfirmation
	}) (*struct{}, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		if input.ReleaseID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid release ID")
		}
		err := store.ConfirmAlbumReview(ctx, input.ReleaseID, input.Body.Token, uuid.Nil)
		switch {
		case errors.Is(err, persistence.ErrLocalOutputUnconfirmed):
			return nil, huma.Error409Conflict("local_output_unconfirmed")
		case errors.Is(err, sql.ErrNoRows):
			return nil, huma.Error404NotFound("release not found")
		case errors.Is(err, persistence.ErrPublicationAdmissionConflict):
			return nil, huma.Error409Conflict("album changed or edition does not cover every published position")
		case err != nil:
			return nil, huma.Error500InternalServerError("failed to confirm album review")
		}
		return nil, nil
	})

	noStore := huma.Middlewares{func(ctx huma.Context, next func(huma.Context)) {
		ctx.SetHeader("Cache-Control", "no-store")
		next(ctx)
	}}
	const sourcePath = "/library/releases/{release_id}/metadata-source"
	huma.Register(api, huma.Operation{
		OperationID: "get-metadata-source", Method: http.MethodGet, Path: sourcePath, Middlewares: noStore,
		Summary: "Read album and track metadata sources and pin eligibility", Tags: []string{"Library"}, Errors: []int{400, 404, 503},
	}, func(ctx context.Context, input *metadataSourceInput) (*metadataSourceOutput, error) {
		if err := check(ctx, false); err != nil {
			return nil, err
		}
		if input.ReleaseID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid release ID")
		}
		result, err := store.ReadMetadataSource(ctx, input.ReleaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound("release not found")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read metadata source")
		}
		return &metadataSourceOutput{Body: result}, nil
	})
	const path = "/library/releases/{release_id}/metadata-edition"
	huma.Register(api, huma.Operation{
		OperationID: "get-metadata-edition", Method: http.MethodGet, Path: path, Middlewares: noStore,
		Summary: "Read bound editions, effective selection and pins", Tags: []string{"Library"}, Errors: []int{400, 404, 503},
	}, func(ctx context.Context, input *MetadataEditionTarget) (*metadataEditionOutput, error) {
		if err := check(ctx, false); err != nil {
			return nil, err
		}
		position, err := input.position()
		if err != nil {
			return nil, err
		}
		result, err := store.ReadMetadataEditionSettings(ctx, input.ReleaseID, position)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound("release or position not found")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read metadata edition")
		}
		return &metadataEditionOutput{Body: result}, nil
	})
	type previewOutput struct {
		Body persistence.MetadataSourcePreview
	}
	type confirmationOutput struct {
		Body persistence.MetadataSourceConfirmation
	}
	huma.Register(api, huma.Operation{
		OperationID: "preview-metadata-source", Method: http.MethodPost, Path: sourcePath + "/preview",
		Summary: "Preview a metadata source change", Tags: []string{"Library"}, Middlewares: noStore,
		Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *struct {
		ReleaseID uuid.UUID `path:"release_id"`
		Body      MetadataSourceCommand
	}) (*previewOutput, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		intent, err := input.Body.intent(input.ReleaseID)
		if err != nil {
			return nil, err
		}
		result, err := store.PreviewMetadataSource(ctx, intent)
		if err != nil {
			return nil, metadataSourceError(err)
		}
		return &previewOutput{Body: result}, nil
	})
	// Only the two references allow null. Both fields are always serialized.
	state := api.OpenAPI().Components.Schemas.SchemaFromRef("#/components/schemas/MetadataSourceState")
	for _, name := range []string{"effective", "saved"} {
		state.Properties[name] = &huma.Schema{AnyOf: []*huma.Schema{state.Properties[name], {Type: "null"}}}
	}
	type prepareOutput struct {
		Body struct {
			Queued int `json:"queued"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "prepare-metadata-source-lyrics", Method: http.MethodPost, Path: sourcePath + "/prepare-lyrics",
		Summary: "Prepare lyrics and preview again before confirming", Tags: []string{"Library"}, Middlewares: noStore,
		DefaultStatus: http.StatusAccepted, Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *struct {
		ReleaseID uuid.UUID `path:"release_id"`
		Body      metadataSourcePrepare
	}) (*prepareOutput, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		intent, err := input.Body.intent(input.ReleaseID)
		if err != nil {
			return nil, err
		}
		out := new(prepareOutput)
		out.Body.Queued, err = store.PrepareMetadataSourceLyrics(ctx, intent, input.Body.Token, input.Body.Retry)
		if err != nil {
			return nil, metadataSourceError(err)
		}
		return out, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "confirm-metadata-source", Method: http.MethodPost, Path: sourcePath + "/confirm",
		Summary: "Confirm a previewed metadata source change", Tags: []string{"Library"}, Middlewares: noStore,
		Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *struct {
		ReleaseID uuid.UUID `path:"release_id"`
		Body      metadataSourceConfirm
	}) (*confirmationOutput, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		body := input.Body
		intent, err := body.intent(input.ReleaseID)
		if err != nil {
			return nil, err
		}
		if body.RequestID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid request ID")
		}
		result, err := store.ConfirmMetadataSource(ctx, body.RequestID, intent, body.Token, body.AllowFullProjection)
		if err != nil {
			return nil, metadataSourceError(err)
		}
		return &confirmationOutput{Body: result}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "get-metadata-source-receipt", Method: http.MethodGet, Path: sourcePath + "/receipts/{request_id}",
		Summary: "Read a committed metadata source change", Tags: []string{"Library"}, Middlewares: noStore,
		Errors: []int{400, 404, 503},
	}, func(ctx context.Context, input *struct {
		ReleaseID uuid.UUID `path:"release_id"`
		RequestID uuid.UUID `path:"request_id"`
	}) (*confirmationOutput, error) {
		if err := check(ctx, false); err != nil {
			return nil, err
		}
		if input.ReleaseID == uuid.Nil || input.RequestID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid release or request ID")
		}
		result, err := store.ReadMetadataSourceReceipt(ctx, input.ReleaseID, input.RequestID)
		if err != nil {
			return nil, metadataSourceError(err)
		}
		return &confirmationOutput{Body: result}, nil
	})
}

func metadataSourceError(err error) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return huma.Error404NotFound("release or request not found")
	case errors.Is(err, persistence.ErrCatalogPriorityBusy):
		return huma.Error503ServiceUnavailable("metadata source is busy")
	case errors.Is(err, persistence.ErrPublicationAdmissionConflict), errors.Is(err, persistence.ErrLocalOutputUnconfirmed):
		return huma.Error409Conflict("metadata source preview is stale or blocked")
	default:
		return huma.Error500InternalServerError("metadata source operation failed")
	}
}
