package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type catalogConfirmFake struct {
	CatalogSettingsRepository
	update    catalogPoliciesUpdate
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

func (fake *catalogConfirmFake) UpdateCatalogPolicies(_ context.Context, expected []persistence.CatalogPolicy, desired []persistence.CatalogPreference) error {
	fake.update = catalogPoliciesUpdate{Expected: expected, Desired: desired}
	return fake.err
}

func catalogSettingsHandler(t *testing.T, fake CatalogSettingsRepository) http.Handler {
	t.Helper()
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}
	setup := service.NewSetup(&store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil)
	return HandlerWithDependencies(Dependencies{Setup: setup, CatalogSettings: fake})
}

func TestUpdateCatalogPoliciesHTTP(t *testing.T) {
	fake := &catalogConfirmFake{}
	handler := catalogSettingsHandler(t, fake)
	const body = `{"expected":[{"code":"musicbrainz","priority":10,"enabled":true},{"code":"local","priority":20,"enabled":false}],
		"desired":[{"code":"local","enabled":false},{"code":"musicbrainz","enabled":true}]}`
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, http.StatusNoContent},
		{persistence.ErrCatalogPolicyConflict, http.StatusConflict},
		{persistence.ErrCatalogPolicyInvalid, http.StatusBadRequest},
	} {
		fake.err = tc.err
		response := libraryPublicationRequest(t, handler, http.MethodPut, "/settings/catalogs", body)
		if response.Code != tc.want {
			t.Fatalf("update %v: status=%d body=%s", tc.err, response.Code, response.Body)
		}
	}
	if !slices.Equal(fake.update.Expected, []persistence.CatalogPolicy{
		{Code: "musicbrainz", Priority: 10, Enabled: true}, {Code: "local", Priority: 20},
	}) || !slices.Equal(fake.update.Desired, []persistence.CatalogPreference{
		{Code: "local"}, {Code: "musicbrainz", Enabled: true},
	}) {
		t.Fatalf("unexpected policy update: %+v", fake.update)
	}
}

func TestConfirmCatalogPrioritiesHTTP(t *testing.T) {
	fake := &catalogConfirmFake{}
	handler := catalogSettingsHandler(t, fake)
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
