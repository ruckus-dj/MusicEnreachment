package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"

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
	SetMetadataEdition(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error
	SetMetadataEditionIfCurrent(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) error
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

type MetadataEditionWriteTarget struct {
	MetadataEditionTarget
	ExpectedToken string `query:"expected_token" pattern:"^[0-9a-f]{64}$" doc:"Token returned by the album metadata-source read."`
}

// A malformed parameter must not turn a conditional position write into
// an unconditional command or an album-wide change.
func (target *MetadataEditionWriteTarget) Resolve(ctx huma.Context) []error {
	params, err := url.ParseQuery(ctx.URL().RawQuery)
	if err != nil {
		return []error{huma.Error400BadRequest("invalid metadata edition query")}
	}
	for name, value := range map[string]string{"position_id": target.PositionID, "expected_token": target.ExpectedToken} {
		if values, ok := params[name]; ok && (len(values) != 1 || value == "" || values[0] != value) {
			return []error{huma.Error400BadRequest("invalid " + name)}
		}
	}
	return nil
}

type metadataEditionInput struct {
	MetadataEditionWriteTarget
	Body metadataEditionPin
}

type metadataEditionPin struct {
	ProviderReleaseID uuid.UUID `json:"provider_release_id"`
}

type albumReviewConfirmation struct {
	Token             string     `json:"token" minLength:"64" maxLength:"64"`
	ProviderReleaseID *uuid.UUID `json:"provider_release_id,omitempty"`
}

type metadataSourceInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
}

type metadataSourceOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         persistence.MetadataSource
}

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
		Summary: "Confirm the current album or pin a bound edition", Tags: []string{"Library"},
		DefaultStatus: http.StatusNoContent, Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *struct {
		ReleaseID uuid.UUID `path:"release_id"`
		Body      albumReviewConfirmation
	}) (*struct{}, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		var edition uuid.UUID
		if input.Body.ProviderReleaseID != nil {
			edition = *input.Body.ProviderReleaseID
			if edition == uuid.Nil {
				return nil, huma.Error400BadRequest("invalid provider release ID")
			}
		}
		err := store.ConfirmAlbumReview(ctx, input.ReleaseID, input.Body.Token, edition)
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

	huma.Register(api, huma.Operation{
		OperationID: "get-metadata-source", Method: http.MethodGet, Path: "/library/releases/{release_id}/metadata-source",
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
		return &metadataSourceOutput{CacheControl: "no-store", Body: result}, nil
	})
	const path = "/library/releases/{release_id}/metadata-edition"
	huma.Register(api, huma.Operation{
		OperationID: "get-metadata-edition", Method: http.MethodGet, Path: path,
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
	save := func(ctx context.Context, target MetadataEditionWriteTarget, edition uuid.UUID) (*struct{}, error) {
		if err := check(ctx, true); err != nil {
			return nil, err
		}
		position, err := target.position()
		if err != nil {
			return nil, err
		}
		if target.ExpectedToken != "" {
			err = store.SetMetadataEditionIfCurrent(ctx, target.ReleaseID, position, edition, target.ExpectedToken)
		} else {
			err = store.SetMetadataEdition(ctx, target.ReleaseID, position, edition)
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, huma.Error404NotFound("release not found")
		case errors.Is(err, persistence.ErrCatalogPriorityBusy):
			return nil, huma.Error503ServiceUnavailable("metadata source is busy")
		case errors.Is(err, persistence.ErrPublicationAdmissionConflict):
			return nil, huma.Error409Conflict("metadata source changed or edition is no longer bound")
		case err != nil:
			return nil, huma.Error500InternalServerError("failed to save metadata edition")
		}
		return nil, nil
	}
	huma.Register(api, huma.Operation{
		OperationID: "pin-metadata-edition", Method: http.MethodPut, Path: path,
		Summary: "Pin a bound edition for an album or position", Tags: []string{"Library"}, DefaultStatus: http.StatusNoContent, Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *metadataEditionInput) (*struct{}, error) {
		if input.Body.ProviderReleaseID == uuid.Nil {
			return nil, huma.Error400BadRequest("invalid provider release ID")
		}
		return save(ctx, input.MetadataEditionWriteTarget, input.Body.ProviderReleaseID)
	})
	huma.Register(api, huma.Operation{
		OperationID: "unpin-metadata-edition", Method: http.MethodDelete, Path: path,
		Summary: "Remove the pin for an album or position", Tags: []string{"Library"}, DefaultStatus: http.StatusNoContent, Errors: []int{400, 404, 409, 503},
	}, func(ctx context.Context, input *MetadataEditionWriteTarget) (*struct{}, error) {
		return save(ctx, *input, uuid.Nil)
	})
}
