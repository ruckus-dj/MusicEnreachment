//go:build integration

package persistence_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestM014ReleaseConflictingNameRefresh(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	at := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	for i := 0; i < 2; i++ {
		ticket := f.reserve(t)
		checked := at.Add(time.Duration(i) * time.Hour)
		response := m014Response(t, ticket, "Album", checked)
		response.Payload = json.RawMessage(strings.Replace(string(response.Payload),
			`"title":"Album","artist-credit"`, `"title":"Album","name":"Other","artist-credit"`, 1))
		var err error
		response.Graph, err = service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: response.Payload}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.cache.ApplySuccessfulResponse(t.Context(), response); err != nil {
			t.Fatal(err)
		}
		f.assertAccepted(t, ticket, "Album", checked)
		var name string
		if err := f.db.NewRaw(`SELECT fields->>'name' FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, m014Release).
			Scan(t.Context(), &name); err != nil {
			t.Fatal(err)
		}
		if name != "Album" {
			t.Fatalf("stored field name = %q, want Album", name)
		}
	}
}
