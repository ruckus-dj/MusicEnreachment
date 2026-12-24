//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type providerOperationTestArgs struct{}

func (providerOperationTestArgs) Kind() string { return "provider_fetch_v1" }

type providerOperationTestInserter struct{ jobID int64 }

func (inserter providerOperationTestInserter) InsertTx(ctx context.Context, tx *sql.Tx, _ river.JobArgs, _ *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO provider_operation_enqueue_test_job(id) VALUES($1)`, inserter.jobID); err != nil {
		return nil, err
	}
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: inserter.jobID}}, nil
}

func TestProviderCacheGenerationAndGraphPersistenceWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewProviderCacheRepository(db)
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name, setting_value) VALUES('musicbrainz_config_identity', 'cfg-1') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	providerA := persistence.Provider{ID: uuid.New(), Code: "provider-a"}
	providerB := persistence.Provider{ID: uuid.New(), Code: "provider-b"}
	if err := repository.CreateProvider(ctx, &providerA); err != nil {
		t.Fatal(err)
	}
	if err := repository.CreateProvider(ctx, &providerB); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: providerA.ID, Namespace: "catalog", Endpoint: "https://example.invalid/api", ConfigurationIdentity: "cfg-1"}
	if err := repository.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}

	first, err := repository.BeginRefresh(ctx, source.ID, "release/search:empty", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := repository.BeginRefresh(ctx, source.ID, "release/search:empty", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	if second.Generation <= first.Generation {
		t.Fatalf("generation %d did not supersede %d", second.Generation, first.Generation)
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: first, FetchedAt: time.Now(), Payload: json.RawMessage(`[]`)}); err == nil {
		t.Fatal("out-of-order refresh was accepted")
	}
	response := persistence.ProviderSuccessfulResponse{Ticket: second, FetchedAt: time.Now().UTC(), Revision: "r-empty", Payload: json.RawMessage(`[]`)}
	if err := repository.ApplySuccessfulResponse(ctx, response); err != nil {
		t.Fatalf("apply empty successful response: %v", err)
	}
	stored, err := repository.GetCachedResponse(ctx, source.ID, second.CacheKey)
	if err != nil || stored == nil || string(stored.Payload) != `[]` || stored.FetchedAt == nil || stored.Revision == nil || *stored.Revision != "r-empty" {
		t.Fatalf("cached empty response = %+v, %v", stored, err)
	}
	replay := response
	replay.FetchedAt = response.FetchedAt.Add(time.Hour)
	replay.Revision = "different"
	if err := repository.ApplySuccessfulResponse(ctx, replay); err != nil {
		t.Fatalf("replay accepted response: %v", err)
	}
	replayed, err := repository.GetCachedResponse(ctx, source.ID, second.CacheKey)
	if err != nil || replayed == nil || replayed.FetchedAt == nil || !replayed.FetchedAt.Equal(*stored.FetchedAt) ||
		replayed.Revision == nil || *replayed.Revision != *stored.Revision {
		t.Fatalf("replay changed cached response: before=%+v after=%+v err=%v", stored, replayed, err)
	}
	replay.Payload = json.RawMessage(`[ ]`)
	if err := repository.ApplySuccessfulResponse(ctx, replay); err == nil {
		t.Fatal("different wire payload for accepted ticket was accepted")
	}
	legacyGraph, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	beforeReject, err := repository.GetCachedResponse(ctx, source.ID, legacyGraph.CacheKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: legacyGraph, FetchedAt: time.Now().UTC(), Revision: "rejected", Payload: json.RawMessage(`{}`),
		Graph: persistence.ProviderGraph{Releases: []persistence.ProviderRelease{{ID: uuid.New(), ProviderKey: "legacy-release", Title: "Legacy"}}},
	}); err == nil {
		t.Fatal("nonempty graph without source entities was accepted")
	}
	afterReject, err := repository.GetCachedResponse(ctx, source.ID, legacyGraph.CacheKey)
	if err != nil || beforeReject == nil || afterReject == nil ||
		afterReject.Generation != beforeReject.Generation || afterReject.FetchOrder != beforeReject.FetchOrder ||
		len(afterReject.Payload) != 0 || afterReject.Revision != nil || afterReject.FetchedAt != nil {
		t.Fatalf("rejected graph changed prior cache state: before=%+v after=%+v err=%v", beforeReject, afterReject, err)
	}
	var rejectedEntities, rejectedReleases int
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND provider_key='legacy-release'`, source.ID).Scan(ctx, &rejectedEntities); err != nil || rejectedEntities != 0 {
		t.Fatalf("rejected graph retained source entity: count=%d err=%v", rejectedEntities, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM provider_release WHERE provider_id=? AND provider_key='legacy-release'`, providerA.ID).Scan(ctx, &rejectedReleases); err != nil || rejectedReleases != 0 {
		t.Fatalf("rejected graph retained provider release: count=%d err=%v", rejectedReleases, err)
	}

	artist := persistence.ProviderArtist{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:artist-1")), ProviderKey: "artist-1", Name: "Same Artist", Metadata: json.RawMessage(`{"country":"GB"}`), RawSource: json.RawMessage(`{"artist-extra":true}`)}
	release := persistence.ProviderRelease{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:release-1")), ProviderKey: "release-1", Title: "Release", Metadata: json.RawMessage(`{"year":2024}`), RawSource: json.RawMessage(`{"release-extra":true}`)}
	recording := persistence.ProviderRecording{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:recording-1")), ProviderKey: "recording-1", Title: "Track", Metadata: json.RawMessage(`{"duration":123}`), RawSource: json.RawMessage(`{"recording-extra":true}`)}
	recording2 := persistence.ProviderRecording{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:recording-2")), ProviderKey: "recording-2", Title: "Track 2", Metadata: json.RawMessage(`{"duration":456}`), RawSource: json.RawMessage(`{"recording-extra":2}`)}
	track := persistence.ProviderReleaseTrack{ID: uuid.New(), ReleaseID: release.ID, RecordingID: recording.ID, Medium: 0, Position: 0, DisplayedNumber: "A-1"}
	track2 := persistence.ProviderReleaseTrack{ID: uuid.New(), ReleaseID: release.ID, RecordingID: recording2.ID, Medium: 0, Position: 1, DisplayedNumber: "A-2"}
	graph := persistence.ProviderGraph{Complete: true,
		Artists: []persistence.ProviderArtist{artist}, Releases: []persistence.ProviderRelease{release}, Recordings: []persistence.ProviderRecording{recording, recording2},
		Credits: []persistence.ProviderReleaseArtistCredit{
			{ReleaseID: release.ID, Position: 0, ArtistID: artist.ID, NameJoinPhrase: " & "},
			{ReleaseID: release.ID, Position: 1, ArtistID: artist.ID},
		}, Tracks: []persistence.ProviderReleaseTrack{track, track2},
		Entities: []persistence.ProviderSourceEntity{
			{Kind: "artist", ProviderKey: artist.ProviderKey, Name: artist.Name, Fields: json.RawMessage(`{"name":"Same Artist"}`), RawSource: artist.RawSource, Authority: 3, Complete: true},
			{Kind: "release", ProviderKey: release.ProviderKey, Name: release.Title, Fields: json.RawMessage(`{"title":"Release","media":[{}],"artist-credit":[{}],"normalized_tracks":[{},{}],"normalized_artist_credits":[{},{}]}`), RawSource: release.RawSource, Authority: 3, Complete: true},
			{Kind: "recording", ProviderKey: recording.ProviderKey, Name: recording.Title, Fields: json.RawMessage(`{"title":"Track"}`), RawSource: recording.RawSource, Authority: 3, Complete: true},
			{Kind: "recording", ProviderKey: recording2.ProviderKey, Name: recording2.Title, Fields: json.RawMessage(`{"title":"Track 2"}`), RawSource: recording2.RawSource, Authority: 3, Complete: true},
		},
	}
	next, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	response = persistence.ProviderSuccessfulResponse{Ticket: next, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"complete":true}`), Graph: graph}
	if err := repository.ApplySuccessfulResponse(ctx, response); err != nil {
		t.Fatalf("apply complete graph: %v", err)
	}
	var credits int
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?`, source.ID, release.ID).Scan(ctx, &credits); err != nil || credits != 2 {
		t.Fatalf("repeated credits = %d, %v; want 2", credits, err)
	}
	var trackID uuid.UUID
	if err := db.NewRaw(`SELECT track_id FROM provider_source_release_track WHERE provider_source_id=? AND release_id=? AND medium=0 AND position=0 AND displayed_number='A-1'`, source.ID, release.ID).Scan(ctx, &trackID); err != nil || trackID != track.ID {
		t.Fatalf("pregap track = %s, %v", trackID, err)
	}
	stableIDRefresh, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	changedIDs := graph
	changedIDs.Complete = false
	changedIDs.Artists = []persistence.ProviderArtist{{ID: uuid.New(), ProviderKey: artist.ProviderKey, Name: artist.Name}}
	changedIDs.Releases = []persistence.ProviderRelease{{ID: uuid.New(), ProviderKey: release.ProviderKey, Title: release.Title}}
	changedIDs.Recordings = []persistence.ProviderRecording{
		{ID: uuid.New(), ProviderKey: recording.ProviderKey, Title: recording.Title},
		{ID: uuid.New(), ProviderKey: recording2.ProviderKey, Title: recording2.Title},
	}
	changedIDs.Credits = []persistence.ProviderReleaseArtistCredit{{ReleaseID: changedIDs.Releases[0].ID, Position: 0, ArtistID: changedIDs.Artists[0].ID}}
	changedIDs.Tracks = []persistence.ProviderReleaseTrack{
		{ID: track.ID, ReleaseID: changedIDs.Releases[0].ID, RecordingID: changedIDs.Recordings[0].ID, Medium: 0, Position: 0, DisplayedNumber: "A-1"},
		{ID: track2.ID, ReleaseID: changedIDs.Releases[0].ID, RecordingID: changedIDs.Recordings[1].ID, Medium: 0, Position: 1, DisplayedNumber: "A-2"},
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: stableIDRefresh, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{}`), Graph: changedIDs}); err != nil {
		t.Fatalf("refresh provider keys with regenerated input IDs: %v", err)
	}
	var stableReleaseID uuid.UUID
	if err := db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, providerA.ID, release.ProviderKey).Scan(ctx, &stableReleaseID); err != nil || stableReleaseID != release.ID {
		t.Fatalf("release ID changed across provider-key refresh: %s, %v", stableReleaseID, err)
	}
	for _, entity := range []struct {
		table string
		id    uuid.UUID
		key   string
		meta  string
		raw   string
	}{
		{"provider_artist", artist.ID, artist.ProviderKey, `{"country":"GB"}`, `{"artist-extra":true}`},
		{"provider_release", release.ID, release.ProviderKey, `{"year":2024}`, `{"release-extra":true}`},
		{"provider_recording", recording.ID, recording.ProviderKey, `{"duration":123}`, `{"recording-extra":true}`},
	} {
		var preserved bool
		query := `SELECT metadata=?::jsonb AND raw_source=?::jsonb FROM ` + entity.table + ` WHERE provider_id=? AND provider_key=?`
		if err := db.NewRaw(query, entity.meta, entity.raw, providerA.ID, entity.key).Scan(ctx, &preserved); err != nil || !preserved {
			t.Fatalf("partial title-only refresh erased %s metadata/source: preserved=%v err=%v", entity.table, preserved, err)
		}
	}
	// An explicitly supplied empty object is distinct from an omitted partial
	// field and intentionally clears the stored source detail.
	clearDetails := changedIDs
	clearDetails.Artists[0].Metadata = json.RawMessage(`{}`)
	clearDetails.Artists[0].RawSource = json.RawMessage(`{}`)
	clearDetails.Releases[0].Metadata = json.RawMessage(`{}`)
	clearDetails.Releases[0].RawSource = json.RawMessage(`{}`)
	clearDetails.Recordings[0].Metadata = json.RawMessage(`{}`)
	clearDetails.Recordings[0].RawSource = json.RawMessage(`{}`)
	clearTicket, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: clearTicket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{}`), Graph: clearDetails}); err != nil {
		t.Fatalf("apply explicit empty metadata/source: %v", err)
	}
	for _, entity := range []struct {
		table string
		id    uuid.UUID
	}{{"provider_artist", artist.ID}, {"provider_release", release.ID}, {"provider_recording", recording.ID}} {
		var cleared bool
		if err := db.NewRaw(`SELECT metadata='{}'::jsonb AND raw_source='{}'::jsonb FROM `+entity.table+` WHERE provider_id=? AND id=?`, providerA.ID, entity.id).Scan(ctx, &cleared); err != nil || !cleared {
			t.Fatalf("explicit empty JSON did not clear %s details: cleared=%v err=%v", entity.table, cleared, err)
		}
	}

	// Complete source reconciliation replaces the release collection, so tracks
	// may swap order, disappear, and return under the same identity.
	applyCompleteTracks := func(name string, tracks []persistence.ProviderReleaseTrack) {
		t.Helper()
		ticket, beginErr := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		trackGraph := persistence.ProviderGraph{
			Complete: true,
			Releases: []persistence.ProviderRelease{release},
			Credits: []persistence.ProviderReleaseArtistCredit{
				{ReleaseID: release.ID, Position: 0, ArtistID: artist.ID, NameJoinPhrase: " & "},
				{ReleaseID: release.ID, Position: 1, ArtistID: artist.ID},
			},
			Tracks: tracks,
			Entities: []persistence.ProviderSourceEntity{
				{Kind: "release", ProviderKey: release.ProviderKey, Name: release.Title, Fields: json.RawMessage(`{"title":"Release","media":[{}],"artist-credit":[{}],"normalized_tracks":[],"normalized_artist_credits":[{},{}]}`), RawSource: release.RawSource, Authority: 3, Complete: true},
			},
		}
		if applyErr := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{}`), Graph: trackGraph}); applyErr != nil {
			t.Fatalf("%s: %v", name, applyErr)
		}
	}
	track.Position, track2.Position = 1, 0
	applyCompleteTracks("swap tracks", []persistence.ProviderReleaseTrack{track, track2})
	assertTrackPosition := func(id uuid.UUID, position int, present bool) {
		t.Helper()
		var actualPosition int
		err := db.NewRaw(`SELECT position FROM provider_source_release_track WHERE provider_source_id=? AND track_id=?`, source.ID, id).Scan(ctx, &actualPosition)
		if !present {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("track %s presence = %v; want absent", id, err)
			}
			return
		}
		if err != nil || actualPosition != position {
			t.Fatalf("track %s position = %d, err=%v; want %d", id, actualPosition, err, position)
		}
	}
	assertTrackPosition(track.ID, 1, true)
	assertTrackPosition(track2.ID, 0, true)
	track.Position = 0
	applyCompleteTracks("remove second track", []persistence.ProviderReleaseTrack{track})
	assertTrackPosition(track.ID, 0, true)
	assertTrackPosition(track2.ID, 0, false)
	track.Position, track2.Position = 1, 0
	applyCompleteTracks("reintroduce removed track", []persistence.ProviderReleaseTrack{track, track2})
	assertTrackPosition(track.ID, 1, true)
	assertTrackPosition(track2.ID, 0, true)

	// A search result is partial and cannot hide the previously complete track list
	// or ordered credits, even when it contains no graph rows.
	partial, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: partial, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{}`), Graph: persistence.ProviderGraph{}}); err != nil {
		t.Fatal(err)
	}
	var presentTracks, presentCredits int
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_release_track WHERE provider_source_id=? AND release_id=?`, source.ID, release.ID).Scan(ctx, &presentTracks); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?`, source.ID, release.ID).Scan(ctx, &presentCredits); err != nil {
		t.Fatal(err)
	}
	if presentTracks != 2 || presentCredits != 2 {
		t.Fatalf("partial refresh erased complete graph: tracks=%d credits=%d", presentTracks, presentCredits)
	}
	other := persistence.ProviderRelease{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:other")), ProviderKey: "other", Title: "Other"}
	otherTrack := persistence.ProviderReleaseTrack{ID: uuid.New(), ReleaseID: other.ID, RecordingID: recording.ID, DisplayedNumber: "1"}
	applyCollection := func(key string, entity persistence.ProviderSourceEntity, rel persistence.ProviderRelease, tracks []persistence.ProviderReleaseTrack, credits []persistence.ProviderReleaseArtistCredit) {
		t.Helper()
		ticket, err := repository.BeginRefresh(ctx, source.ID, key, "cfg-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{}`),
			Graph: persistence.ProviderGraph{Complete: true, Releases: []persistence.ProviderRelease{rel}, Entities: []persistence.ProviderSourceEntity{entity}, Tracks: tracks, Credits: credits},
		}); err != nil {
			t.Fatal(err)
		}
	}
	otherEntity := persistence.ProviderSourceEntity{Kind: "release", ProviderKey: other.ProviderKey, Name: other.Title, Authority: 3, Complete: true,
		Fields: json.RawMessage(`{"media":[{}],"artist-credit":[{}],"normalized_tracks":[{}],"normalized_artist_credits":[{}]}`)}
	applyCollection("other", otherEntity, other, []persistence.ProviderReleaseTrack{otherTrack},
		[]persistence.ProviderReleaseArtistCredit{{ReleaseID: other.ID, ArtistID: artist.ID}})
	missing := persistence.ProviderSourceEntity{Kind: "release", ProviderKey: release.ProviderKey, Name: release.Title, Authority: 3, Complete: true, Fields: json.RawMessage(`{"title":"Release"}`)}
	applyCollection("missing", missing, release, nil, nil)
	low := missing
	low.Authority = 1
	low.Fields = json.RawMessage(`{"media":[],"artist-credit":[],"normalized_tracks":[],"normalized_artist_credits":[]}`)
	applyCollection("low", low, release, nil, nil)
	var preserved bool
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM provider_source_release_track WHERE provider_source_id=? AND release_id=?)=2 AND
		(SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?)=2 AND
		(SELECT (field_evidence->'__tracks'->>'authority')::int=3 AND (field_evidence->'__credits'->>'authority')::int=3
		 FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?)`,
		source.ID, release.ID, source.ID, release.ID, source.ID, release.ProviderKey).Scan(ctx, &preserved); err != nil || !preserved {
		t.Fatalf("missing or low-authority collections changed edges/evidence: preserved=%v err=%v", preserved, err)
	}
	empty := low
	empty.Authority = 3
	applyCollection("empty", empty, release, nil, nil)
	var cleared bool
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM provider_source_release_track WHERE provider_source_id=? AND release_id=?)=0 AND
		(SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?)=0 AND
		(SELECT fields->'normalized_tracks'='[]'::jsonb AND fields->'normalized_artist_credits'='[]'::jsonb
		 AND field_evidence->'normalized_tracks'=field_evidence->'__tracks'
		 AND field_evidence->'normalized_artist_credits'=field_evidence->'__credits'
		 FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?) AND
		(SELECT count(*) FROM provider_source_release_track WHERE provider_source_id=? AND release_id=?)=1 AND
		(SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?)=1 AND
		(SELECT title='Other' FROM provider_release WHERE id=?)`,
		source.ID, release.ID, source.ID, release.ID, source.ID, release.ProviderKey,
		source.ID, other.ID, source.ID, other.ID, other.ID).Scan(ctx, &cleared); err != nil || !cleared {
		t.Fatalf("empty collections or unrelated release state incorrect: cleared=%v err=%v", cleared, err)
	}

	// Invalid responses and unsuccessful calls do not replace the prior payload or
	// fetched timestamp. A successful malformed graph also rolls back its cache write.
	before, err := repository.GetCachedResponse(ctx, source.ID, "release/1")
	if err != nil {
		t.Fatal(err)
	}
	bad, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: bad, FetchedAt: time.Now(), Payload: json.RawMessage(`not json`)}); err == nil {
		t.Fatal("invalid JSON response was accepted")
	}
	after, err := repository.GetCachedResponse(ctx, source.ID, "release/1")
	if err != nil || string(after.Payload) != string(before.Payload) || !after.FetchedAt.Equal(*before.FetchedAt) {
		t.Fatalf("failed refresh changed successful cache: before=%+v after=%+v err=%v", before, after, err)
	}

	// Provider identity is part of every catalog foreign key, so cross-provider
	// links are rejected even when the referenced UUID exists.
	otherRelease := persistence.ProviderRelease{ID: uuid.New(), ProviderKey: "release-b", Title: "Other"}
	otherRecording := persistence.ProviderRecording{ID: uuid.New(), ProviderKey: "recording-b", Title: "Other"}
	if _, err := db.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, otherRelease.ID, providerB.ID, otherRelease.ProviderKey, otherRelease.Title).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, otherRecording.ID, providerB.ID, otherRecording.ProviderKey, otherRecording.Title).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES(?,?,?,?,?,?,?)`, uuid.New(), providerA.ID, otherRelease.ID, otherRecording.ID, 0, 0, "1").Exec(ctx); err == nil {
		t.Fatal("cross-provider track references were accepted")
	}
	fenced, err := repository.BeginRefresh(ctx, source.ID, "release/1", "cfg-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity='cfg-2' WHERE id=?`, source.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: fenced, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("response from obsolete source configuration was accepted")
	}
}

func TestProviderCacheRejectsPartialDirectLookupWithSyntheticGraph(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES('musicbrainz_config_identity','cfg-direct') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	repository := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repository.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "direct", Endpoint: "https://example.invalid", ConfigurationIdentity: "cfg-direct"}
	if err := repository.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	id := "00000000-0000-4000-8000-000000000001"
	ticket, err := repository.BeginRefresh(ctx, source.ID, "release-lookup:"+id, "cfg-direct")
	if err != nil {
		t.Fatal(err)
	}
	releaseID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+id))
	err = repository.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"id":"` + id + `","title":"Partial"}`),
		Graph: persistence.ProviderGraph{Complete: true, Releases: []persistence.ProviderRelease{{ID: releaseID, ProviderKey: id, Title: "Partial"}},
			Entities: []persistence.ProviderSourceEntity{{Kind: "release", ProviderKey: id, Authority: 3, Complete: true,
				Fields: json.RawMessage(`{"media":[],"normalized_tracks":[]}`)}}},
	})
	if err == nil {
		t.Fatal("partial lookup with synthetic complete graph was accepted")
	}
	var unchanged bool
	if err := db.NewRaw(`SELECT
		NOT EXISTS (SELECT 1 FROM provider_source_entity WHERE provider_source_id=?) AND
		NOT EXISTS (SELECT 1 FROM provider_release WHERE provider_id=?) AND
		EXISTS (SELECT 1 FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? AND payload IS NULL AND fetched_at IS NULL)`,
		source.ID, provider.ID, source.ID, ticket.CacheKey).Scan(ctx, &unchanged); err != nil || !unchanged {
		t.Fatalf("rejected lookup changed persisted state: unchanged=%v err=%v", unchanged, err)
	}
}

func TestProviderOperationDeliveryClaimIsAttemptFenced(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name, setting_value) VALUES('musicbrainz_config_identity', 'cfg-provider-op')`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "provider-op-test"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "mb-op-test", Endpoint: "https://musicbrainz.org/ws/2", ConfigurationIdentity: "cfg-provider-op"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	sourceID, identity, key := source.ID, "cfg-provider-op", "release-lookup:test"
	jobID := int64(918)
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
		InputSnapshot:    json.RawMessage(`{"schema_version":1,"mbid":"00000000-0000-4000-8000-000000000001"}`),
		ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key,
		RiverJobID: &jobID,
	}
	if err := persistence.NewSetupManagerRepository(db).CreateOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	repository := persistence.NewSetupManagerRepository(db)
	epoch1, claimed, err := repository.ClaimProviderOperationDelivery(ctx, operation.ID, 1, jobID)
	if err != nil || !claimed || epoch1 != 1 {
		t.Fatalf("claim provider delivery = epoch %d, claimed %v, %v", epoch1, claimed, err)
	}
	_, claimed, err = repository.ClaimProviderOperationDelivery(ctx, operation.ID, 1, jobID)
	if err != nil || claimed {
		t.Fatalf("duplicate provider delivery claim = %v, %v", claimed, err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	epoch2, claimed, err := repository.ClaimProviderOperationDelivery(ctx, operation.ID, 1, jobID)
	if err != nil || !claimed || epoch2 != epoch1+1 {
		t.Fatalf("recovered provider delivery claim = epoch %d, claimed %v, %v", epoch2, claimed, err)
	}
	_, claimed, err = repository.ClaimProviderOperationDelivery(ctx, operation.ID, 2, jobID)
	if err != nil || claimed {
		t.Fatalf("stale provider attempt claim = %v, %v", claimed, err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET state='running' WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, source.ID, key, identity)
	if err != nil {
		t.Fatal(err)
	}
	fence := &persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: 1, RiverJobID: jobID, ExecutionEpoch: epoch1}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"ok":true}`), Delivery: fence,
	}); err == nil {
		t.Fatal("expired provider execution applied cache data")
	}
	stored, err := cache.GetCachedResponse(ctx, source.ID, key)
	if err != nil || stored == nil || len(stored.Payload) != 0 {
		t.Fatalf("read after stale provider response: %+v, %v", stored, err)
	}
	_, err = repository.TransitionProviderOperationForDelivery(ctx, operation.ID, 1, jobID, epoch1, func(op *persistence.Operation) error {
		op.State = "failed"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if current, err := repository.GetOperation(ctx, operation.ID); err != nil || current.State != "running" {
		t.Fatalf("expired provider execution settled operation: %+v, %v", current, err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"ok":true}`),
		Delivery: &persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: 1, RiverJobID: jobID, ExecutionEpoch: epoch2},
	}); err != nil {
		t.Fatalf("apply current provider delivery: %v", err)
	}
	stored, err = cache.GetCachedResponse(ctx, source.ID, key)
	if err != nil || stored == nil || string(stored.Payload) != `{"ok": true}` {
		t.Fatalf("read current provider response: %+v, %v", stored, err)
	}
	if changed, err := repository.TransitionProviderOperationForDelivery(ctx, operation.ID, 1, jobID, epoch2, func(op *persistence.Operation) error {
		op.State = "succeeded"
		op.Stage = "current_execution"
		finishedAt := time.Now().UTC()
		op.FinishedAt = &finishedAt
		return nil
	}); err != nil || !changed {
		t.Fatalf("current execution success transition = %v, %v", changed, err)
	}
	if current, err := repository.GetOperation(ctx, operation.ID); err != nil || current.State != "succeeded" {
		t.Fatalf("current execution did not settle successfully: %+v, %v", current, err)
	}
	staleTicket, err := cache.BeginRefresh(ctx, source.ID, key, identity)
	if err != nil {
		t.Fatal(err)
	}
	fence.Attempt = 2
	fence.ExecutionEpoch = epoch2
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: staleTicket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"stale":true}`), Delivery: fence,
	}); err == nil {
		t.Fatal("stale operation attempt applied provider data")
	}
	after, err := cache.GetCachedResponse(ctx, source.ID, key)
	if err != nil || after == nil || string(after.Payload) != string(stored.Payload) {
		t.Fatalf("stale provider delivery changed successful cache: before=%s after=%v err=%v", stored.Payload, after, err)
	}
}

func TestProviderOperationAndRiverInsertRollbackTogether(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name, setting_value) VALUES('musicbrainz_config_identity', 'cfg-provider-rollback')`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "mb-rollback-test", Endpoint: "https://musicbrainz.org/ws/2", ConfigurationIdentity: "cfg-provider-rollback"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	localReleaseID, providerReleaseID, mbid := uuid.New(), uuid.New(), uuid.New()
	artistID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?, 'Bound Artist')`, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?, 'Bound release')`, localReleaseID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Bound Artist','')`, localReleaseID, artistID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Bound release')`, providerReleaseID, provider.ID, mbid.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(testpostgres.ManualBindingSQL("release", 1), provider.ID, providerReleaseID, localReleaseID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`CREATE TABLE provider_operation_enqueue_test_job(id bigint PRIMARY KEY)`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	jobID, sourceID, identity, key := int64(919), source.ID, "cfg-provider-rollback", "release-search:0:1:artist"
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_release_search", State: "queued", Stage: "queued",
		InputSnapshot: json.RawMessage(`{invalid`), ProviderSourceID: &sourceID,
		ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key,
		MusicBrainzReleaseBinding: &persistence.MusicBrainzReleaseBinding{LocalReleaseID: localReleaseID, MBID: uuid.NewString()},
	}
	err := persistence.NewSetupManagerRepository(db).CreateOperationAndEnqueue(ctx, operation,
		providerOperationTestInserter{jobID: jobID}, providerOperationTestArgs{}, nil)
	if !errors.Is(err, persistence.ErrMusicBrainzReleaseBindingChanged) {
		t.Fatalf("stale binding admission error = %v, want binding change", err)
	}
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM provider_operation_enqueue_test_job`).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Fatalf("stale binding inserted %d River jobs", jobs)
	}
	operation.ID = uuid.New()
	operation.InputSnapshot = json.RawMessage(`{invalid`)
	operation.MusicBrainzReleaseBinding.MBID = mbid.String()
	err = persistence.NewSetupManagerRepository(db).CreateOperationAndEnqueue(ctx, operation,
		providerOperationTestInserter{jobID: jobID}, providerOperationTestArgs{}, nil)
	if err == nil {
		t.Fatal("invalid operation unexpectedly committed")
	}
	var operations int
	if err := db.NewRaw(`SELECT count(*) FROM provider_operation_enqueue_test_job`).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id=?`, operation.ID).Scan(ctx, &operations); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 || operations != 0 {
		t.Fatalf("enqueue transaction was partially committed: test jobs=%d operations=%d", jobs, operations)
	}
}

func TestMusicBrainzStableSourceIdentityAndConfigurationSwitchback(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	cache := persistence.NewProviderCacheRepository(db)
	if err := registry.SetMusicBrainzConfig(ctx, "public", ""); err != nil {
		t.Fatal(err)
	}
	publicConfig, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publicA, err := cache.ResolveMusicBrainzSource(ctx, "https://musicbrainz.org/ws/2", publicConfig.Identity)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, publicA.ID, "fixture-switchback", publicConfig.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Revision: "saved-revision", Payload: json.RawMessage(`{"id":"saved"}`),
		Graph: persistence.ProviderGraph{Entities: []persistence.ProviderSourceEntity{{Kind: "release", ProviderKey: "release-one", Name: "Saved", Fields: json.RawMessage(`{"title":"Saved"}`), RawSource: json.RawMessage(`{"title":"Saved"}`), Authority: 3, Complete: true}}},
	}); err != nil {
		t.Fatal(err)
	}
	policy := persistence.NewSetupManagerRepository(db)
	if err := policy.SetCatalogPolicy(ctx, "musicbrainz", 10, false); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.BeginRefresh(ctx, publicA.ID, "fixture-switchback", publicConfig.Identity); !errors.Is(err, persistence.ErrCatalogDisabled) {
		t.Fatalf("disabled provider reserved a refresh: %v", err)
	}
	saved, err := cache.GetCachedResponse(ctx, publicA.ID, "fixture-switchback")
	if err != nil || saved == nil || saved.Generation != ticket.Generation || saved.Revision == nil || *saved.Revision != "saved-revision" {
		t.Fatalf("disabled catalog changed cache: %+v, %v", saved, err)
	}
	if err := policy.SetCatalogPolicy(ctx, "musicbrainz", 10, true); err != nil {
		t.Fatal(err)
	}
	staleTicket, err := cache.BeginRefresh(ctx, publicA.ID, "stale-after-switch", publicConfig.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://local.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: staleTicket, FetchedAt: time.Now().UTC(), Payload: json.RawMessage(`{"stale":true}`),
	}); err == nil {
		t.Fatal("response reserved under an old configuration was accepted")
	}
	localConfig, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := cache.ResolveMusicBrainzSource(ctx, musicbrainz.APIEndpoint(localConfig.BaseURL), localConfig.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if local.ID == publicA.ID || local.ProviderID != publicA.ProviderID {
		t.Fatalf("source identity must vary by endpoint while provider remains stable: public=%+v local=%+v", publicA, local)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "public", ""); err != nil {
		t.Fatal(err)
	}
	publicConfigAgain, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publicAgain, err := cache.ResolveMusicBrainzSource(ctx, "https://musicbrainz.org/ws/2", publicConfigAgain.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if publicAgain.ID != publicA.ID || publicAgain.ConfigurationIdentity == publicA.ConfigurationIdentity {
		t.Fatalf("public source was not deterministically reused with the current config fence: first=%+v second=%+v", publicA, publicAgain)
	}
	cached, err := cache.GetCachedResponse(ctx, publicAgain.ID, "fixture-switchback")
	var cachedPayload struct {
		ID string `json:"id"`
	}
	if cached != nil {
		if err := json.Unmarshal(cached.Payload, &cachedPayload); err != nil {
			t.Fatalf("decode switchback cache payload: %v", err)
		}
	}
	if err != nil || cached == nil || cachedPayload.ID != "saved" || cached.Revision == nil || *cached.Revision != "saved-revision" {
		t.Fatalf("switchback did not retain successful endpoint cache: cached=%+v err=%v", cached, err)
	}
}
