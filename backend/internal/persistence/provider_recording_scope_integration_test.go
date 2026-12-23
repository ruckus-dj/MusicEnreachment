//go:build integration

package persistence_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzOnlyRecordingLookupWritesSharedMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	cache := persistence.NewProviderCacheRepository(db)
	const config = "recording-scope"
	const recording = "00000000-0000-4000-8000-000000000001"
	const editionA = "00000000-0000-4000-8000-000000000002"
	const editionB = "00000000-0000-4000-8000-000000000003"
	const artist = "00000000-0000-4000-8000-000000000004"
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID,
		Namespace: config, Endpoint: "https://musicbrainz.example/ws/2", ConfigurationIdentity: config}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, config).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}

	accept := func(key string, payload json.RawMessage, graph persistence.ProviderGraph, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(key, "recording-search:") {
			err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
				Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: provider.ID, ConfigurationIdentity: config, CacheKey: key},
				FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph,
			})
			if err != nil {
				t.Fatalf("accept %s: %v", key, err)
			}
			return
		}
		ticket, err := cache.BeginRefresh(ctx, source.ID, key, config)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph,
		}); err != nil {
			t.Fatalf("accept %s: %v", key, err)
		}
	}
	acceptRelease := func(id, position, embedded string) {
		t.Helper()
		body := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Edition","media":[{"track-count":1,"track-offset":0,"tracks":[
			{"id":%q,"position":1,"number":"1","title":%q,"artist-credit":[{"name":%q,"artist":{"id":%q,"name":"Artist"}}],
			"recording":{"id":%q,"title":%q}}
		]}]}`, id, uuid.NewString(), position, position, artist, recording, embedded))
		graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: body}})
		accept("release-lookup:"+id, body, graph, err)
	}
	acceptSearch := func() {
		t.Helper()
		const key = "recording-search:0:10:recording"
		body := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Search hit","length":120000,"artist-credit":[
			{"name":"Search credit","artist":{"id":%q,"name":"Artist"}}]}`, recording, artist))
		graph, err := service.NormalizeMusicBrainzRecordingSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: body}}})
		accept(key, json.RawMessage(`{"count":1,"offset":0,"recordings":[`+string(body)+`]}`), graph, err)
	}
	readShared := func() (title, raw string) {
		t.Helper()
		if err := db.NewRaw(`SELECT title,raw_source::text FROM provider_recording WHERE provider_id=? AND provider_key=?`,
			provider.ID, recording).Scan(ctx, &title, &raw); err != nil {
			t.Fatal(err)
		}
		return title, raw
	}

	acceptRelease(editionA, "Track A", "Embedded A")
	acceptSearch()
	if title, raw := readShared(); title != "" || raw != "{}" {
		t.Fatalf("release/search wrote shared recording metadata: title=%q raw=%s", title, raw)
	}
	var sharedEntities int
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
		source.ID, recording).Scan(ctx, &sharedEntities); err != nil || sharedEntities != 0 {
		t.Fatalf("release/search wrote shared source projection: count=%d err=%v", sharedEntities, err)
	}
	// Before strict scoping, a release lookup could write authority 3 as well.
	// A new direct lookup must not inherit fields omitted from its own response.
	if _, err := db.NewRaw(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order)
		VALUES (?,?,'recording',?,'Legacy projection','{"length":900000}',
		'{"length":{"authority":3,"fetch_order":1}}',3,1)`, source.ID, provider.ID, recording).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	for _, title := range []string{"Original direct title", "Direct recording"} {
		body := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":%q,"artist-credit":[
			{"name":"Direct credit","artist":{"id":%q,"name":"Artist"}}],"releases":[]}`, recording, title, artist))
		graph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: body}})
		accept("recording-lookup:"+recording, body, graph, err)
		if storedTitle, _ := readShared(); storedTitle != title {
			t.Fatalf("direct lookup did not write new title %q: got %q", title, storedTitle)
		}
	}
	markedPayload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Do not accept","releases":[]}`, recording))
	markedGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: markedPayload}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: provider.ID, ConfigurationIdentity: config, CacheKey: "recording-search:0:10:wrong"},
		FetchedAt: time.Now().UTC(), Payload: markedPayload, Graph: markedGraph,
	}); err == nil {
		t.Fatal("discovery accepted authoritative recording metadata")
	}
	for _, denied := range []struct {
		key     string
		payload json.RawMessage
	}{
		{"release-lookup:" + editionA, markedPayload},
		{"recording-lookup:" + editionB, markedPayload},
		{"recording-lookup:" + recording, json.RawMessage(fmt.Sprintf(`{"id":%q}`, editionB))},
	} {
		ticket, err := cache.BeginRefresh(ctx, source.ID, denied.key, config)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: denied.payload, Graph: markedGraph,
		}); err == nil {
			t.Fatalf("provider accepted recording metadata outside its direct lookup: %s", denied.key)
		}
	}
	for i := range markedGraph.Entities {
		delete(markedGraph.Entities[i].FieldEvidence, persistence.DirectRecordingLookupEvidence)
	}
	unmarkedTicket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+editionA, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: unmarkedTicket, FetchedAt: time.Now().UTC(),
		Payload: json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Edition","media":[]}`, editionA)), Graph: markedGraph,
	}); err == nil {
		t.Fatal("provider accepted unmarked recording details from a release lookup")
	}
	beforeTitle, beforeRaw := readShared()
	acceptRelease(editionB, "Track B", "Embedded B")
	acceptSearch()
	if title, raw := readShared(); beforeTitle != "Direct recording" || title != beforeTitle || raw != beforeRaw {
		t.Fatalf("shared recording changed after release/search: before=%q after=%q raw=%s", beforeTitle, title, raw)
	}
	var sharedName, sharedCredit string
	var inheritedLegacyLength bool
	if err := db.NewRaw(`SELECT name,fields#>>'{artist-credit,0,name}',jsonb_exists(fields,'length') FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
		source.ID, recording).Scan(ctx, &sharedName, &sharedCredit, &inheritedLegacyLength); err != nil || sharedName != "Direct recording" ||
		sharedCredit != "Direct credit" || inheritedLegacyLength {
		t.Fatalf("shared recording projection: name=%q credit=%q legacyLength=%t err=%v", sharedName, sharedCredit, inheritedLegacyLength, err)
	}
	for _, edition := range []struct{ id, track, nested string }{
		{editionA, "Track A", "Embedded A"}, {editionB, "Track B", "Embedded B"},
	} {
		var title, credit, nested string
		if err := db.NewRaw(`SELECT fields#>>'{normalized_tracks,0,title}',fields#>>'{normalized_tracks,0,artist-credit,0,name}',
			fields#>>'{normalized_tracks,0,recording,title}' FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, edition.id).
			Scan(ctx, &title, &credit, &nested); err != nil || title != edition.track || credit != edition.track || nested != edition.nested {
			t.Fatalf("edition %s metadata crossed scope: title=%q credit=%q nested=%q err=%v", edition.id, title, credit, nested, err)
		}
	}
}

func TestMusicBrainzNestedLookupsDoNotOverwriteCards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	cache := persistence.NewProviderCacheRepository(db)
	const config = "nested-card-scope"
	const artist = "00000000-0000-4000-8000-000000000101"
	const otherArtist = "00000000-0000-4000-8000-000000000102"
	const release = "00000000-0000-4000-8000-000000000103"
	const otherRelease = "00000000-0000-4000-8000-000000000104"
	const recording = "00000000-0000-4000-8000-000000000105"
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: config,
		Endpoint: "https://musicbrainz.example/ws/2", ConfigurationIdentity: config}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, config).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	accept := func(key string, body json.RawMessage, graph persistence.ProviderGraph, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(key, "artist-search:") || strings.HasPrefix(key, "artist-release-browse:") {
			err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
				Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: provider.ID, ConfigurationIdentity: config, CacheKey: key},
				FetchedAt: time.Now().UTC(), Payload: body, Graph: graph,
			})
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		ticket, err := cache.BeginRefresh(ctx, source.ID, key, config)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: body, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(body json.RawMessage) musicbrainz.LookupResult {
		return musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: body}}
	}
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Canonical Artist","sort-name":"Artist, Canonical"}`, artist))
	graph, err := service.NormalizeMusicBrainzArtistLookup(lookup(body))
	accept("artist-lookup:"+artist, body, graph, err)
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Canonical Recording","releases":[]}`, recording))
	graph, err = service.NormalizeMusicBrainzRecordingLookup(lookup(body))
	accept("recording-lookup:"+recording, body, graph, err)
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Canonical Release","artist-credit":[
		{"name":"Release credit","joinphrase":" feat. ","artist":{"id":%q,"name":"Wrong Artist"}},
		{"name":"Guest credit","artist":{"id":%q,"name":"Guest nested"}}],
		"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"00000000-0000-4000-8000-000000000106","position":1,"title":"Position title","number":"A1","recording":{"id":%q,"title":"Wrong Recording"}}]}]}`,
		release, artist, otherArtist, recording))
	graph, err = service.NormalizeMusicBrainzReleaseLookup(lookup(body))
	accept("release-lookup:"+release, body, graph, err)
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Canonical Recording","artist-credit":[
		{"name":"Recording credit","artist":{"id":%q,"name":"Wrong Again"}}],
		"releases":[{"id":%q,"title":"Wrong Release"},{"id":%q,"title":"Nested Only"}]}`,
		recording, artist, release, otherRelease))
	graph, err = service.NormalizeMusicBrainzRecordingLookup(lookup(body))
	accept("recording-lookup:"+recording, body, graph, err)
	for _, check := range []struct{ kind, key, want string }{
		{"artist", artist, "Canonical Artist"}, {"artist", otherArtist, ""},
		{"release", release, "Canonical Release"}, {"release", otherRelease, ""},
		{"recording", recording, "Canonical Recording"},
	} {
		var got string
		query := map[string]string{
			"artist":    `SELECT name FROM provider_artist WHERE provider_id=? AND provider_key=?`,
			"release":   `SELECT title FROM provider_release WHERE provider_id=? AND provider_key=?`,
			"recording": `SELECT title FROM provider_recording WHERE provider_id=? AND provider_key=?`,
		}[check.kind]
		if err := db.NewRaw(query, provider.ID, check.key).Scan(ctx, &got); err != nil || got != check.want {
			t.Fatalf("%s %s = %q, want %q (err %v)", check.kind, check.key, got, check.want, err)
		}
	}
	var artistName, sortName, releaseTitle string
	if err := db.NewRaw(`SELECT name,fields->>'sort-name' FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, artist).
		Scan(ctx, &artistName, &sortName); err != nil || artistName != "Canonical Artist" || sortName != "Artist, Canonical" {
		t.Fatalf("canonical artist card = %q %q, err=%v", artistName, sortName, err)
	}
	if err := db.NewRaw(`SELECT name FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, release).
		Scan(ctx, &releaseTitle); err != nil || releaseTitle != "Canonical Release" {
		t.Fatalf("canonical release card = %q, err=%v", releaseTitle, err)
	}
	var nested int
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND
		((entity_kind='artist' AND provider_key=?) OR (entity_kind='release' AND provider_key=?))`,
		source.ID, otherArtist, otherRelease).Scan(ctx, &nested); err != nil || nested != 0 {
		t.Fatalf("nested cards count = %d, err=%v", nested, err)
	}
	var credit, joinPhrase string
	if err := db.NewRaw(`SELECT name,name_join_phrase FROM provider_source_release_artist_credit
		WHERE provider_source_id=? AND position=0`, source.ID).Scan(ctx, &credit, &joinPhrase); err != nil ||
		credit != "Release credit" || joinPhrase != " feat. " {
		t.Fatalf("release credit = %q %q, err=%v", credit, joinPhrase, err)
	}
	var guestKey, guestCredit string
	if err := db.NewRaw(`SELECT a.provider_key,c.name FROM provider_source_release_artist_credit c
		JOIN provider_artist a ON a.id=c.artist_id AND a.provider_id=c.provider_id
		WHERE c.provider_source_id=? AND c.position=1`, source.ID).Scan(ctx, &guestKey, &guestCredit); err != nil ||
		guestKey != otherArtist || guestCredit != "Guest credit" {
		t.Fatalf("guest link = %q %q, err=%v", guestKey, guestCredit, err)
	}
	var title, number, recordingKey string
	if err := db.NewRaw(`SELECT e.fields->'normalized_tracks'->0->>'title',t.displayed_number,r.provider_key
		FROM provider_source_release_track t
		JOIN provider_release p ON p.id=t.release_id AND p.provider_id=t.provider_id
		JOIN provider_recording r ON r.id=t.recording_id AND r.provider_id=t.provider_id
		JOIN provider_source_entity e ON e.provider_source_id=t.provider_source_id AND e.provider_id=t.provider_id
			AND e.entity_kind='release' AND e.provider_key=p.provider_key
		WHERE t.provider_source_id=? AND p.provider_key=?`, source.ID, release).Scan(ctx, &title, &number, &recordingKey); err != nil ||
		title != "Position title" || number != "A1" || recordingKey != recording {
		t.Fatalf("position = %q %q %q, err=%v", title, number, recordingKey, err)
	}
	catalog := persistence.NewLocalProviderRepository(db,
		local.NewRecordingRepository(db), mbprovider.NewRecordingRepository(db, persistence.CatalogMusicBrainzSource))
	list := func(kind, query string, want int) {
		t.Helper()
		result, err := catalog.List(ctx, kind, query, "musicbrainz", 20, 0)
		if err != nil || len(result.Items) != want {
			t.Fatalf("list %s %q = %+v, want %d items, err=%v", kind, query, result.Items, want, err)
		}
	}
	list("artist", otherArtist, 0)
	list("release", otherRelease, 0)
	artistSearch := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Search Guest"}`, otherArtist))
	graph, err = service.NormalizeMusicBrainzArtistSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: artistSearch}}})
	accept("artist-search:0:20:guest", json.RawMessage(`{"artists":[`+string(artistSearch)+`]}`), graph, err)
	browse := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Browse Edition"}`, otherRelease))
	graph, err = service.NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: browse}}})
	accept("artist-release-browse:"+artist+":0:20", json.RawMessage(`{"releases":[`+string(browse)+`]}`), graph, err)
	list("artist", "Search Guest", 1)
	list("release", "Browse Edition", 1)

	const reverseArtist = "00000000-0000-4000-8000-000000000106"
	const reverseRelease = "00000000-0000-4000-8000-000000000107"
	artistSearch = json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Reverse Guest"}`, reverseArtist))
	graph, err = service.NormalizeMusicBrainzArtistSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: artistSearch}}})
	accept("artist-search:0:20:reverse", json.RawMessage(`{"artists":[`+string(artistSearch)+`]}`), graph, err)
	browse = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Reverse Edition"}`, reverseRelease))
	graph, err = service.NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: browse}}})
	accept("artist-release-browse:"+artist+":20:20", json.RawMessage(`{"releases":[`+string(browse)+`]}`), graph, err)
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Canonical Recording","artist-credit":[{"name":"Other alias","artist":{"id":%q,"name":"Other name"}}],"releases":[{"id":%q,"title":"Other edition"}]}`, recording, reverseArtist, reverseRelease))
	graph, err = service.NormalizeMusicBrainzRecordingLookup(lookup(body))
	accept("recording-lookup:"+recording, body, graph, err)
	list("artist", "Reverse Guest", 1)
	list("release", "Reverse Edition", 1)
	var reverseArtistName, reverseReleaseTitle string
	if err := db.NewRaw(`SELECT name FROM provider_artist WHERE provider_id=? AND provider_key=?`, provider.ID, reverseArtist).Scan(ctx, &reverseArtistName); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT title FROM provider_release WHERE provider_id=? AND provider_key=?`, provider.ID, reverseRelease).Scan(ctx, &reverseReleaseTitle); err != nil {
		t.Fatal(err)
	}
	if reverseArtistName != "" || reverseReleaseTitle != "" {
		t.Fatalf("search/browse promoted labels to cards: artist=%q release=%q", reverseArtistName, reverseReleaseTitle)
	}
	sourceB := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "source-b",
		Endpoint: "https://other.example/ws/2", ConfigurationIdentity: "config-b"}
	if err := cache.CreateProviderSource(ctx, &sourceB); err != nil {
		t.Fatal(err)
	}
	switchSource := func(identity, base string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=CASE setting_name
			WHEN 'musicbrainz_config_identity' THEN ? WHEN 'musicbrainz_base_url' THEN ? END
			WHERE setting_name IN ('musicbrainz_config_identity','musicbrainz_base_url')`, identity, base); err != nil {
			t.Fatal(err)
		}
	}
	assertArtistLabel := func(want string) {
		t.Helper()
		result, err := catalog.List(ctx, "artists", otherArtist, "musicbrainz", 10, 0)
		if err != nil || len(result.Items) != 1 || result.Items[0].Name != want {
			t.Fatalf("active source artist = %+v, want %q, err=%v", result.Items, want, err)
		}
	}
	assertReleaseLabel := func(want string) {
		t.Helper()
		result, err := catalog.List(ctx, "releases", otherRelease, "musicbrainz", 10, 0)
		if err != nil || len(result.Items) != 1 || result.Items[0].Title != want {
			t.Fatalf("active source release = %+v, want %q, err=%v", result.Items, want, err)
		}
	}
	assertRecordingSearch := func(query string, want int) {
		t.Helper()
		result, err := catalog.List(ctx, "recordings", query, "musicbrainz", 10, 0)
		if err != nil || len(result.Items) != want || (want == 1 && result.Items[0].Title != query) {
			t.Fatalf("recording search %q = %+v, want %d items, err=%v", query, result.Items, want, err)
		}
	}
	assertArtistLabel("Search Guest")
	assertReleaseLabel("Browse Edition")
	assertRecordingSearch("Canonical Recording", 1)
	assertRecordingSearch("Other recording", 0)
	switchSource("config-b", "https://other.example")
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Other source guest"}`, otherArtist))
	graph, err = service.NormalizeMusicBrainzArtistSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: body}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: sourceB.ID, ProviderID: provider.ID, ConfigurationIdentity: "config-b", CacheKey: "artist-search:0:20:guest"},
		FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"artists":[` + string(body) + `]}`), Graph: graph,
	}); err != nil {
		t.Fatal(err)
	}
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Other source edition"}`, otherRelease))
	graph, err = service.NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: body}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: sourceB.ID, ProviderID: provider.ID, ConfigurationIdentity: "config-b", CacheKey: "artist-release-browse:" + artist + ":0:20"},
		FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"releases":[` + string(body) + `]}`), Graph: graph,
	}); err != nil {
		t.Fatal(err)
	}
	body = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Other recording","releases":[]}`, recording))
	graph, err = service.NormalizeMusicBrainzRecordingLookup(lookup(body))
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, sourceB.ID, "recording-lookup:"+recording, "config-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: body, Graph: graph,
	}); err != nil {
		t.Fatal(err)
	}
	assertArtistLabel("Other source guest")
	assertReleaseLabel("Other source edition")
	assertRecordingSearch("Other recording", 1)
	assertRecordingSearch("Canonical Recording", 0)
	switchSource(config, "https://musicbrainz.example")
	assertArtistLabel("Search Guest")
	assertReleaseLabel("Browse Edition")
	assertRecordingSearch("Canonical Recording", 1)
	assertRecordingSearch("Other recording", 0)
}
