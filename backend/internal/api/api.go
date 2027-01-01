package api

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
)

func New(router chi.Router) huma.API {
	config := huma.DefaultConfig("MeloTrove API", "0.0.0")
	config.Transformers = append(config.Transformers, redactAcoustIDKeyErrors, redactMusicBrainzInputErrors)
	return humachi.New(router, config)
}

func redactAcoustIDKeyErrors(ctx huma.Context, status string, response any) (any, error) {
	operation := ctx.Operation().OperationID
	if operation != "set-acoustid-application-key" && operation != "set-acoustid-keys" && operation != "set-github-token" || len(status) != 3 || status[0] != '4' {
		return response, nil
	}
	errorResponse, ok := response.(*huma.ErrorModel)
	if !ok {
		return response, nil
	}
	if operation == "set-github-token" && len(errorResponse.Errors) == 0 {
		return response, nil
	}
	if operation == "set-github-token" {
		errorResponse.Detail = "invalid GitHub token request"
	} else {
		errorResponse.Detail = "invalid AcoustID credentials request"
	}
	errorResponse.Errors = nil
	return errorResponse, nil
}

// Huma can include the raw body or invalid field value in pre-handler errors.
// The MusicBrainz write endpoints accept passwords in that body.
func redactMusicBrainzInputErrors(ctx huma.Context, status string, response any) (any, error) {
	var detail string
	switch ctx.Operation().OperationID {
	case "save-setup-musicbrainz", "update-musicbrainz-settings":
		detail = "Invalid MusicBrainz settings request."
	case "start-library-release-rematch-lookup":
		// A failed oneOf validation can echo the entire submitted URL.
		detail = "Invalid MusicBrainz rematch selection."
	default:
		return response, nil
	}
	model, ok := response.(*huma.ErrorModel)
	if !ok || len(status) != 3 || status[0] != '4' || len(model.Errors) == 0 {
		return response, nil
	}
	safe := *model
	safe.Detail = detail
	safe.Errors = nil
	return &safe, nil
}

func HandlerWithDependencies(dependencies Dependencies) http.Handler {
	router := chi.NewRouter()
	api := New(router)
	RegisterAll(api, dependencies)
	registerOperationEvents(router, dependencies)
	return router
}
