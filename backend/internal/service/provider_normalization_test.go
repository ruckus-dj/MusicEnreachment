package service

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	releaseMBID   = "00000000-0000-4000-8000-000000000001"
	recordingMBID = "00000000-0000-4000-8000-000000000002"
	artistMBID    = "00000000-0000-4000-8000-000000000003"
	trackMBID     = "00000000-0000-4000-8000-000000000004"
)

func TestNormalizeMusicBrainzReleaseLookupPreservesOrderedCreditsTracksAndUnknownFields(t *testing.T) {
	result := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"Album","unknown_release":{"kept":true},
		"artist-credit":[
			{"artist":{"id":"` + artistMBID + `","name":"Artist","unknown_artist":1},"joinphrase":" feat. "},
			{"artist":{"id":"` + artistMBID + `","name":"Artist"},"joinphrase":""}
		],
		"media":[{"tracks":[{"id":"` + trackMBID + `","number":"A-1","position":"1","length":9000,"recording":{"id":"` + recordingMBID + `","title":"Song","length":10000,"unknown_recording":true}},
		{"number":"pregap","recording":{"id":"00000000-0000-4000-8000-000000000005","title":"Pregap"}}]}]
	}`)}}
	graph, err := NormalizeMusicBrainzReleaseLookup(result)
	if err != nil {
		t.Fatal(err)
	}
	if !graph.Complete || len(graph.Releases) != 1 || len(graph.Credits) != 2 || len(graph.Tracks) != 2 {
		t.Fatalf("normalized release graph = %+v", graph)
	}
	if graph.Credits[0].Position != 0 || graph.Credits[1].Position != 1 || graph.Credits[0].ArtistID != graph.Credits[1].ArtistID || graph.Credits[0].NameJoinPhrase != " feat. " {
		t.Fatalf("ordered repeated artist credits were lost: %+v", graph.Credits)
	}
	wantTrackID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:track:"+trackMBID))
	if graph.Tracks[0].ID != wantTrackID || graph.Tracks[0].Position != 0 || graph.Tracks[0].Medium != 0 || graph.Tracks[0].DisplayedNumber != "A-1" || graph.Tracks[1].DisplayedNumber != "pregap" {
		t.Fatalf("track numeric/display positions = %+v", graph.Tracks)
	}
	var releaseRaw map[string]json.RawMessage
	if err := json.Unmarshal(graph.Releases[0].RawSource, &releaseRaw); err != nil {
		t.Fatal(err)
	}
	if releaseRaw["unknown_release"] == nil {
		t.Fatalf("unknown raw release field was dropped: %s", graph.Releases[0].RawSource)
	}
	if graph.Entities[0].Complete != true {
		t.Fatalf("top-level lookup release was not marked complete: %+v", graph.Entities)
	}
	var releaseFields map[string]json.RawMessage
	if err := json.Unmarshal(graph.Entities[0].Fields, &releaseFields); err != nil {
		t.Fatal(err)
	}
	var normalizedCredits, normalizedTracks []json.RawMessage
	if err := json.Unmarshal(releaseFields["normalized_artist_credits"], &normalizedCredits); err != nil {
		t.Fatalf("normalized ordered credits missing: %s", graph.Entities[0].Fields)
	}
	if err := json.Unmarshal(releaseFields["normalized_tracks"], &normalizedTracks); err != nil || len(normalizedCredits) != 2 || len(normalizedTracks) != 2 {
		t.Fatalf("normalized credit/track projection incomplete: credits=%d tracks=%d err=%v", len(normalizedCredits), len(normalizedTracks), err)
	}
	var normalizedTrack map[string]json.RawMessage
	if err := json.Unmarshal(normalizedTracks[0], &normalizedTrack); err != nil || string(normalizedTrack["length"]) != "9000" || string(normalizedTrack["recording_provider_key"]) != `"`+recordingMBID+`"` {
		t.Fatalf("release track length/key not preserved separately from recording length: %s err=%v", normalizedTracks[0], err)
	}
	var normalizedTrackValues []persistence.ProviderNormalizedTrack
	if err := json.Unmarshal(releaseFields["normalized_tracks"], &normalizedTrackValues); err != nil {
		t.Fatal(err)
	}
	if len(graph.Recordings) != 2 || graph.Recordings[0].Title != "" || graph.Recordings[0].RawSource != nil || graph.Recordings[1].Title != "" || graph.Recordings[1].RawSource != nil {
		t.Fatalf("embedded recordings published provider-wide details: %+v", graph.Recordings)
	}
	if string(normalizedTrackValues[0].TrackRecording) != `{"id":"`+recordingMBID+`","title":"Song","length":10000,"unknown_recording":true}` {
		t.Fatalf("position-scoped embedded recording = %s", normalizedTrackValues[0].TrackRecording)
	}
	if normalizedTrackValues[0].ArtistCredit != nil {
		t.Fatalf("track without an override invented artist credit: %s", *normalizedTrackValues[0].ArtistCredit)
	}
}

func TestNormalizeMusicBrainzRecordingEvidenceIsDirectOnly(t *testing.T) {
	const trackArtistMBID = "00000000-0000-4000-8000-000000000010"
	recordingArtistCredit := json.RawMessage(`[{"name":"Recording Artist","joinphrase":"","artist":{"id":"` + artistMBID + `","name":"Recording Artist","sort-name":"Artist, Recording"}}]`)
	recordingRaw := json.RawMessage(`{"id":"` + recordingMBID + `","title":"Recording","length":10000,"artist-credit":` + string(recordingArtistCredit) + `,"unknown_recording":{"kept":true}}`)
	positionCredit := json.RawMessage(`[{"name":"Track Artist","joinphrase":" feat. ","artist":{"id":"` + trackArtistMBID + `","name":"Track Artist"}}]`)
	releaseRaw := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","media":[{"tracks":[{"id":"` + trackMBID + `","number":"A-1","title":"Track Title","length":9000,"artist-credit":` + string(positionCredit) + `,"recording":` + string(recordingRaw) + `}]}]}`)
	recording := musicbrainz.Entity{Raw: recordingRaw}
	release := musicbrainz.Entity{Raw: releaseRaw}

	releaseSearch, err := NormalizeMusicBrainzReleaseSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{release}})
	if err != nil {
		t.Fatal(err)
	}
	releaseLookup, err := NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: release})
	if err != nil {
		t.Fatal(err)
	}
	recordingSearch, err := NormalizeMusicBrainzRecordingSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{recording}})
	if err != nil {
		t.Fatal(err)
	}
	recordingLookup, err := NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: recording})
	if err != nil {
		t.Fatal(err)
	}

	recordingID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+recordingMBID))
	for _, item := range []struct {
		name      string
		graph     persistence.ProviderGraph
		authority int
		direct    bool
	}{
		{"release search", releaseSearch, 2, false},
		{"release lookup", releaseLookup, 3, false},
		{"recording search", recordingSearch, 2, false},
		{"recording lookup", recordingLookup, 3, true},
	} {
		t.Run(item.name, func(t *testing.T) {
			if len(item.graph.Recordings) != 1 {
				t.Fatalf("recording identity rows = %+v", item.graph.Recordings)
			}
			wantRecording := persistence.ProviderRecording{ID: recordingID, ProviderKey: recordingMBID}
			if item.direct {
				wantRecording.Title = "Recording"
				wantRecording.RawSource = recordingRaw
			}
			if got := item.graph.Recordings[0]; !reflect.DeepEqual(got, wantRecording) {
				t.Fatalf("recording identity = %+v, want %+v", got, wantRecording)
			}

			wantArtists := []string{artistMBID}
			if strings.HasPrefix(item.name, "release") {
				wantArtists = append(wantArtists, trackArtistMBID)
			}
			if len(item.graph.Artists) != len(wantArtists) {
				t.Fatalf("artist identities = %+v", item.graph.Artists)
			}
			for index, artist := range item.graph.Artists {
				if artist.ProviderKey != wantArtists[index] || artist.Name != "" || artist.Metadata != nil || len(artist.RawSource) != 0 {
					t.Fatalf("artist identity contains nested card fields: %+v", artist)
				}
			}
			for _, entity := range item.graph.Entities {
				if entity.Kind == "artist" {
					t.Fatalf("nested artist created a source card: %+v", entity)
				}
			}

			entity, accepted := recordingSourceEntity(item.graph, recordingMBID)
			if !item.direct {
				if accepted {
					t.Fatalf("embedded or search recording created an accepted projection: %+v", entity)
				}
				return
			}
			if !accepted {
				t.Fatal("missing direct recording source entity")
			}
			if entity.Authority != item.authority || entity.Name != "Recording" || entity.Complete {
				t.Fatalf("recording source entity = %+v", entity)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(entity.Fields, &fields); err != nil {
				t.Fatal(err)
			}
			wantFields := map[string]string{
				"title":             `"Recording"`,
				"length":            `10000`,
				"artist-credit":     string(recordingArtistCredit),
				"unknown_recording": `{"kept":true}`,
			}
			if len(fields) != len(wantFields) {
				t.Fatalf("recording source fields = %s", entity.Fields)
			}
			for field, want := range wantFields {
				if string(fields[field]) != want {
					t.Fatalf("recording source field %q = %s, want %s", field, fields[field], want)
				}
			}
			if entity.FieldEvidence["title"].Authority != item.authority || entity.FieldEvidence["artist-credit"].Authority != item.authority ||
				entity.FieldEvidence[persistence.DirectRecordingLookupEvidence].Authority != item.authority {
				t.Fatalf("recording field evidence = %+v", entity.FieldEvidence)
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(entity.RawSource, &raw); err != nil {
				t.Fatal(err)
			}
			if string(raw["id"]) != `"`+recordingMBID+`"` || string(raw["unknown_recording"]) != `{"kept":true}` {
				t.Fatalf("direct recording raw source = %s", entity.RawSource)
			}
		})
	}

	for _, item := range []struct {
		name      string
		graph     persistence.ProviderGraph
		authority int
	}{
		{"release search", releaseSearch, 2},
		{"release lookup", releaseLookup, 3},
	} {
		t.Run(item.name+"/track recording", func(t *testing.T) {
			tracks, evidence := normalizedReleaseTracks(t, item.graph, releaseMBID)
			if evidence.Authority != item.authority {
				t.Fatalf("normalized track evidence = %+v, want authority %d", evidence, item.authority)
			}
			if len(tracks) != 1 {
				t.Fatalf("normalized tracks = %+v", tracks)
			}
			track := tracks[0]
			if track.ID != uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:track:"+trackMBID)) ||
				track.RecordingID != recordingID || track.Medium != 0 || track.Position != 0 ||
				track.DisplayedNumber != "A-1" || track.RecordingProviderKey != recordingMBID ||
				track.LengthMS == nil || *track.LengthMS != 9000 || track.Title != "Track Title" {
				t.Fatalf("normalized track = %+v", track)
			}
			if track.ArtistCredit == nil || string(*track.ArtistCredit) != string(positionCredit) {
				t.Fatalf("track artist credit = %v, want %s", track.ArtistCredit, positionCredit)
			}
			if string(track.TrackRecording) != string(recordingRaw) {
				t.Fatalf("position-scoped recording = %s, want %s", track.TrackRecording, recordingRaw)
			}
		})
	}
}

func recordingSourceEntity(graph persistence.ProviderGraph, providerKey string) (persistence.ProviderSourceEntity, bool) {
	for _, entity := range graph.Entities {
		if entity.Kind == "recording" && entity.ProviderKey == providerKey {
			return entity, true
		}
	}
	return persistence.ProviderSourceEntity{}, false
}

func normalizedReleaseTracks(t *testing.T, graph persistence.ProviderGraph, releaseKey string) ([]persistence.ProviderNormalizedTrack, persistence.ProviderFieldEvidence) {
	t.Helper()
	for _, entity := range graph.Entities {
		if entity.Kind != "release" || entity.ProviderKey != releaseKey {
			continue
		}
		var fields struct {
			Tracks []persistence.ProviderNormalizedTrack `json:"normalized_tracks"`
		}
		if err := json.Unmarshal(entity.Fields, &fields); err != nil {
			t.Fatal(err)
		}
		return fields.Tracks, entity.FieldEvidence["normalized_tracks"]
	}
	t.Fatalf("missing release source entity %s", releaseKey)
	return nil, persistence.ProviderFieldEvidence{}
}

func TestNormalizeMusicBrainzSearchAndRecordingLookupRemainPartial(t *testing.T) {
	search := musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"Search hit","score":0,"release_extra":"unknown"
	}`)}}}
	graph, err := NormalizeMusicBrainzReleaseSearch(search)
	if err != nil {
		t.Fatal(err)
	}
	if graph.Complete || len(graph.Entities) != 1 || graph.Entities[0].Complete {
		t.Fatalf("release search became complete: %+v", graph)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["score"]) != "0" || fields["release_extra"] == nil {
		t.Fatalf("zero score or unknown field was not retained: %s", graph.Entities[0].Fields)
	}

	lookup := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: json.RawMessage(`{
		"id":"` + recordingMBID + `","title":"Recording","releases":[{"id":"` + releaseMBID + `","title":"Summary","release_extra":true}]
	}`)}}
	partial, err := NormalizeMusicBrainzRecordingLookup(lookup)
	if err != nil {
		t.Fatal(err)
	}
	if partial.Complete || len(partial.Recordings) != 1 || len(partial.Releases) != 1 || len(partial.Entities) != 1 || partial.Releases[0].Title != "" || len(partial.Releases[0].RawSource) != 0 {
		t.Fatalf("recording lookup incorrectly completed nested release summary: %+v", partial)
	}
	if partial.Recordings[0].Title != "Recording" || string(partial.Recordings[0].RawSource) != string(lookup.Entity.Raw) {
		t.Fatalf("direct recording lookup did not publish identity details: %+v", partial.Recordings[0])
	}
}

func TestNormalizeArtistSearchAndBrowseAreSparseAndPreserveRawFields(t *testing.T) {
	artists, err := NormalizeMusicBrainzArtistSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{
		ID: artistMBID, Name: "Artist", Raw: json.RawMessage(`{"id":"` + artistMBID + `","name":"Artist","disambiguation":"band","future":true}`),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if artists.Complete || len(artists.Artists) != 1 || len(artists.Entities) != 1 || artists.Entities[0].Complete {
		t.Fatalf("artist search graph = %+v", artists)
	}
	if !strings.Contains(string(artists.Artists[0].RawSource), `"future"`) {
		t.Fatalf("raw artist source lost: %s", artists.Artists[0].RawSource)
	}

	releases, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{
		ID: releaseMBID, Title: "Album", Raw: json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","date":"1998","disambiguation":"remaster","label-info":[{"catalog-number":"ABC"}],"release-group":{"id":"` + trackMBID + `"}}`),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if releases.Complete || len(releases.Releases) != 1 || len(releases.Tracks) != 0 || len(releases.Entities) != 1 || releases.Entities[0].Complete {
		t.Fatalf("release browse graph = %+v", releases)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(releases.Entities[0].Fields, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["date"] == nil || fields["disambiguation"] == nil || fields["label-info"] == nil || fields["media"] != nil {
		t.Fatalf("browse fields did not remain sparse/preserved: %s", releases.Entities[0].Fields)
	}
}

func TestNormalizeMusicBrainzArtistLookupRetainsDirectFields(t *testing.T) {
	raw := json.RawMessage(`{"id":"` + artistMBID + `","name":"Artist","sort-name":"Artist, The","genres":[{"name":"rock"}],"relations":[]}`)
	graph, err := NormalizeMusicBrainzArtistLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: raw}})
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Artists) != 1 || len(graph.Entities) != 1 {
		t.Fatalf("artist lookup graph = %+v", graph)
	}
	entity := graph.Entities[0]
	if entity.Kind != "artist" || entity.ProviderKey != artistMBID || entity.Authority != 3 || !entity.Complete {
		t.Fatalf("artist lookup entity = %+v", entity)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(entity.Fields, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"name", "sort-name", "genres", "relations"} {
		if _, ok := fields[field]; !ok {
			t.Errorf("missing direct field %q", field)
		}
	}
}

func TestAppendSourceEntityMergesFieldAuthorityIndependently(t *testing.T) {
	var graph persistence.ProviderGraph
	if err := normalizeRecording(json.RawMessage(`{"id":"`+recordingMBID+`","title":"Recording","country":"GB"}`), &graph, 2, true); err != nil {
		t.Fatal(err)
	}
	if err := normalizeRelease(json.RawMessage(`{"id":"`+releaseMBID+`","title":"Release search","date":"2026"}`), &graph, false, false, 2); err != nil {
		t.Fatal(err)
	}
	if err := normalizeRelease(json.RawMessage(`{"id":"`+releaseMBID+`","title":"Nested summary","country":"US"}`), &graph, false, false, 1); err != nil {
		t.Fatal(err)
	}
	entity := &graph.Entities[1]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(entity.Fields, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["country"]) != `"US"` || string(fields["date"]) != `"2026"` || entity.FieldEvidence["country"].Authority != 1 {
		t.Fatalf("field-level winner lost during mixed-authority merge: %s", entity.Fields)
	}
	if err := normalizeRelease(json.RawMessage(`{"id":"`+releaseMBID+`","title":"Release search","country":"CA"}`), &graph, false, false, 2); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(entity.Fields, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["country"]) != `"CA"` {
		t.Fatalf("later search did not supersede nested country: %s", entity.Fields)
	}
	if entity.Authority != 2 || entity.FieldEvidence["country"].Authority != 2 || entity.FieldEvidence["date"].Authority != 2 || entity.FieldEvidence["name"].Authority != 2 {
		t.Fatalf("entity or field provenance incorrect: %+v", entity)
	}
}

func TestNormalizeReleaseTracksPreserveOmittedCollectionsAndHonorExplicitEmpty(t *testing.T) {
	lookup := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"Album","media":[{"tracks":[{"id":"` + trackMBID + `","number":"1","recording":{"id":"` + recordingMBID + `","title":"Song"}}]}]
	}`)}}
	graph, err := NormalizeMusicBrainzReleaseLookup(lookup)
	if err != nil {
		t.Fatal(err)
	}
	entity := &graph.Entities[0]
	var populated map[string]json.RawMessage
	if err := json.Unmarshal(entity.Fields, &populated); err != nil {
		t.Fatal(err)
	}
	if len(graph.Tracks) != 1 || len(populated["normalized_tracks"]) == 0 {
		t.Fatalf("initial populated track projection missing: tracks=%d fields=%s", len(graph.Tracks), entity.Fields)
	}
	if err := normalizeRelease(json.RawMessage(`{"id":"`+releaseMBID+`","title":"Album","media":[{}]}`), &graph, true, false, 2); err != nil {
		t.Fatal(err)
	}
	var preserved map[string]json.RawMessage
	if err := json.Unmarshal(entity.Fields, &preserved); err != nil {
		t.Fatal(err)
	}
	if string(preserved["normalized_tracks"]) != string(populated["normalized_tracks"]) || len(graph.Tracks) != 1 {
		t.Fatalf("omitted medium tracks erased existing data: fields=%s tracks=%d", entity.Fields, len(graph.Tracks))
	}

	var emptyGraph persistence.ProviderGraph
	if err := normalizeRelease(json.RawMessage(`{"id":"`+releaseMBID+`","title":"Album","media":[{"tracks":[]}]}`), &emptyGraph, true, true, 3); err != nil {
		t.Fatal(err)
	}
	var emptyFields map[string]json.RawMessage
	if err := json.Unmarshal(emptyGraph.Entities[0].Fields, &emptyFields); err != nil {
		t.Fatal(err)
	}
	if string(emptyFields["normalized_tracks"]) != "[]" {
		t.Fatalf("explicit complete empty track list was not represented: %s", emptyGraph.Entities[0].Fields)
	}

	var partialGraph persistence.ProviderGraph
	if err := normalizeRelease(json.RawMessage(`{"id":"`+releaseMBID+`","title":"Album","media":[{"tracks":[]},{}]}`), &partialGraph, true, false, 2); err != nil {
		t.Fatal(err)
	}
	var partialFields map[string]json.RawMessage
	if err := json.Unmarshal(partialGraph.Entities[0].Fields, &partialFields); err != nil {
		t.Fatal(err)
	}
	if partialFields["normalized_tracks"] != nil {
		t.Fatalf("partially omitted media was treated as a complete empty tracklist: %s", partialGraph.Entities[0].Fields)
	}
}

func TestNormalizeMusicBrainzTrackLengthRejectsNullAndPreservesExplicitZero(t *testing.T) {
	lookup := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"Album","media":[{"tracks":[
			{"id":"00000000-0000-4000-8000-000000000010","number":"1","recording":{"id":"00000000-0000-4000-8000-000000000011","title":"Omitted"}},
			{"id":"00000000-0000-4000-8000-000000000012","number":"2","length":null,"recording":{"id":"00000000-0000-4000-8000-000000000013","title":"Null"}},
			{"id":"00000000-0000-4000-8000-000000000014","number":"3","length":0,"recording":{"id":"00000000-0000-4000-8000-000000000015","title":"Zero"}},
			{"id":"00000000-0000-4000-8000-000000000016","number":"4","length":9000,"recording":{"id":"00000000-0000-4000-8000-000000000017","title":"Positive"}}
		]}]}`)}}
	graph, err := NormalizeMusicBrainzReleaseLookup(lookup)
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Tracks) != 4 {
		t.Fatalf("normalized tracks = %d, want 4", len(graph.Tracks))
	}
	if got := graph.Tracks[0].LengthMS; got != nil {
		t.Fatalf("omitted track length = %d, want nil", *got)
	}
	if got := graph.Tracks[1].LengthMS; got != nil {
		t.Fatalf("null track length = %d, want nil", *got)
	}
	if got := graph.Tracks[2].LengthMS; got == nil || *got != 0 {
		t.Fatalf("explicit zero track length = %v, want 0", got)
	}
	if got := graph.Tracks[3].LengthMS; got == nil || *got != 9000 {
		t.Fatalf("positive track length = %v, want 9000", got)
	}
}
