package api

import (
	"net/http"

	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func HandlerWithSetup(setup *service.SetupService) http.Handler {
	return HandlerWithDependencies(Dependencies{Setup: setup})
}
