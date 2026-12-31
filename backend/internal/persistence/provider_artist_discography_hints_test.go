package persistence

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestDecodeArtistDiscographyReleaseHint(t *testing.T) {
	raw := json.RawMessage(`{
		"id":"  550E8400-E29B-41D4-A716-446655440000  ",
		"title":"Title","disambiguation":"Edition","date":"2001-02",
		"track-count":0,
		"artist-credit":[{"name":"First","joinphrase":" & "},{"name":"","joinphrase":"+"},{"name":"Second"}],
		"label-info":[{"catalog-number":""},{"catalog-number":"ABC"}],
		"media":[{"track-count":12}]
	}`)
	got, err := decodeArtistDiscographyReleaseHint(raw)
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	want := ArtistDiscographyReleaseHint{
		ReleaseID: "550e8400-e29b-41d4-a716-446655440000", Title: "Title",
		Disambiguation: "Edition", Date: "2001-02", TrackCount: &zero,
		ArtistCredit: "First & +Second", ArtistCredits: []string{"First", "Second"},
		CatalogNumbers: []string{"", "ABC"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	const wantJSON = `{"release_id":"550e8400-e29b-41d4-a716-446655440000","title":"Title","disambiguation":"Edition","date":"2001-02","track_count":0,"artist_credit":"First \u0026 +Second","artist_credits":["First","Second"],"catalog_numbers":["","ABC"]}`
	if string(encoded) != wantJSON {
		t.Fatalf("got JSON %s, want %s", encoded, wantJSON)
	}
}

func TestDecodeArtistDiscographyReleaseHintMissingAndInvalid(t *testing.T) {
	got, err := decodeArtistDiscographyReleaseHint(json.RawMessage(`{"id":"550e8400-e29b-41d4-a716-446655440000","media":[{"track-count":12}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.TrackCount != nil || got.ArtistCredits == nil || got.CatalogNumbers == nil {
		t.Fatalf("unexpected missing field projection: %#v", got)
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "negative count", raw: `{"id":"550e8400-e29b-41d4-a716-446655440000","track-count":-1}`},
		{name: "zero id", raw: `{"id":"00000000-0000-0000-0000-000000000000"}`},
		{name: "invalid id", raw: `{"id":"invalid"}`},
		{name: "invalid json", raw: `{`},
		{name: "invalid count type", raw: `{"id":"550e8400-e29b-41d4-a716-446655440000","track-count":"2"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeArtistDiscographyReleaseHint(json.RawMessage(tc.raw)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
