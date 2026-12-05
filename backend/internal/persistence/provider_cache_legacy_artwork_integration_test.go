//go:build integration

package persistence_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func artworkResponse(t *testing.T, ticket persistence.ProviderRefreshTicket, title, optional string) persistence.ProviderSuccessfulResponse {
	t.Helper()
	payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":%q,"media":[]%s}`, m014Release, title, optional))
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
	if err != nil {
		t.Fatal(err)
	}
	return persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph, ReleaseURLRelationsIncluded: true}
}

func TestProviderArtworkUsesEffectiveRelations(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	ctx := t.Context()
	relations := `,"relations":[{"type":"cover art link","url":{"resource":"https://example.test/cover"}}]`
	first := artworkResponse(t, f.reserve(t), "Before", relations)
	if err := f.cache.ApplySuccessfulResponse(ctx, first); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		var payload string
		if err := f.db.NewRaw(`SELECT payload::text FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
			f.source.ID, "release-url-lookup-v1:"+m014Release).Scan(ctx, &payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	before := read()
	var beforeRow string
	if err := f.db.NewRaw(`SELECT to_jsonb(c)::text FROM provider_response_cache c WHERE provider_source_id=? AND cache_key=?`,
		f.source.ID, "release-url-lookup-v1:"+m014Release).Scan(ctx, &beforeRow); err != nil {
		t.Fatal(err)
	}
	omitted := artworkResponse(t, f.reserve(t), "After", "")
	if err := f.cache.ApplySuccessfulResponse(ctx, omitted); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != before {
		t.Fatalf("omitted relations changed companion: before=%s after=%s", before, got)
	}
	var afterRow string
	if err := f.db.NewRaw(`SELECT to_jsonb(c)::text FROM provider_response_cache c WHERE provider_source_id=? AND cache_key=?`,
		f.source.ID, "release-url-lookup-v1:"+m014Release).Scan(ctx, &afterRow); err != nil || afterRow != beforeRow {
		t.Fatalf("unchanged companion was rewritten: before=%s after=%s err=%v", beforeRow, afterRow, err)
	}
	equal := artworkResponse(t, f.reserve(t), "After", relations)
	if err := f.cache.ApplySuccessfulResponse(ctx, equal); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != before {
		t.Fatalf("equal relations changed companion: before=%s after=%s", before, got)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		f.source.ID, "release-url-lookup-v1:"+m014Release); err != nil {
		t.Fatal(err)
	}
	repair := artworkResponse(t, f.reserve(t), "After", "")
	if err := f.cache.ApplySuccessfulResponse(ctx, repair); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != before {
		t.Fatalf("repaired companion = %s; want %s", got, before)
	}
	clear := artworkResponse(t, f.reserve(t), "After", `,"relations":[]`)
	if err := f.cache.ApplySuccessfulResponse(ctx, clear); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != `{"relations": []}` {
		t.Fatalf("clear relations companion = %s", got)
	}
	restore := artworkResponse(t, f.reserve(t), "After", relations)
	if err := f.cache.ApplySuccessfulResponse(ctx, restore); err != nil {
		t.Fatal(err)
	}
	null := artworkResponse(t, f.reserve(t), "After", `,"relations":null`)
	if err := f.cache.ApplySuccessfulResponse(ctx, null); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != `{"relations": []}` {
		t.Fatalf("null relations companion = %s", got)
	}
}
