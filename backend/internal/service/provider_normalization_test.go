package service

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

const (
	releaseMBID   = "00000000-0000-4000-8000-000000000001"
	recordingMBID = "00000000-0000-4000-8000-000000000002"
	artistMBID    = "00000000-0000-4000-8000-000000000003"
	trackMBID     = "00000000-0000-4000-8000-000000000004"
)

func TestNormalizeMusicBrainzTrackIdentityIsEditionScoped(t *testing.T) {
	const otherRelease = "00000000-0000-4000-8000-000000000010"
	card := func(release, track string) musicbrainz.LookupResult {
		raw := json.RawMessage(`{"id":"` + release + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"` + track + `","position":1,"title":"Song","number":"1","recording":{"id":"` + recordingMBID + `","title":"Song"}}]}]}`)
		return musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: release, Raw: raw}}
	}
	first, err := NormalizeMusicBrainzReleaseLookup(card(releaseMBID, trackMBID))
	if err != nil {
		t.Fatal(err)
	}
	second, err := NormalizeMusicBrainzReleaseLookup(card(otherRelease, trackMBID))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Tracks) != 1 || len(second.Tracks) != 1 || first.Tracks[0].ID == second.Tracks[0].ID {
		t.Fatalf("shared native track identities: %+v %+v", first.Tracks, second.Tracks)
	}
	fallback := persistence.ProviderGraph{}
	if err := normalizeRelease(card(releaseMBID, "").Entity.Raw, &fallback, true, true, 3); err != nil {
		t.Fatal(err)
	}
	want := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:track:"+releaseMBID+":0:0:"+recordingMBID))
	if len(fallback.Tracks) != 1 || fallback.Tracks[0].ID != want {
		t.Fatalf("fallback identity = %+v, want %s", fallback.Tracks, want)
	}
}

func TestNormalizeMusicBrainzReleaseLookupPreservesOrderedCreditsTracksAndUnknownFields(t *testing.T) {
	result := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"Album","unknown_release":{"kept":true},
		"artist-credit":[
			{"artist":{"id":"` + artistMBID + `","name":"Artist","unknown_artist":1},"joinphrase":" feat. "},
			{"artist":{"id":"` + artistMBID + `","name":"Artist"},"joinphrase":""}
		],
		"media":[{"track-count":2,"track-offset":0,"tracks":[{"id":"` + trackMBID + `","number":"A-1","position":1,"title":"Song","length":9000,"recording":{"id":"` + recordingMBID + `","title":"Song","length":10000,"unknown_recording":true}},
		{"id":"00000000-0000-4000-8000-000000000006","number":"pregap","position":2,"title":"Pregap","recording":{"id":"00000000-0000-4000-8000-000000000005","title":"Pregap"}}]}]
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
	wantTrackID := musicbrainz.ReleaseTrackID(releaseMBID, trackMBID)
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
	for i, track := range normalizedTrackValues {
		if track.MusicBrainzPosition == nil || *track.MusicBrainzPosition != i+1 || track.Position != i {
			t.Fatalf("provider position confused with slot or printed label: %+v", track)
		}
	}
	if len(graph.Recordings) != 2 || graph.Recordings[0].Title != "" || graph.Recordings[0].RawSource != nil || graph.Recordings[1].Title != "" || graph.Recordings[1].RawSource != nil {
		t.Fatalf("embedded recordings published provider-wide details: %+v", graph.Recordings)
	}
	if string(normalizedTrackValues[0].TrackRecording) != `{"id":"`+recordingMBID+`","length":10000,"title":"Song","unknown_recording":true}` {
		t.Fatalf("position-scoped embedded recording = %s", normalizedTrackValues[0].TrackRecording)
	}
	if normalizedTrackValues[0].ArtistCredit != nil {
		t.Fatalf("track without an override invented artist credit: %s", *normalizedTrackValues[0].ArtistCredit)
	}
	// Array order, printed numbers and ordinal position are independent.
	swapped := strings.Replace(string(result.Entity.Raw), `"position":1`, `"position":7`, 1)
	result.Entity.Raw = json.RawMessage(swapped)
	graph, err = NormalizeMusicBrainzReleaseLookup(result)
	if err != nil {
		t.Fatal(err)
	}
	ordered, _ := normalizedReleaseTracks(t, graph, releaseMBID)
	if len(ordered) != 2 || ordered[1].ID != wantTrackID || ordered[1].Position != 1 ||
		ordered[1].MusicBrainzPosition == nil || *ordered[1].MusicBrainzPosition != 7 ||
		graph.Tracks[1].ID != wantTrackID || string(graph.Releases[0].RawSource) != swapped {
		t.Fatalf("did not preserve MusicBrainz order and original payload: %+v", ordered)
	}
}

func TestNormalizeMusicBrainzReleaseLookupPregap(t *testing.T) {
	pregap := `{"id":"00000000-0000-4000-8000-000000000006","position":0,"number":"0","title":"Hidden","artist-credit":[{"artist":{"id":"` + artistMBID + `","name":"First"},"joinphrase":" & "},{"artist":{"id":"00000000-0000-4000-8000-000000000007","name":"Second"},"joinphrase":""}],"recording":{"id":"00000000-0000-4000-8000-000000000005","title":"Hidden"}}`
	main := `{"id":"` + trackMBID + `","position":1,"number":"1","title":"Song","recording":{"id":"` + recordingMBID + `","title":"Song"}}`
	data := `{"id":"00000000-0000-4000-8000-000000000008","position":2,"number":"2","title":"Data","recording":{"id":"00000000-0000-4000-8000-000000000009","title":"Data"}}`
	for _, tc := range []struct {
		name, medium string
		count        int
	}{
		{"with main and data", `{"track-count":1,"track-offset":0,"pregap":` + pregap + `,"tracks":[` + main + `],"data-tracks":[` + data + `]}`, 2},
		{"pregap only", `{"track-count":0,"pregap":` + pregap + `}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","media":[` + tc.medium + `]}`)
			graph, err := NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: releaseMBID, Raw: raw}})
			if err != nil {
				t.Fatal(err)
			}
			if len(graph.Tracks) != tc.count || graph.Tracks[0].Position != 0 || graph.Tracks[0].DisplayedNumber != "0" ||
				graph.Tracks[0].ID != musicbrainz.ReleaseTrackID(releaseMBID, "00000000-0000-4000-8000-000000000006") {
				t.Fatalf("tracks = %+v", graph.Tracks)
			}
			if tc.count == 2 && (graph.Tracks[1].Position != 1 || graph.Tracks[1].DisplayedNumber != "1") {
				t.Fatalf("main position = %+v", graph.Tracks[1])
			}
			var fields struct {
				Tracks []persistence.ProviderNormalizedTrack `json:"normalized_tracks"`
			}
			if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
				t.Fatal(err)
			}
			if len(fields.Tracks) != tc.count || fields.Tracks[0].ArtistCredit == nil ||
				fields.Tracks[0].MusicBrainzPosition == nil || *fields.Tracks[0].MusicBrainzPosition != 0 ||
				!strings.Contains(string(fields.Tracks[0].TrackRecording), `"title":"Hidden"`) || !strings.Contains(string(graph.Releases[0].RawSource), `"data-tracks"`) && tc.count == 2 {
				t.Fatalf("projection = %+v raw = %s", fields.Tracks, graph.Releases[0].RawSource)
			}
			var credits []struct {
				JoinPhrase string                `json:"joinphrase"`
				Artist     struct{ Name string } `json:"artist"`
			}
			if err := json.Unmarshal(*fields.Tracks[0].ArtistCredit, &credits); err != nil || len(credits) != 2 || credits[0].Artist.Name != "First" || credits[0].JoinPhrase != " & " || credits[1].Artist.Name != "Second" {
				t.Fatalf("ordered pregap credits = %+v, err=%v", credits, err)
			}
		})
	}
}

func TestCanonicalMusicBrainzField(t *testing.T) {
	first := json.RawMessage(`{"b":[{"y":9007199254740993,"x":1},{"x":2}],"a":null}`)
	reorderedKeys := json.RawMessage(`{"a":null,"b":[{"x":1,"y":9007199254740993},{"x":2}]}`)
	reorderedArray := json.RawMessage(`{"a":null,"b":[{"x":2},{"x":1,"y":9007199254740993}]}`)
	canonical := func(raw json.RawMessage) string {
		t.Helper()
		result, err := canonicalMusicBrainzField(raw)
		if err != nil {
			t.Fatal(err)
		}
		return string(result)
	}
	if canonical(first) != canonical(reorderedKeys) {
		t.Fatal("object key order changed the canonical value")
	}
	if canonical(first) == canonical(reorderedArray) {
		t.Fatal("array order was lost")
	}
	if got := canonical(first); got != `{"a":null,"b":[{"x":1,"y":9007199254740993},{"x":2}]}` {
		t.Fatalf("canonical value = %s", got)
	}
}

func TestCanonicalMusicBrainzUnorderedArray(t *testing.T) {
	first, err := canonicalMusicBrainzField(json.RawMessage(`[{"name":"Rock","count":1},{"name":"Pop","count":2}]`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := canonicalMusicBrainzField(json.RawMessage(`[{"count":2,"name":"Pop"},{"count":1,"name":"Rock"}]`))
	if err != nil {
		t.Fatal(err)
	}
	first, err = canonicalMusicBrainzUnorderedArray(first)
	if err != nil {
		t.Fatal(err)
	}
	second, err = canonicalMusicBrainzUnorderedArray(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("unordered fields differ: %s vs %s", first, second)
	}
}

func TestNormalizeMusicBrainzReleaseLookupAdmission(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantErr bool
	}{
		{name: "empty media", payload: `"media":[]`},
		{name: "empty medium", payload: `"media":[{"track-count":0}]`},
		{name: "missing media", payload: `"other":true`, wantErr: true},
		{name: "null media", payload: `"media":null`, wantErr: true},
		{name: "partial medium", payload: `"media":[{"track-count":1}]`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album",` + test.payload + `}`)
			graph, err := NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: raw}})
			if (err != nil) != test.wantErr {
				t.Fatalf("normalization error = %v, wantErr %v", err, test.wantErr)
			}
			if !test.wantErr {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
					t.Fatal(err)
				}
				if string(fields["normalized_tracks"]) != "[]" {
					t.Fatalf("empty medium not observed as empty: %s", graph.Entities[0].Fields)
				}
			}
		})
	}
	raw := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","media":[]}`)
	_, err := NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{
		ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Raw: raw,
	}})
	if err == nil {
		t.Fatal("lookup identity mismatch was accepted")
	}
}

func TestNormalizeMusicBrainzRecordingEvidenceIsDirectOnly(t *testing.T) {
	const trackArtistMBID = "00000000-0000-4000-8000-000000000010"
	recordingArtistCredit := json.RawMessage(`[{"name":"Recording Artist","joinphrase":"","artist":{"id":"` + artistMBID + `","name":"Recording Artist","sort-name":"Artist, Recording"}}]`)
	recordingRaw := json.RawMessage(`{"id":"` + recordingMBID + `","title":"Recording","length":10000,"releases":[],"artist-credit":` + string(recordingArtistCredit) + `,"unknown_recording":{"kept":true}}`)
	positionCredit := json.RawMessage(`[{"name":"Track Artist","joinphrase":" feat. ","artist":{"id":"` + trackArtistMBID + `","name":"Track Artist"}}]`)
	releaseRaw := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"` + trackMBID + `","number":"A-1","position":1,"title":"Track Title","length":9000,"artist-credit":` + string(positionCredit) + `,"recording":` + string(recordingRaw) + `}]}]}`)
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
				"releases":          `[]`,
			}
			if len(fields) != len(wantFields) {
				t.Fatalf("recording source fields = %s", entity.Fields)
			}
			for field, want := range wantFields {
				canonical, err := canonicalMusicBrainzField(json.RawMessage(want))
				if err != nil {
					t.Fatal(err)
				}
				want = string(canonical)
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
			if track.ID != musicbrainz.ReleaseTrackID(releaseMBID, trackMBID) ||
				track.RecordingID != recordingID || track.Medium != 0 || track.Position != 0 ||
				track.DisplayedNumber != "A-1" || track.RecordingProviderKey != recordingMBID ||
				track.LengthMS == nil || *track.LengthMS != 9000 || track.Title != "Track Title" {
				t.Fatalf("normalized track = %+v", track)
			}
			canonicalCredit, _ := canonicalMusicBrainzField(positionCredit)
			if track.ArtistCredit == nil || string(*track.ArtistCredit) != string(canonicalCredit) {
				t.Fatalf("track artist credit = %v, want %s", track.ArtistCredit, positionCredit)
			}
			canonicalRecording, _ := canonicalMusicBrainzField(recordingRaw)
			if string(track.TrackRecording) != string(canonicalRecording) {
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

func normalizedReleaseTracks(t *testing.T, graph persistence.ProviderGraph, releaseKey string) ([]persistence.ProviderNormalizedTrack, catalogdb.FieldEvidence) {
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
	return nil, catalogdb.FieldEvidence{}
}

func TestNormalizeMusicBrainzSearchAndRecordingLookupRemainPartial(t *testing.T) {
	search := musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"юность в стиле панк (baby punk version)","disambiguation":" baby punk version ","score":0,"release_extra":"unknown"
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
	const fullTitle = "юность в стиле панк (baby punk version)"
	if len(graph.Releases) != 1 || graph.Releases[0].ProviderKey != releaseMBID || graph.Releases[0].Title != fullTitle ||
		graph.Entities[0].Name != fullTitle || string(fields["disambiguation"]) != `" baby punk version "` {
		t.Fatalf("release title or source changed: %+v", graph)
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
	zero := uuid.Nil.String()
	for _, tc := range []struct {
		name      string
		normalize func(musicbrainz.SearchResult) (persistence.ProviderGraph, error)
		raw       string
	}{
		{"artist", NormalizeMusicBrainzArtistSearch, `{"id":"` + zero + `","name":"Artist"}`},
		{"release", NormalizeMusicBrainzReleaseSearch, `{"id":"` + zero + `","title":"Album"}`},
		{"browse", NormalizeMusicBrainzArtistReleaseBrowse, `{"id":"` + zero + `","title":"Album"}`},
		{"recording", NormalizeMusicBrainzRecordingSearch, `{"id":"` + zero + `","title":"Song"}`},
		{"release group", NormalizeMusicBrainzReleaseSearch, `{"id":"` + releaseMBID + `","title":"Album","release-group":{"id":"` + zero + `"}}`},
		{"nested release", NormalizeMusicBrainzRecordingSearch, `{"id":"` + recordingMBID + `","title":"Song","releases":[{"id":"` + zero + `","title":"Album"}]}`},
	} {
		result := musicbrainz.SearchResult{Items: []musicbrainz.Entity{{Raw: json.RawMessage(tc.raw)}}}
		if _, err := tc.normalize(result); err == nil {
			t.Fatalf("%s normalized a zero MBID", tc.name)
		}
	}

	for _, tc := range []struct {
		normalize func(musicbrainz.SearchResult) (persistence.ProviderGraph, error)
		label     string
	}{
		{NormalizeMusicBrainzArtistSearch, "name"},
		{NormalizeMusicBrainzReleaseSearch, "title"},
		{NormalizeMusicBrainzRecordingSearch, "title"},
	} {
		hit := func(label string) musicbrainz.Entity {
			return musicbrainz.Entity{Raw: json.RawMessage(`{"id":"` + releaseMBID + `","` + tc.label + `":"` + label + `"}`)}
		}
		for _, items := range [][]musicbrainz.Entity{{hit(" \ufeff")}, {hit("A"), hit("B")}} {
			if _, err := tc.normalize(musicbrainz.SearchResult{Items: items}); err == nil {
				t.Fatalf("accepted invalid search hits %s", items[0].Raw)
			}
		}
	}

	artists, err := NormalizeMusicBrainzArtistSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{
		ID: artistMBID, Name: "Artist", Raw: json.RawMessage(`{"id":"` + artistMBID + `","name":"Artist","disambiguation":"band","future":true,"genres":[{"name":"rock"}]}`),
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

	if _, present := artists.Entities[0].FieldEvidence["genres"]; present || strings.Contains(string(artists.Entities[0].Fields), `"genres"`) ||
		!strings.Contains(string(artists.Entities[0].RawSource), `"genres"`) {
		t.Fatalf("sparse genres must remain raw evidence only: %+v", artists.Entities[0])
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
	if releases.Releases[0].Title != "Album (remaster)" || releases.Entities[0].Name != "Album (remaster)" || string(fields["title"]) != `"Album"` {
		t.Fatalf("browse title projection = %+v", releases)
	}
	if fields["date"] == nil || fields["disambiguation"] == nil || fields["label-info"] == nil || fields["media"] != nil {
		t.Fatalf("browse fields did not remain sparse/preserved: %s", releases.Entities[0].Fields)
	}
}

func TestNormalizeMusicBrainzArtistLookupRetainsDirectFields(t *testing.T) {
	raw := json.RawMessage(`{"id":"` + artistMBID + `","name":"Artist","sort-name":"Artist, The","genres":[{"id":"66666666-6666-4666-8666-666666666666","name":"rock"}],"relations":[]}`)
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

func TestNormalizeRecordingSearchRepeatedReleaseCredits(t *testing.T) {
	firstCredits := `[{"name":"First","joinphrase":" & ","artist":{"id":"` + artistMBID + `","name":"First"}},{"name":"Second","artist":{"id":"` + trackMBID + `","name":"Second"}}]`
	shortCredits := `[{"name":"Other","artist":{"id":"` + trackMBID + `","name":"Other"}}]`
	release := func(suffix string) string {
		return `{"id":"` + releaseMBID + `","title":"Album"` + suffix + `}`
	}
	first := release(`,"artist-credit":` + firstCredits)
	for _, tc := range []struct {
		name        string
		first       string
		second      string
		wantRaw     string
		wantCredits string
		wantCount   int
	}{
		{"shorter", first, release(`,"artist-credit":` + shortCredits), first, firstCredits, 2},
		{"empty", first, release(`,"artist-credit":[]`), first, firstCredits, 2},
		{"missing", first, release(``), first, firstCredits, 2},
		{"null", first, release(`,"artist-credit":null`), first, firstCredits, 2},
		{"initially missing", release(``), first, first, firstCredits, 2},
		{"reference then card", `{"id":"` + releaseMBID + `"}`, first, first, firstCredits, 2},
		{"initially empty", release(`,"artist-credit":[]`), first, release(`,"artist-credit":[]`), `[]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hit := func(id, summary string) musicbrainz.Entity {
				return musicbrainz.Entity{Raw: json.RawMessage(`{"id":"` + id + `","title":"Song","releases":[` + summary + `]}`)}
			}
			graph, err := NormalizeMusicBrainzRecordingSearch(musicbrainz.SearchResult{Items: []musicbrainz.Entity{
				hit(recordingMBID, tc.first), hit(trackMBID, tc.second),
			}})
			if err != nil {
				t.Fatal(err)
			}
			if len(graph.Releases) != 1 || string(graph.Releases[0].RawSource) != tc.wantRaw {
				t.Fatalf("release raw source = %+v, want %s", graph.Releases, tc.wantRaw)
			}
			if len(graph.Entities) != 1 || string(graph.Entities[0].RawSource) != tc.wantRaw {
				t.Fatalf("entity raw source = %+v, want %s", graph.Entities, tc.wantRaw)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
				t.Fatal(err)
			}
			wantCredits, err := canonicalMusicBrainzField(json.RawMessage(tc.wantCredits))
			if err != nil {
				t.Fatal(err)
			}
			if string(fields["artist-credit"]) != string(wantCredits) || len(graph.Credits) != tc.wantCount {
				t.Fatalf("credit fields = %s, edges = %+v", fields["artist-credit"], graph.Credits)
			}
			if tc.wantCount == 2 {
				wantIDs := []string{artistMBID, trackMBID}
				wantNames := []string{"First", "Second"}
				wantJoins := []string{" & ", ""}
				for i, edge := range graph.Credits {
					wantID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+wantIDs[i]))
					if edge.Position != i || edge.ArtistID != wantID || edge.Name != wantNames[i] || edge.NameJoinPhrase != wantJoins[i] {
						t.Fatalf("credit edge %d = %+v", i, edge)
					}
				}
			}
			var normalized []struct {
				Position   int       `json:"position"`
				ArtistID   uuid.UUID `json:"artist_id"`
				JoinPhrase string    `json:"join_phrase"`
			}
			if err := json.Unmarshal(fields["normalized_artist_credits"], &normalized); err != nil {
				t.Fatal(err)
			}
			if len(normalized) != len(graph.Credits) {
				t.Fatalf("normalized = %+v, edges = %+v", normalized, graph.Credits)
			}
			for i, edge := range graph.Credits {
				if normalized[i].Position != edge.Position || normalized[i].ArtistID != edge.ArtistID || normalized[i].JoinPhrase != edge.NameJoinPhrase {
					t.Fatalf("normalized = %+v, edges = %+v", normalized, graph.Credits)
				}
			}
		})
	}
}

func TestNormalizeReleaseHigherAuthorityReplacesWholeCredits(t *testing.T) {
	var graph persistence.ProviderGraph
	first := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","artist-credit":[{"artist":{"id":"` + artistMBID + `","name":"First"}},{"artist":{"id":"` + trackMBID + `","name":"Second"}}]}`)
	second := json.RawMessage(`{"id":"` + releaseMBID + `","title":"Album","artist-credit":[]}`)
	for i, raw := range []json.RawMessage{first, second} {
		if err := normalizeRelease(raw, &graph, false, false, i+1); err != nil {
			t.Fatal(err)
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
		t.Fatal(err)
	}
	if len(graph.Credits) != 0 || string(fields["artist-credit"]) != "[]" ||
		string(fields["normalized_artist_credits"]) != "[]" || string(graph.Entities[0].RawSource) != string(second) ||
		string(graph.Releases[0].RawSource) != string(second) {
		t.Fatalf("higher authority empty list not applied: %+v fields=%s", graph, graph.Entities[0].Fields)
	}
}

func TestNormalizeReleaseTracksPreserveOmittedCollectionsAndHonorExplicitEmpty(t *testing.T) {
	lookup := musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: json.RawMessage(`{
		"id":"` + releaseMBID + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"` + trackMBID + `","number":"1","position":1,"title":"Song","recording":{"id":"` + recordingMBID + `","title":"Song"}}]}]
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
		"id":"` + releaseMBID + `","title":"Album","media":[{"track-count":4,"track-offset":0,"tracks":[
			{"id":"00000000-0000-4000-8000-000000000010","number":"1","position":1,"title":"Omitted","recording":{"id":"00000000-0000-4000-8000-000000000011","title":"Omitted"}},
			{"id":"00000000-0000-4000-8000-000000000012","number":"2","position":2,"title":"Null","length":null,"recording":{"id":"00000000-0000-4000-8000-000000000013","title":"Null"}},
			{"id":"00000000-0000-4000-8000-000000000014","number":"3","position":3,"title":"Zero","length":0,"recording":{"id":"00000000-0000-4000-8000-000000000015","title":"Zero"}},
			{"id":"00000000-0000-4000-8000-000000000016","number":"4","position":4,"title":"Positive","length":9000,"recording":{"id":"00000000-0000-4000-8000-000000000017","title":"Positive"}}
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
