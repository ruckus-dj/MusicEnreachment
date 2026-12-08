//go:build integration

package persistence_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzLookupIssuePreservesAndClearsCardPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	cache := persistence.NewProviderCacheRepository(db)
	const config = "issue-test"
	const mbid = "00000000-0000-4000-8000-000000000101"
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: config, Endpoint: "https://musicbrainz.example/ws/2", ConfigurationIdentity: config}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?) ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, config); err != nil {
		t.Fatal(err)
	}
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Canonical Artist","sort-name":"Artist, Canonical"}`, mbid))
	graph, err := service.NormalizeMusicBrainzArtistLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: body}})
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() persistence.ProviderRefreshTicket {
		t.Helper()
		ticket, err := cache.BeginRefresh(ctx, source.ID, "artist-lookup:"+mbid, config)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	accept := func(ticket persistence.ProviderRefreshTicket, g persistence.ProviderGraph) {
		t.Helper()
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: body, Graph: g}); err != nil {
			t.Fatal(err)
		}
	}
	issue := persistence.MusicBrainzLookupIssue{Status: persistence.MusicBrainzLookupNotFound, ObservedAt: time.Now().UTC()}
	accept(reserve(), graph)
	stale := reserve()
	current := reserve()
	if err := cache.RecordMusicBrainzLookupIssue(ctx, stale, nil, issue); err == nil {
		t.Fatal("stale ticket accepted")
	}
	if err := cache.RecordMusicBrainzLookupIssue(ctx, current, nil, issue); err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: current, FetchedAt: time.Now().UTC(), Payload: body, Graph: graph,
	}); err == nil {
		t.Fatal("one reservation accepted both an issue and a successful lookup")
	}
	cached, err := cache.GetCachedResponse(ctx, source.ID, current.CacheKey)
	var compact bytes.Buffer
	if err == nil && cached != nil {
		err = json.Compact(&compact, cached.Payload)
	}
	if err != nil || cached == nil || compact.String() != string(body) {
		t.Fatalf("issue changed accepted payload: %v %v", cached, err)
	}
	var name string
	if err := db.NewRaw(`SELECT name FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, mbid).Scan(ctx, &name); err != nil || name != "Canonical Artist" {
		t.Fatalf("issue changed card: %q, %v", name, err)
	}
	// An accepted 200 without an authoritative graph must not clear the issue.
	accept(reserve(), persistence.ProviderGraph{})
	found, err := cache.GetMusicBrainzLookupIssue(ctx, source.ID, config, "artist", mbid)
	if err != nil || found == nil || found.Status != issue.Status {
		t.Fatalf("non-card success cleared issue: %+v, %v", found, err)
	}
	// Identical authoritative card data still clears the older observation.
	fresh := reserve()
	accept(fresh, graph)
	found, err = cache.GetMusicBrainzLookupIssue(ctx, source.ID, config, "artist", mbid)
	if err != nil || found != nil {
		t.Fatalf("accepted card did not clear issue: %+v, %v", found, err)
	}
	if err := cache.RecordMusicBrainzLookupIssue(ctx, fresh, nil, issue); err == nil {
		t.Fatal("an already accepted lookup was also accepted as an issue")
	}
}
