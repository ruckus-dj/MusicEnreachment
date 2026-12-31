package musicbrainz_test

import (
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

func TestValidateLookupPayload(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const other = "22222222-2222-4222-8222-222222222222"
	const track = `{"id":"` + id + `","title":"Track","number":"1","position":1,"recording":{"id":"` + other + `","title":"Recording"}}`
	tests := []struct {
		name, kind, expected, body string
		valid                      bool
	}{
		{"artist", "artist", id, `{"id":"` + id + `","name":"Artist","sort-name":"Artist"}`, true},
		{"recording", "recording", id, `{"id":"` + id + `","title":"Track","releases":[]}`, true},
		{"release empty", "release", id, `{"id":"` + id + `","title":"Album","media":[]}`, true},
		{"release no main tracks", "release", "", `{"id":"` + id + `","title":"Album","media":[{"track-count":0}]}`, true},
		{"release full", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[` + track + `]}]}`, true},
		{"duplicate pregap and data", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[` + track + `],"pregap":` + track + `,"data-tracks":[` + track + `]}]}`, false},
		{"data only", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":0,"data-tracks":[` + track + `]}]}`, true},
		{"different id", "artist", other, `{"id":"` + id + `","name":"Artist","sort-name":"Artist"}`, false},
		{"zero id", "artist", "", `{"id":"00000000-0000-0000-0000-000000000000","name":"Artist","sort-name":"Artist"}`, false},
		{"missing id", "artist", "", `{"name":"Artist","sort-name":"Artist"}`, false},
		{"unknown kind", "work", "", `{"id":"` + id + `","title":"Album"}`, false},
		{"wrong kind release", "release", id, `{"id":"` + id + `","title":"Track","releases":[]}`, false},
		{"wrong kind recording", "recording", id, `{"id":"` + id + `","title":"Album","media":[]}`, false},
		{"wrong kind artist", "artist", id, `{"id":"` + id + `","name":"Artist"}`, false},
		{"error", "artist", id, `{"id":"` + id + `","name":"Artist","sort-name":"Artist","error":"oops"}`, false},
		{"null", "release", id, `null`, false},
		{"missing media", "release", id, `{"id":"` + id + `","title":"Album"}`, false},
		{"null media", "release", id, `{"id":"` + id + `","title":"Album","media":null}`, false},
		{"null count", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":null}]}`, false},
		{"positive count without tracks", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":1}]}`, false},
		{"partial count", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":2,"track-offset":0,"tracks":[` + track + `]}]}`, false},
		{"partial offset", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":1,"track-offset":1,"tracks":[` + track + `]}]}`, false},
		{"missing offset", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":1,"tracks":[` + track + `]}]}`, false},
		{"empty explicit tracks", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":0,"tracks":[],"track-offset":0}]}`, true},
		{"partial track", "release", id, `{"id":"` + id + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[{"title":"Track"}]}]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := musicbrainz.ValidateLookupPayload(tt.kind, tt.expected, json.RawMessage(tt.body))
			if (err == nil) != tt.valid {
				t.Fatalf("validation error = %v, valid = %t", err, tt.valid)
			}
		})
	}
}

func TestValidateLookupTrackUniquenessAndEmptyMedia(t *testing.T) {
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const other = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const third = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	track := func(id, position string) string {
		return `{"id":"` + id + `","title":"Track","number":"1","position":` + position +
			`,"recording":{"id":"` + other + `","title":"Recording"}}`
	}
	medium := func(tracks string) string {
		return `{"track-count":2,"track-offset":0,"tracks":[` + tracks + `]}`
	}
	tests := []struct {
		name, media string
		valid       bool
	}{
		{"noncontiguous", medium(track(id, "1") + `,` + track(third, "3")), true},
		{"zero track", medium(track("00000000-0000-0000-0000-000000000000", "1") + `,` + track(third, "2")), false},
		{"zero recording", `{"track-count":1,"track-offset":0,"tracks":[{"id":"` + id + `","title":"Track","number":"1","position":1,"recording":{"id":"00000000-0000-0000-0000-000000000000","title":"Song"}}]}`, false},
		{"same position", medium(track(id, "1") + `,` + track(third, "1")), false},
		{"same id case insensitive", medium(track(id, "1") + `,` + track("AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", "2")), false},
		{"same id different medium", `{"track-count":1,"track-offset":0,"tracks":[` + track(id, "1") + `]},{"track-count":1,"track-offset":0,"tracks":[` + track(id, "1") + `]}`, false},
		{"same position different medium", `{"track-count":1,"track-offset":0,"tracks":[` + track(id, "1") + `]},{"track-count":1,"track-offset":0,"tracks":[` + track(third, "1") + `]}`, true},
		{"pregap and data", `{"track-count":1,"track-offset":0,"tracks":[` + track(id, "1") + `],"pregap":` + track(third, "0") + `,"data-tracks":[` + track(other, "3") + `]}`, true},
		{"data position collision", `{"track-count":1,"track-offset":0,"tracks":[` + track(id, "1") + `],"data-tracks":[` + track(third, "1") + `]}`, false},
		{"zero empty only", `{"track-count":0,"tracks":[]}`, true},
		{"zero offset only", `{"track-count":0,"track-offset":0}`, true},
		{"zero null tracks", `{"track-count":0,"tracks":null}`, false},
		{"zero null offset", `{"track-count":0,"track-offset":null}`, false},
		{"zero positive offset", `{"track-count":0,"track-offset":1}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"id":"` + id + `","title":"Album","media":[` + tt.media + `]}`
			err := musicbrainz.ValidateLookupPayload("release", id, json.RawMessage(body))
			if (err == nil) != tt.valid {
				t.Fatalf("validation error = %v, valid = %t", err, tt.valid)
			}
		})
	}
}

func TestValidateLookupArtistCredits(t *testing.T) {
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const valid = `[{"artist":{"id":"` + id + `","name":"Artist"}}]`
	tests := []struct {
		name, credit string
		valid        bool
	}{
		{"empty", `[]`, true},
		{"valid artist name", valid, true},
		{"valid credited name", `[{"name":"Credited","artist":{"id":"` + id + `"}}]`, true},
		{"empty credited name falls back", `[{"name":"","artist":{"id":"` + id + `","name":"Artist"}}]`, true},
		{"valid joinphrase", `[{"joinphrase":" & ","artist":{"id":"` + id + `","name":"Artist"}}]`, true},
		{"empty joinphrase", `[{"joinphrase":"","artist":{"id":"` + id + `","name":"Artist"}}]`, true},
		{"null", `null`, false},
		{"incomplete", `[{}]`, false},
		{"null entry", `[null]`, false},
		{"zero id", `[{"artist":{"id":"00000000-0000-0000-0000-000000000000","name":"Artist"}}]`, false},
		{"missing id", `[{"artist":{"name":"Artist"}}]`, false},
		{"missing name", `[{"artist":{"id":"` + id + `"}}]`, false},
		{"blank name", `[{"name":" ","artist":{"id":"` + id + `","name":" "}}]`, false},
		{"blank credited name overrides artist name", `[{"name":" ","artist":{"id":"` + id + `","name":"Artist"}}]`, false},
		{"null credited name", `[{"name":null,"artist":{"id":"` + id + `","name":"Artist"}}]`, false},
		{"numeric credited name", `[{"name":123,"artist":{"id":"` + id + `","name":"Artist"}}]`, false},
		{"object credited name", `[{"name":{},"artist":{"id":"` + id + `","name":"Artist"}}]`, false},
		{"null artist name", `[{"name":"Credited","artist":{"id":"` + id + `","name":null}}]`, false},
		{"boolean artist name", `[{"name":"Credited","artist":{"id":"` + id + `","name":true}}]`, false},
		{"array artist name", `[{"name":"Credited","artist":{"id":"` + id + `","name":[]}}]`, false},
		{"null joinphrase", `[{"joinphrase":null,"artist":{"id":"` + id + `","name":"Artist"}}]`, false},
		{"numeric joinphrase", `[{"joinphrase":1,"artist":{"id":"` + id + `","name":"Artist"}}]`, false},
		{"object joinphrase", `[{"joinphrase":{},"artist":{"id":"` + id + `","name":"Artist"}}]`, false},
	}
	for _, tt := range tests {
		for _, scope := range []string{"release", "recording", "track", "nested recording"} {
			t.Run(tt.name+"/"+scope, func(t *testing.T) {
				credit := `,"artist-credit":` + tt.credit
				recCredit, trackCredit, topCredit := "", "", ""
				switch scope {
				case "track":
					trackCredit = credit
				case "nested recording":
					recCredit = credit
				default:
					topCredit = credit
				}
				body := `{"id":"` + id + `","title":"Album"` + topCredit
				kind := "release"
				if scope == "recording" {
					kind = "recording"
					body += `,"releases":[]}`
				} else {
					body += `,"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"` + id +
						`","title":"Track","number":"1","position":1` + trackCredit +
						`,"recording":{"id":"` + id + `","title":"Recording"` + recCredit + `}}]}]}`
				}
				err := musicbrainz.ValidateLookupPayload(kind, id, json.RawMessage(body))
				if (err == nil) != tt.valid {
					t.Fatalf("validation error = %v, valid = %t", err, tt.valid)
				}
			})
		}
	}
}
