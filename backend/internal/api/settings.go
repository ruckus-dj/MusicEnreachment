package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type UpdateSettingsInput struct {
	Body UpdateSettingsBody `json:"body"`
}

type UpdateSettingsBody struct {
	OutputDirectory               string                      `json:"output_directory,omitempty" maxLength:"4096"`
	WorkDirectory                 *string                     `json:"work_directory,omitempty" maxLength:"4096"`
	PublicationFormat             string                      `json:"publication_format,omitempty" enum:"source,mka,m4a"`
	PublicationPathTemplate       *string                     `json:"publication_path_template,omitempty" maxLength:"4096"`
	PublicationRemoveSources      *bool                       `json:"publication_remove_sources,omitempty"`
	PublicationAutoCompleteAlbums *bool                       `json:"publication_auto_complete_albums,omitempty"`
	SourceFileConcurrency         *int                        `json:"source_file_concurrency,omitempty" minimum:"1" maximum:"32"`
	MatchingPairThreshold         *float64                    `json:"matching_pair_threshold,omitempty" minimum:"0" maximum:"1"`
	Expected                      *UpdateSettingsExpectedBody `json:"expected,omitempty"`
}

type UpdateSettingsExpectedBody struct {
	WorkDirectory                 *string  `json:"work_directory,omitempty" maxLength:"4096"`
	OutputDirectory               *string  `json:"output_directory,omitempty" maxLength:"4096"`
	PublicationFormat             *string  `json:"publication_format,omitempty"`
	PublicationPathTemplate       *string  `json:"publication_path_template,omitempty" maxLength:"4096"`
	PublicationRemoveSources      *bool    `json:"publication_remove_sources,omitempty"`
	PublicationAutoCompleteAlbums *bool    `json:"publication_auto_complete_albums,omitempty"`
	SourceFileConcurrency         *int     `json:"source_file_concurrency,omitempty" minimum:"1" maximum:"32"`
	MatchingPairThreshold         *float64 `json:"matching_pair_threshold,omitempty" minimum:"0" maximum:"1"`
}

type UpdateMusicBrainzInput struct {
	Body UpdateMusicBrainzBody `json:"body"`
}

type UpdateMusicBrainzBody struct {
	MetadataTTLHours       *int                               `json:"metadata_ttl_hours,omitempty" minimum:"24" maximum:"2562047"`
	Mode                   *string                            `json:"mode,omitempty" enum:"public,self-hosted"`
	BaseURL                *string                            `json:"base_url,omitempty" maxLength:"2048"`
	SelfHostedThrottle     *bool                              `json:"self_hosted_throttle,omitempty"`
	SelfHostedDelaySeconds *float64                           `json:"self_hosted_delay_seconds,omitempty" minimum:"0" maximum:"60"`
	Expected               *UpdateMusicBrainzExpectedBody     `json:"expected"`
	BasicAuth              *settings.MusicBrainzBasicAuthEdit `json:"basic_auth,omitempty"`
}

type UpdateMusicBrainzExpectedBody struct {
	MetadataTTLHours       *int     `json:"metadata_ttl_hours,omitempty" minimum:"24" maximum:"2562047"`
	Mode                   *string  `json:"mode,omitempty" enum:"public,self-hosted"`
	BaseURL                *string  `json:"base_url,omitempty" maxLength:"2048"`
	SelfHostedThrottle     *bool    `json:"self_hosted_throttle,omitempty"`
	SelfHostedDelaySeconds *float64 `json:"self_hosted_delay_seconds,omitempty" minimum:"0" maximum:"60"`
	ConfigurationIdentity  *string  `json:"configuration_identity,omitempty"`
}

type UpdateLRCLIBInput struct {
	Body UpdateLRCLIBBody `json:"body"`
}

type UpdateLRCLIBBody struct {
	Enabled bool `json:"enabled"`
}

type UpdateLogLevelInput struct {
	Body UpdateLogLevelBody `json:"body"`
}

type UpdateLogLevelBody struct {
	Level string `json:"level" enum:"debug,info,warn,error"`
}

type UpdateAcoustIDApplicationKeyInput struct {
	Body UpdateAcoustIDApplicationKeyBody `json:"body"`
}

type UpdateAcoustIDApplicationKeyBody struct {
	Key string `json:"key" writeOnly:"true"`
}

type UpdateAcoustIDKeysInput struct {
	Body UpdateAcoustIDKeysBody `json:"body"`
}

type UpdateAcoustIDKeysBody struct {
	ApplicationKey *string `json:"application_key,omitempty" writeOnly:"true"`
	UserKey        *string `json:"user_key,omitempty" writeOnly:"true"`
}

type SetGitHubTokenInput struct {
	Body SetGitHubTokenBody `json:"body"`
}
type SetGitHubTokenBody struct {
	Token string `json:"token" maxLength:"512"`
}

type CheckSettingsMusicBrainzOutput struct {
	Body CheckMusicBrainzBody `json:"body"`
}

type CheckSettingsMusicBrainzInput struct {
	ConfigurationIdentity    string `query:"configuration_identity"`
	hasConfigurationIdentity bool
}

func (input *CheckSettingsMusicBrainzInput) Resolve(ctx huma.Context) []error {
	url := ctx.URL()
	input.hasConfigurationIdentity = url.Query().Has("configuration_identity")
	return nil
}

type UpdateMusicBrainzOutput struct {
	ConfigurationIdentity string `header:"X-MusicBrainz-Configuration-Identity"`
}

type MediaPolicyInput struct {
	Body domain.MediaPolicy
}

type MediaPolicyOutput struct {
	Body domain.MediaPolicy
}

func registerSettings(api huma.API, setup *service.SetupService) {
	huma.Register(api, huma.Operation{
		OperationID: "get-media-policy", Method: http.MethodGet, Path: "/settings/media-providers",
		Summary: "Read lyrics, cover and artist image provider settings", Tags: []string{"Settings"},
	}, func(ctx context.Context, _ *struct{}) (*MediaPolicyOutput, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		policy, err := setup.GetMediaPolicy(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("Media provider settings could not be read")
		}
		return &MediaPolicyOutput{Body: policy}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "update-media-policy", Method: http.MethodPut, Path: "/settings/media-providers",
		Summary: "Set lyrics, cover and artist image provider settings", Tags: []string{"Settings"},
	}, func(ctx context.Context, input *MediaPolicyInput) (*struct{}, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.SetMediaPolicy(ctx, input.Body); err != nil {
			if errors.Is(err, settings.ErrMediaPolicy) {
				return nil, huma.Error422UnprocessableEntity("Invalid media provider settings")
			}
			return nil, huma.Error500InternalServerError("Media provider settings could not be saved")
		}
		return nil, nil
	})

	huma.Register(api, huma.Operation{OperationID: "set-github-token", Method: http.MethodPut, Path: "/settings/github/token", Summary: "Set GitHub token", Tags: []string{"Settings"}}, func(ctx context.Context, input *SetGitHubTokenInput) (*struct{}, error) {
		if setup == nil {
			return nil, huma.Error503ServiceUnavailable("settings service is unavailable")
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.SetGitHubToken(ctx, input.Body.Token); err != nil {
			switch {
			case errors.Is(err, service.ErrGitHubTokenMalformed):
				return nil, huma.Error400BadRequest("GitHub token has an invalid format")
			case errors.Is(err, service.ErrGitHubTokenRejected):
				return nil, huma.Error401Unauthorized("GitHub rejected the token; check that it is valid")
			case errors.Is(err, service.ErrGitHubTokenValidationUnavailable):
				return nil, huma.Error502BadGateway("GitHub token validation is temporarily unavailable")
			case errors.Is(err, service.ErrGitHubTokenRateLimited):
				return nil, huma.Error502BadGateway(err.Error())
			default:
				return nil, huma.Error500InternalServerError("failed to save GitHub token")
			}
		}
		return nil, nil
	})
	huma.Register(api, huma.Operation{OperationID: "delete-github-token", Method: http.MethodDelete, Path: "/settings/github/token", Summary: "Delete GitHub token", Tags: []string{"Settings"}}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if setup == nil {
			return nil, huma.Error503ServiceUnavailable("settings service is unavailable")
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.DeleteGitHubToken(ctx); err != nil {
			return nil, huma.Error500InternalServerError("failed to delete GitHub token")
		}
		return nil, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "get-settings", Method: http.MethodGet, Path: "/settings",
		Summary: "Read runtime settings and health", Tags: []string{"Settings"},
	}, func(ctx context.Context, _ *struct{}) (*SetupStateOutput, error) {
		if setup == nil {
			return nil, huma.Error503ServiceUnavailable("settings service is unavailable")
		}
		state, err := setup.State(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read settings")
		}
		return setupStateOutput(state), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "update-settings", Method: http.MethodPut, Path: "/settings/runtime",
		Summary: "Update runtime settings", Tags: []string{"Settings"},
	}, func(ctx context.Context, input *UpdateSettingsInput) (*struct{}, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		var outputDirectory, publicationFormat *string
		if input.Body.OutputDirectory != "" {
			outputDirectory = &input.Body.OutputDirectory
		}
		if input.Body.PublicationFormat != "" {
			publicationFormat = &input.Body.PublicationFormat
		}
		expected := input.Body.Expected
		hasChanges := input.Body.WorkDirectory != nil || input.Body.OutputDirectory != "" || publicationFormat != nil ||
			input.Body.PublicationPathTemplate != nil || input.Body.PublicationRemoveSources != nil ||
			input.Body.PublicationAutoCompleteAlbums != nil || input.Body.SourceFileConcurrency != nil ||
			input.Body.MatchingPairThreshold != nil
		if hasChanges && (expected == nil ||
			(input.Body.WorkDirectory != nil && expected.WorkDirectory == nil) ||
			(input.Body.OutputDirectory != "" && expected.OutputDirectory == nil) ||
			(publicationFormat != nil && expected.PublicationFormat == nil) ||
			(input.Body.PublicationPathTemplate != nil && expected.PublicationPathTemplate == nil) ||
			(input.Body.PublicationRemoveSources != nil && expected.PublicationRemoveSources == nil) ||
			(input.Body.PublicationAutoCompleteAlbums != nil && expected.PublicationAutoCompleteAlbums == nil) ||
			(input.Body.SourceFileConcurrency != nil && expected.SourceFileConcurrency == nil) ||
			(input.Body.MatchingPairThreshold != nil && expected.MatchingPairThreshold == nil)) {
			return nil, huma.Error422UnprocessableEntity("expected saved settings are required for every changed field")
		}
		var expectedValues *settings.RuntimeSettingsExpected
		if expected != nil {
			expectedValues = &settings.RuntimeSettingsExpected{
				WorkDirectory: expected.WorkDirectory, OutputDirectory: expected.OutputDirectory,
				PublicationFormat: expected.PublicationFormat, PublicationPathTemplate: expected.PublicationPathTemplate,
				PublicationRemoveSources:      expected.PublicationRemoveSources,
				PublicationAutoCompleteAlbums: expected.PublicationAutoCompleteAlbums,
				SourceFileConcurrency:         expected.SourceFileConcurrency,
				MatchingPairThreshold:         expected.MatchingPairThreshold,
			}
		}
		if err := setup.SaveRuntimeUpdate(ctx, service.RuntimeUpdateRequest{
			OutputDirectory: outputDirectory, WorkDirectory: input.Body.WorkDirectory, PublicationFormat: publicationFormat,
			PublicationPathTemplate:       input.Body.PublicationPathTemplate,
			PublicationRemoveSources:      input.Body.PublicationRemoveSources,
			PublicationAutoCompleteAlbums: input.Body.PublicationAutoCompleteAlbums,
			SourceFileConcurrency:         input.Body.SourceFileConcurrency,
			MatchingPairThreshold:         input.Body.MatchingPairThreshold, Expected: expectedValues,
		}); err != nil {
			if errors.Is(err, service.ErrSettingsConflict) {
				return nil, huma.Error409Conflict("settings changed since this draft was opened")
			}
			return nil, huma.Error400BadRequest("settings could not be saved")
		}
		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "update-musicbrainz-settings", Method: http.MethodPut, Path: "/settings/musicbrainz",
		Summary: "Update MusicBrainz mode and endpoint", Tags: []string{"Settings"}, DefaultStatus: http.StatusNoContent,
	}, func(ctx context.Context, input *UpdateMusicBrainzInput) (*UpdateMusicBrainzOutput, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		targetChanged := input.Body.Mode != nil || input.Body.BaseURL != nil
		if (input.Body.Mode == nil) != (input.Body.BaseURL == nil) ||
			(input.Body.Expected != nil && (input.Body.Expected.Mode == nil) != (input.Body.Expected.BaseURL == nil)) {
			return nil, huma.Error422UnprocessableEntity("MusicBrainz mode and base URL must be supplied together")
		}
		if input.Body.Expected == nil && (targetChanged || input.Body.SelfHostedThrottle != nil || input.Body.SelfHostedDelaySeconds != nil || input.Body.MetadataTTLHours != nil || input.Body.BasicAuth != nil) {
			return nil, huma.Error422UnprocessableEntity("expected MusicBrainz settings are required")
		}
		if targetChanged && (input.Body.Expected.Mode == nil || input.Body.Expected.BaseURL == nil) {
			return nil, huma.Error422UnprocessableEntity("expected MusicBrainz target is required when changing the target")
		}
		if !targetChanged && input.Body.Expected != nil && (input.Body.Expected.Mode != nil || input.Body.Expected.BaseURL != nil) {
			return nil, huma.Error422UnprocessableEntity("MusicBrainz target expectation requires a target update")
		}
		if (input.Body.SelfHostedThrottle != nil && input.Body.Expected.SelfHostedThrottle == nil) ||
			(input.Body.SelfHostedDelaySeconds != nil && input.Body.Expected.SelfHostedDelaySeconds == nil) ||
			(input.Body.MetadataTTLHours != nil && input.Body.Expected.MetadataTTLHours == nil) {
			return nil, huma.Error422UnprocessableEntity("expected saved provider settings are required for every changed field")
		}
		var expected settings.MusicBrainzSettingsExpected
		if input.Body.Expected != nil {
			expected.Mode, expected.BaseURL = input.Body.Expected.Mode, input.Body.Expected.BaseURL
			expected.SelfHostedThrottle = input.Body.Expected.SelfHostedThrottle
			expected.SelfHostedDelaySeconds = input.Body.Expected.SelfHostedDelaySeconds
			expected.MetadataTTLHours = input.Body.Expected.MetadataTTLHours
			expected.ConfigurationIdentity = input.Body.Expected.ConfigurationIdentity
		}
		expected.MetadataTTLHoursUpdate = input.Body.MetadataTTLHours
		identity, err := setup.SaveMusicBrainzSettingsWithIdentity(ctx, input.Body.Mode, input.Body.BaseURL, expected, input.Body.SelfHostedThrottle, input.Body.SelfHostedDelaySeconds, input.Body.BasicAuth)
		if err != nil {
			if errors.Is(err, service.ErrSettingsConflict) {
				return nil, huma.Error409Conflict("MusicBrainz settings changed since this draft was opened")
			}
			return nil, huma.Error400BadRequest("MusicBrainz settings are invalid")
		}
		return &UpdateMusicBrainzOutput{ConfigurationIdentity: identity}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "check-settings-musicbrainz", Method: http.MethodPost, Path: "/settings/musicbrainz/check",
		Summary: "Check MusicBrainz connectivity", Tags: []string{"Settings"},
	}, func(ctx context.Context, input *CheckSettingsMusicBrainzInput) (*CheckSettingsMusicBrainzOutput, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		var err error
		if input.hasConfigurationIdentity {
			err = setup.CheckMusicBrainzWithIdentity(ctx, input.ConfigurationIdentity)
		} else {
			err = setup.CheckMusicBrainz(ctx)
		}
		if errors.Is(err, service.ErrSettingsConflict) {
			return nil, huma.Error409Conflict("MusicBrainz configuration changed")
		}
		if errors.Is(err, service.ErrMusicBrainzAuthenticationRejected) {
			return &CheckSettingsMusicBrainzOutput{Body: CheckMusicBrainzBody{Success: false, Error: "MusicBrainz authentication failed. Check your credentials."}}, nil
		}
		if err != nil {
			return &CheckSettingsMusicBrainzOutput{Body: CheckMusicBrainzBody{Success: false, Error: "MusicBrainz connectivity check failed. Retry the check."}}, nil
		}
		return &CheckSettingsMusicBrainzOutput{Body: CheckMusicBrainzBody{Success: true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "update-lrclib-setting", Method: http.MethodPut, Path: "/settings/lrclib",
		Summary: "Enable or disable LRCLIB", Tags: []string{"Settings"},
	}, func(ctx context.Context, input *UpdateLRCLIBInput) (*struct{}, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.SetLRCLIBEnabled(ctx, input.Body.Enabled); err != nil {
			return nil, huma.Error500InternalServerError("LRCLIB setting could not be saved")
		}
		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "update-log-level", Method: http.MethodPut, Path: "/settings/log-level",
		Summary: "Set runtime log level", Tags: []string{"Settings"},
	}, func(ctx context.Context, input *UpdateLogLevelInput) (*struct{}, error) {
		if err := requireSetupComplete(ctx, setup); err != nil {
			return nil, err
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.SetLogLevel(ctx, input.Body.Level); err != nil {
			return nil, huma.Error400BadRequest("log level could not be saved")
		}
		return nil, nil
	})

	saveKeys := func(ctx context.Context, applicationKey, userKey *string) (*struct{}, error) {
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		err := setup.SetAcoustIDKeys(ctx, applicationKey, userKey)
		switch {
		case err == nil:
			return nil, nil
		case errors.Is(err, settings.ErrAcoustIDConfigurationChanged):
			return nil, huma.Error409Conflict("AcoustID settings changed during verification")
		case errors.Is(err, service.ErrAcoustIDKeysIncomplete), errors.Is(err, service.ErrAcoustIDKeyRejected):
			return nil, huma.Error422UnprocessableEntity("invalid AcoustID credentials")
		case errors.Is(err, service.ErrAcoustIDKeyValidationUnavailable):
			return nil, huma.Error502BadGateway("AcoustID verification is temporarily unavailable")
		default:
			return nil, huma.Error500InternalServerError("AcoustID credentials could not be saved")
		}
	}
	keyErrors := []int{http.StatusConflict, http.StatusUnprocessableEntity, http.StatusBadGateway,
		http.StatusInternalServerError, http.StatusServiceUnavailable}
	huma.Register(api, huma.Operation{
		OperationID: "set-acoustid-keys", Method: http.MethodPut, Path: "/settings/acoustid/keys",
		Summary: "Verify and save AcoustID keys, retaining omitted values", Tags: []string{"Settings"},
		Errors: keyErrors,
	}, func(ctx context.Context, input *UpdateAcoustIDKeysInput) (*struct{}, error) {
		return saveKeys(ctx, input.Body.ApplicationKey, input.Body.UserKey)
	})
	huma.Register(api, huma.Operation{
		OperationID: "set-acoustid-application-key", Method: http.MethodPut, Path: "/settings/acoustid/application-key",
		Summary: "Replace the AcoustID application key using the saved user key", Tags: []string{"Settings"},
		Errors: keyErrors,
	}, func(ctx context.Context, input *UpdateAcoustIDApplicationKeyInput) (*struct{}, error) {
		return saveKeys(ctx, &input.Body.Key, nil)
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-acoustid-user-key", Method: http.MethodDelete, Path: "/settings/acoustid/user-key",
		Summary: "Delete the AcoustID user key", Tags: []string{"Settings"},
	}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.DeleteAcoustIDUserKey(ctx); err != nil {
			return nil, huma.Error500InternalServerError("AcoustID user key could not be deleted")
		}
		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-acoustid-application-key", Method: http.MethodDelete, Path: "/settings/acoustid/application-key",
		Summary: "Delete the AcoustID application key", Tags: []string{"Settings"},
	}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := setup.DeleteAcoustIDApplicationKey(ctx); err != nil {
			return nil, huma.Error500InternalServerError("AcoustID application key could not be deleted")
		}
		return nil, nil
	})
}
