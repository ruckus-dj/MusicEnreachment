package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMusicBrainzInputValidationDoesNotEchoCredentials(t *testing.T) {
	t.Parallel()

	const marker = "sensitive-musicbrainz-test-only"
	handler := HandlerWithDependencies(Dependencies{})
	for _, path := range []string{"/setup/musicbrainz", "/settings/musicbrainz"} {
		t.Run(path, func(t *testing.T) {
			for _, body := range []string{
				`{"mode":"self-hosted","base_url":"https://example.test","expected":{},"basic_auth":{"username":"` + marker + `","password":"` + marker + `","clear":"not-a-boolean"}}`,
				`{"basic_auth":{"password":"` + marker + `",`,
			} {
				req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != http.StatusBadRequest && res.Code != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d, want schema or JSON validation failure", res.Code)
				}
				if text := res.Body.String(); strings.Contains(text, marker) || !strings.Contains(text, "Invalid MusicBrainz settings request.") {
					t.Fatal("validation response was not sanitized")
				}
			}
		})
	}
}
