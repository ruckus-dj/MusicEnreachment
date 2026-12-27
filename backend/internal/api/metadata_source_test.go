package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type metadataSourceFake struct {
	CatalogSettingsRepository
	token                      string
	calls                      int
	release, position, edition uuid.UUID
}

func (f *metadataSourceFake) ReadMetadataSource(context.Context, uuid.UUID) (persistence.MetadataSource, error) {
	return persistence.MetadataSource{Token: f.token}, nil
}

func (f *metadataSourceFake) SetMetadataEditionIfCurrent(_ context.Context, release, position, edition uuid.UUID, token string) error {
	f.calls++
	f.release, f.position, f.edition = release, position, edition
	if token != f.token {
		return persistence.ErrPublicationAdmissionConflict
	}
	return nil
}

func TestMetadataSourceHTTP(t *testing.T) {
	fake := &metadataSourceFake{token: strings.Repeat("a", 64)}
	handler := catalogSettingsHandler(t, fake)
	release, position, edition := uuid.New(), uuid.New(), uuid.New()
	base := "/library/releases/" + release.String()
	get := libraryPublicationRequest(t, handler, http.MethodGet, base+"/metadata-source", "")
	if get.Code != 200 || get.Header().Get("Cache-Control") != "no-store" || !strings.Contains(get.Body.String(), fake.token) {
		t.Fatalf("GET: %d %s", get.Code, get.Body)
	}
	write := base + "/metadata-edition?expected_token="
	pin := `{"provider_release_id":"` + edition.String() + `"}`
	for _, suffix := range []string{
		"", "bad", "%ZZ", fake.token + "&expected_token=" + fake.token,
		fake.token + "&position_id=", fake.token + "&position_id=%ZZ",
		fake.token + "&position_id=" + position.String() + "&position_id=" + position.String(),
	} {
		for method, body := range map[string]string{http.MethodPut: pin, http.MethodDelete: ""} {
			got := libraryPublicationRequest(t, handler, method, write+suffix, body)
			if (got.Code != 400 && got.Code != 422) || fake.calls != 0 {
				t.Fatalf("%s invalid condition %q: %d calls=%d", method, suffix, got.Code, fake.calls)
			}
		}
	}
	put := libraryPublicationRequest(t, handler, http.MethodPut, write+fake.token+"&position_id="+position.String(), pin)
	if put.Code != 204 || fake.calls != 1 || fake.release != release || fake.position != position || fake.edition != edition {
		t.Fatalf("position pin: %d %+v", put.Code, fake)
	}
	del := libraryPublicationRequest(t, handler, http.MethodDelete, write+strings.Repeat("b", 64), "")
	if del.Code != 409 || fake.calls != 2 || fake.release != release || fake.position != uuid.Nil || fake.edition != uuid.Nil {
		t.Fatalf("stale album unpin: %d %+v", del.Code, fake)
	}
}
