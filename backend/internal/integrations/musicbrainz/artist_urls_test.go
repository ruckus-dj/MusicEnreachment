package musicbrainz_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

func TestLookupReleaseURLRelationsUsesOnlyExactEdition(t *testing.T) {
	t.Parallel()
	const edition = "12345678-1234-4234-8234-123456789abc"
	for _, responseID := range []string{edition, "12345678-1234-4234-8234-123456789def"} {
		t.Run(responseID, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/ws/2/release/"+edition {
					t.Errorf("unexpected lookup %s", r.URL)
				}
				requireLookupIncludes(t, r.URL.Query().Get("inc"), "url-rels", "recordings", "genres")
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Exact Edition","media":[],"relations":[
					{"type":"streaming","url":{"resource":"https://music.apple.com/gb/album/42"}},
					{"type":"streaming","ended":true,"url":{"resource":"https://music.apple.com/gb/album/43"}}],
					"release-group":{"relations":[{"type":"streaming","url":{"resource":"https://music.apple.com/us/album/44"}}]}}`, responseID)
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			relations, err := provider.LookupReleaseURLRelations(t.Context(), edition)
			if responseID != edition {
				if err == nil {
					t.Fatal("accepted a different edition")
				}
				return
			}
			want := []musicbrainz.URLRelation{
				{Type: "streaming", URL: "https://music.apple.com/gb/album/42"},
				{Type: "streaming", URL: "https://music.apple.com/gb/album/43", Ended: true},
			}
			if err != nil || !slices.Equal(relations, want) {
				t.Fatalf("release relations = %+v, %v; want %+v", relations, err, want)
			}
		})
	}
}
