package persistence

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMusicBrainzPathCreditOverlayRetainsLocalIdentity(t *testing.T) {
	first, second := "11111111-2222-3333-4444-555555555555", "22222222-3333-4444-5555-666666666666"
	tokens := map[string]string{
		"ALBUM_ARTIST": "One & Two", "ALBUM_ARTIST_CREDIT_MBIDS": first + " " + second, "ALBUM_ARTIST_ID": "local-group",
	}
	credits := []FrozenArtistCredit{
		{ArtistProviderKey: first, Name: "Uno", JoinPhrase: " feat. "},
		{ArtistProviderKey: second, Name: "Dos"},
	}
	applyMusicBrainzPathArtistNames(tokens, "ALBUM", credits)
	if tokens["ALBUM_ARTIST"] != "Uno feat. Dos" || tokens["ALBUM_ARTIST_ID"] != "local-group" {
		t.Fatalf("provider changed the directory identity or failed to project full credit: %#v", tokens)
	}
	credits[0], credits[1] = credits[1], credits[0]
	applyMusicBrainzPathArtistNames(tokens, "ALBUM", credits)
	if tokens["ALBUM_ARTIST"] != "Uno feat. Dos" {
		t.Fatalf("provider reordered the local credit identities: %#v", tokens)
	}
}

func TestBuildMusicBrainzPublicationPathTokens(t *testing.T) {
	const artist = "44444444-4444-4444-8444-444444444444"
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"title":"New album","disambiguation":"edition","date":"2001-02-03","release-group":{"primary-type":"Album","secondary-types":["Live"]},"artist-credit":[{"name":"New artist","artist":{"id":"` + artist + `"}}],"normalized_tracks":[{"medium":1,"position":2,"recording_provider_key":"recording-key","title":"New track"}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{
		"title": {}, "disambiguation": {}, "date": {}, "release-group": {}, "artist-credit": {}, "normalized_tracks": {},
	}
	context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 1, 2, "recording-key"
	base := map[string]string{
		"ALBUM_NAME": "Old", "TRACK_NAME": "Old track", "ALBUM_YEAR": "1999",
		"ALBUM_PRIMARY_TYPE": "Single", "ALBUM_TYPE": "Single",
		"ALBUM_PRIMARY_ARTIST": "Old artist", "ALBUM_PRIMARY_ARTIST_MBID": artist,
		"ALBUM_ID": "local album", "DISC_NUMBER": "2", "TRACK_NUMBER": "03", "EXT": "flac",
	}
	original := make(map[string]string, len(base))
	for key, value := range base {
		original[key] = value
	}
	got := BuildMusicBrainzPublicationPathTokens(&context, base, nil)
	for key, want := range map[string]string{
		"ALBUM_NAME": "New album (edition)", "TRACK_NAME": "New track", "ALBUM_YEAR": "2001",
		"ALBUM_PRIMARY_TYPE": "Album", "ALBUM_SECONDARY_TYPES": "Live", "ALBUM_TYPE": "Album - Live",
		"ALBUM_PRIMARY_ARTIST": "New artist", "ALBUM_ID": "local album", "DISC_NUMBER": "2", "TRACK_NUMBER": "03", "EXT": "flac",
	} {
		if got[key] != want {
			t.Errorf("%s = %q, want %q", key, got[key], want)
		}
	}
	if !reflect.DeepEqual(base, original) {
		t.Fatal("baseline was mutated")
	}
	protected := BuildMusicBrainzPublicationPathTokens(&context, base, []string{"ALBUM", "TITLE", "RELEASEDATE", "RELEASETYPE", "RELEASETYPES", "ALBUMARTIST"})
	if !reflect.DeepEqual(protected, base) {
		t.Fatalf("protected projection = %#v, want %#v", protected, base)
	}
}

func TestMusicBrainzPathProjectionRequiresEvidenceAndExactArtist(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"title":"Unproven","date":"invalid","artist-credit":[{"name":"Wrong","artist":{"id":"44444444-4444-4444-8444-444444444444"}}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"date": {}, "artist-credit": {}}
	base := map[string]string{"ALBUM_NAME": "Local", "ALBUM_YEAR": "1990", "ALBUM_PRIMARY_ARTIST": "Local artist", "ALBUM_PRIMARY_ARTIST_MBID": "55555555-5555-4555-8555-555555555555"}
	if got := BuildMusicBrainzPublicationPathTokens(&context, base, nil); !reflect.DeepEqual(got, base) {
		t.Fatalf("projection = %#v, want unchanged %#v", got, base)
	}
	if got := BuildMusicBrainzPublicationPathTokens(nil, base, nil); !reflect.DeepEqual(got, base) {
		t.Fatalf("nil context projection = %#v", got)
	}
}

func TestMusicBrainzPathProjectionTrackArtistUsesBoundDirectCredit(t *testing.T) {
	const artist = "44444444-4444-4444-8444-444444444444"
	context := publicationTagProjectionFixture()
	context.Position.RecordingProviderKey = "recording-key"
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: "recording-key",
		Fields:        json.RawMessage(`{"artist-credit":[{"name":"Track credit","artist":{"id":"` + artist + `"}}]}`),
		FieldEvidence: json.RawMessage(`{"artist-credit":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}
	base := map[string]string{"TRACK_PRIMARY_ARTIST": "Old", "TRACK_PRIMARY_ARTIST_MBID": artist}
	if got := BuildMusicBrainzPublicationPathTokens(&context, base, nil)["TRACK_PRIMARY_ARTIST"]; got != "Track credit" {
		t.Fatalf("track artist = %q", got)
	}
	if got := BuildMusicBrainzPublicationPathTokens(&context, base, []string{"ARTIST"})["TRACK_PRIMARY_ARTIST"]; got != "Old" {
		t.Fatalf("protected track artist = %q", got)
	}
}
