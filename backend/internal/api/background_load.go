package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type BackgroundLoadSettingsUpdate struct {
	Values   settings.BackgroundLoadSettings `json:"values"`
	Expected settings.BackgroundLoadSettings `json:"expected"`
}

type BackgroundLoadSettingsInput struct {
	Body BackgroundLoadSettingsUpdate
}

type BackgroundLoadSettingsOutput struct {
	Body settings.BackgroundLoadSettings
}

func registerBackgroundLoadSettings(api huma.API, setup *service.SetupService, registry *settings.Registry) {
	const path = "/settings/background-load"
	huma.Register(api, huma.Operation{
		OperationID: "get-background-load-settings", Method: http.MethodGet, Path: path,
		Summary: "Read background load limits", Tags: []string{"Settings"},
	}, func(ctx context.Context, _ *struct{}) (*BackgroundLoadSettingsOutput, error) {
		if registry == nil {
			return nil, huma.Error503ServiceUnavailable("settings service is unavailable")
		}
		load, err := registry.ReadBackgroundLoadSettings(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read background load limits")
		}
		return &BackgroundLoadSettingsOutput{Body: load}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "update-background-load-settings", Method: http.MethodPut, Path: path,
		Summary: "Apply background load limits without restart", Tags: []string{"Settings"},
		Errors: []int{http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable},
	}, func(ctx context.Context, input *BackgroundLoadSettingsInput) (*BackgroundLoadSettingsOutput, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if registry == nil {
			return nil, huma.Error503ServiceUnavailable("settings service is unavailable")
		}
		err := registry.UpdateBackgroundLoadSettings(ctx, input.Body.Values, input.Body.Expected)
		switch {
		case errors.Is(err, settings.ErrInvalidBackgroundLoad):
			return nil, huma.Error400BadRequest(err.Error())
		case errors.Is(err, settings.ErrSettingsConflict):
			return nil, huma.Error409Conflict("background load limits changed since this draft was opened")
		case err != nil:
			return nil, huma.Error500InternalServerError("failed to save background load limits")
		default:
			return &BackgroundLoadSettingsOutput{Body: input.Body.Values}, nil
		}
	})
}
