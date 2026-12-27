package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type catalogConfirmFake struct {
	CatalogSettingsRepository
	calls     int
	requestID uuid.UUID
	token     string
	err       error
}

func (fake *catalogConfirmFake) ConfirmCatalogPriorities(_ context.Context, requestID uuid.UUID, token string) (persistence.CatalogPriorityConfirmation, error) {
	fake.calls++
	fake.requestID, fake.token = requestID, token
	return persistence.CatalogPriorityConfirmation{Applied: 2}, fake.err
}

func TestConfirmCatalogPrioritiesHTTP(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}
	setup := service.NewSetup(&store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil)
	fake := &catalogConfirmFake{}
	handler := HandlerWithDependencies(Dependencies{Setup: setup, CatalogSettings: fake})
	const path = "/settings/catalogs/confirm"
	id := uuid.New()
	token := strings.Repeat("a", 64)
	body := `{"request_id":"` + id.String() + `","token":"` + token + `"}`

	for _, tc := range []struct {
		body string
		want int
	}{
		{strings.Replace(body, id.String(), uuid.Nil.String(), 1), http.StatusBadRequest},
		{strings.Replace(body, token, strings.ToUpper(token), 1), http.StatusUnprocessableEntity},
	} {
		response := libraryPublicationRequest(t, handler, http.MethodPost, path, tc.body)
		if response.Code != tc.want || fake.calls != 0 {
			t.Fatalf("invalid request %s: status=%d calls=%d", tc.body, response.Code, fake.calls)
		}
	}

	response := libraryPublicationRequest(t, handler, http.MethodPost, path, body)
	if response.Code != http.StatusOK || fake.calls != 1 || fake.requestID != id || fake.token != token {
		t.Fatalf("confirm status=%d calls=%d id=%s token=%q: %s", response.Code, fake.calls, fake.requestID, fake.token, response.Body)
	}
	var result struct {
		Applied int `json:"applied"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Applied != 2 {
		t.Fatalf("confirmation response: %s", response.Body)
	}

	for _, tc := range []struct {
		err  error
		want int
	}{
		{persistence.ErrPublicationAdmissionConflict, http.StatusConflict},
		{persistence.ErrLocalOutputUnconfirmed, http.StatusConflict},
		{persistence.ErrCatalogPriorityBusy, http.StatusServiceUnavailable},
		{errors.New("private storage detail"), http.StatusInternalServerError},
	} {
		fake.err = tc.err
		response := libraryPublicationRequest(t, handler, http.MethodPost, path, body)
		if response.Code != tc.want || strings.Contains(response.Body.String(), tc.err.Error()) {
			t.Fatalf("confirm error %v: status=%d body=%s", tc.err, response.Code, response.Body)
		}
	}
}
