//go:build integration

package persistence_test

import (
	"encoding/json"
	"fmt"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestM014SparseIdentitiesAndProvisionalTracks(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	ctx := t.Context()
	const artist = "10000000-0000-4000-8000-000000000002"
	const track = "10000000-0000-4000-8000-000000000003"
	const recordingA = "10000000-0000-4000-8000-000000000004"
	const recordingB = "10000000-0000-4000-8000-000000000005"
	const track2 = "10000000-0000-4000-8000-000000000006"
	const newArtist = "10000000-0000-4000-8000-000000000007"
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, row := range []struct{ table, key, column string }{
		{"provider_artist", artist, "name"},
		{"provider_release", m014Release, "title"},
		{"provider_recording", recordingB, "title"},
	} {
		query := fmt.Sprintf(`INSERT INTO %s(id,provider_id,provider_key,%s,metadata,raw_source,updated_at)
			VALUES (?, ?, ?, 'original', '{"original":true}', '{"original":true}', ?)`, row.table, row.column)
		if _, err := f.db.ExecContext(ctx, query, uuid.New(), f.source.ProviderID, row.key, old); err != nil {
			t.Fatal(err)
		}
	}
	testpostgres.SeedCatalogRevisions(t, f.db)
	apply := func(key string, payload json.RawMessage, graph persistence.ProviderGraph) error {
		t.Helper()
		if strings.HasPrefix(key, "release-search:") {
			return f.cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
				Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: f.source.ID, ProviderID: f.source.ProviderID, ConfigurationIdentity: "m014", CacheKey: key},
				FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph,
			})
		}
		ticket, err := f.cache.BeginRefresh(ctx, f.source.ID, key, "m014")
		if err != nil {
			t.Fatal(err)
		}
		return f.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph,
			ReleaseURLRelationsIncluded: true,
		})
	}
	assertCard := func(table, key, column string) {
		t.Helper()
		var title, metadata, raw string
		var updated time.Time
		query := fmt.Sprintf(`SELECT %s, metadata::text, raw_source::text, updated_at FROM %s WHERE provider_id=? AND provider_key=?`, column, table)
		if err := f.db.NewRaw(query, f.source.ProviderID, key).Scan(ctx, &title, &metadata, &raw, &updated); err != nil {
			t.Fatal(err)
		}
		if title != "original" || metadata != `{"original": true}` || raw != `{"original": true}` || !updated.Equal(old) {
			t.Fatalf("%s identity changed card: %q %s %s %v", table, title, metadata, raw, updated)
		}
	}
	recordingPayload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"direct","artist-credit":[{"artist":{"id":%q,"name":"nested"}},{"artist":{"id":%q,"name":"new"}}],"releases":[{"id":%q,"title":"nested"}]}`, recordingA, artist, newArtist, m014Release))
	recordingGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: recordingPayload}})
	if err != nil {
		t.Fatal(err)
	}
	if err := apply("recording-lookup:"+recordingA, recordingPayload, recordingGraph); err != nil {
		t.Fatal(err)
	}
	assertCard("provider_artist", artist, "name")
	assertCard("provider_release", m014Release, "title")
	var title string
	if err := f.db.NewRaw(`SELECT title FROM provider_recording WHERE provider_id=? AND provider_key=?`,
		f.source.ProviderID, recordingA).Scan(ctx, &title); err != nil || title != "direct" {
		t.Fatalf("direct recording title: %q %v", title, err)
	}
	var count int
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_artist WHERE provider_id=? AND provider_key=?`, f.source.ProviderID, newArtist).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("missing nested artist identity: %d %v", count, err)
	}

	releasePayload := func(recording string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"release","artist-credit":[{"artist":{"id":%q,"name":"nested"}}],"media":[{"position":1,"track-count":2,"track-offset":0,"tracks":[{"id":%q,"position":1,"number":"1","title":"first","recording":{"id":%q,"title":"nested"}},{"id":%q,"position":2,"number":"2","title":"second","recording":{"id":%q,"title":"nested"}}]}],"relations":[]}`, m014Release, artist, track, recording, track2, recording))
	}
	searchPayload := releasePayload(recordingA)
	searchGraph, err := service.NormalizeMusicBrainzReleaseSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: searchPayload}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := apply("release-search:sparse", searchPayload, searchGraph); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_release_track WHERE provider_id=?`, f.source.ProviderID).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("search created canonical tracks: %d %v", count, err)
	}
	var label string
	if err := f.db.NewRaw(`SELECT fields->'normalized_tracks'->0->>'title' FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, m014Release).Scan(ctx, &label); err != nil || label != "first" {
		t.Fatalf("search lost provisional track label: %q %v", label, err)
	}
	payload := releasePayload(recordingB)
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
	if err != nil {
		t.Fatal(err)
	}
	if err := apply("release-lookup:"+m014Release, payload, graph); err != nil {
		t.Fatal(err)
	}
	assertCard("provider_artist", artist, "name")
	assertCard("provider_recording", recordingB, "title")
	if err := f.db.NewRaw(`SELECT title FROM provider_release WHERE provider_id=? AND provider_key=?`,
		f.source.ProviderID, m014Release).Scan(ctx, &title); err != nil || title != "release" {
		t.Fatalf("direct release title: %q %v", title, err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_source_release_artist_credit c
		JOIN provider_artist a ON a.provider_id=c.provider_id AND a.id=c.artist_id
		JOIN provider_release r ON r.provider_id=c.provider_id AND r.id=c.release_id
		WHERE c.provider_source_id=? AND a.provider_key=? AND r.provider_key=?`,
		f.source.ID, artist, m014Release).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("credit with remapped release and artist IDs: %d %v", count, err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_release_track t
		JOIN provider_recording r ON r.id=t.recording_id
		JOIN provider_source_release_track s ON s.track_id=t.id AND s.recording_id=t.recording_id
		WHERE t.provider_id=? AND s.provider_source_id=? AND r.provider_key=?`,
		f.source.ProviderID, f.source.ID, recordingB).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatalf("authoritative canonical/source tracks: %d %v", count, err)
	}
	conflictPayload := releasePayload(recordingA)
	conflictGraph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: conflictPayload}})
	if err != nil {
		t.Fatal(err)
	}
	if err := apply("release-lookup:"+m014Release, conflictPayload, conflictGraph); err == nil {
		t.Fatal("conflicting direct track identity accepted")
	}
	if _, err := f.db.ExecContext(ctx, testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'recording',?,?,?,?,?,1)`), f.source.ProviderID, recordingB, recordingA, recordingA, f.source.ID, "m014"); err != nil {
		t.Fatal(err)
	}
	if err := apply("release-lookup:"+m014Release, conflictPayload, conflictGraph); err != nil {
		t.Fatalf("accepted recording alias refresh: %v", err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_release_track t
		JOIN provider_recording original ON original.provider_id=t.provider_id AND original.id=t.recording_id
		JOIN provider_source_release_track s ON s.provider_id=t.provider_id AND s.track_id=t.id AND s.release_id=t.release_id
		JOIN provider_recording actual ON actual.provider_id=s.provider_id AND actual.id=s.recording_id
		WHERE t.provider_id=? AND s.provider_source_id=? AND original.provider_key=? AND actual.provider_key=?`,
		f.source.ProviderID, f.source.ID, recordingB, recordingA).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatalf("registry and accepted source recording identities: %d %v", count, err)
	}
	if err := f.db.NewRaw(`SELECT fields->'media'->0->'tracks'->0->'recording'->>'id'
		FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		f.source.ID, m014Release).Scan(ctx, &label); err != nil || label != recordingA {
		t.Fatalf("raw release projection recording: %q %v", label, err)
	}
}

func TestM014FirstDirectReleaseClearsOnlyItsProvisionalEdges(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	ctx := t.Context()
	otherSource := persistence.ProviderSource{
		ID: uuid.New(), ProviderID: f.source.ProviderID, Namespace: "m014-other",
		Endpoint: "https://other.example/ws/2", ConfigurationIdentity: "m014",
	}
	if err := f.cache.CreateProviderSource(ctx, &otherSource); err != nil {
		t.Fatal(err)
	}
	artistID, recordingID := uuid.New(), uuid.New()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`,
		artistID, f.source.ProviderID, "10000000-0000-4000-8000-000000000002"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Track')`,
		recordingID, f.source.ProviderID, "10000000-0000-4000-8000-000000000003"); err != nil {
		t.Fatal(err)
	}
	releaseID, otherReleaseID := uuid.New(), uuid.New()
	for _, row := range []struct {
		id  uuid.UUID
		key string
	}{{releaseID, m014Release}, {otherReleaseID, "10000000-0000-4000-8000-000000000004"}} {
		if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Provisional')`,
			row.id, f.source.ProviderID, row.key); err != nil {
			t.Fatal(err)
		}
	}
	tracks := make(map[uuid.UUID]uuid.UUID)
	for _, row := range []struct {
		source, release uuid.UUID
		key             string
	}{{f.source.ID, releaseID, m014Release}, {otherSource.ID, releaseID, m014Release},
		{f.source.ID, otherReleaseID, "10000000-0000-4000-8000-000000000004"}} {
		if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
			VALUES (?,?,'release',?,2,1)`, row.source, f.source.ProviderID, row.key); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_source_release_artist_credit
			(provider_source_id,provider_id,release_id,position,artist_id,authority,fetch_order)
			VALUES (?,?,?,0,?,2,1)`, row.source, f.source.ProviderID, row.release, artistID); err != nil {
			t.Fatal(err)
		}
		trackID, exists := tracks[row.release]
		if !exists {
			trackID = uuid.New()
			tracks[row.release] = trackID
			if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_release_track
				(id,provider_id,release_id,recording_id,medium,position,displayed_number)
				VALUES (?,?,?,?,0,0,'1')`, trackID, f.source.ProviderID, row.release, recordingID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_source_release_track
			(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order)
			VALUES (?,?,?,?,?,0,0,'1',2,1)`, row.source, f.source.ProviderID, trackID, row.release, recordingID); err != nil {
			t.Fatal(err)
		}
	}
	testpostgres.SeedCatalogRevisions(t, f.db)
	apply := func(optional string) {
		t.Helper()
		payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Direct","media":[]%s}`, m014Release, optional))
		graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: f.reserve(t), FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	apply("")
	for _, table := range []string{"provider_source_release_artist_credit", "provider_source_release_track"} {
		var removed, untouched int
		query := fmt.Sprintf(`SELECT count(*) FILTER (WHERE provider_source_id=? AND release_id=?),
			count(*) FILTER (WHERE NOT (provider_source_id=? AND release_id=?)) FROM %s`, table)
		if err := f.db.NewRaw(query, f.source.ID, releaseID, f.source.ID, releaseID).Scan(ctx, &removed, &untouched); err != nil {
			t.Fatal(err)
		}
		if removed != 0 || untouched != 2 {
			t.Fatalf("%s: target=%d other scopes=%d", table, removed, untouched)
		}
	}
	credits := `,"artist-credit":[{"name":"Artist","artist":{"id":"10000000-0000-4000-8000-000000000002","name":"Artist"}}]`
	apply(credits)
	apply("")
	var count int
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?`,
		f.source.ID, releaseID).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("later sparse direct lookup lost accepted credits: count=%d err=%v", count, err)
	}
}
