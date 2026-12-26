package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func canonicalShortlistEntity(kind, id, fields string) persistence.MatchingCanonicalEntity {
	var entity persistence.MatchingCanonicalEntity
	entity.Ref.Kind = kind
	entity.Ref.MBID = id
	entity.Ref.ContentRevision = 1
	entity.Name = "conflicting browse name"
	entity.Fields = json.RawMessage(fields)
	return entity
}

func TestMatchingCanonicalReleaseHeaders(t *testing.T) {
	id := "00000000-0000-0000-0000-000000000001"
	entity := canonicalShortlistEntity("release", id, `{
		"title":"Direct title","date":"2001","disambiguation":"edition",
		"artist-credit":[{"name":"First","joinphrase":" & "},{"name":"Second"}],
		"label-info":[{"catalog-number":"CAT-1"}],
		"track-count":"misleading","normalized_tracks":[{},{}]}`)
	headers, err := mbcatalog.CanonicalHeaders([]persistence.MatchingCanonicalEntity{entity})
	if err != nil {
		t.Fatal(err)
	}
	header := headers[0]
	if header.ID != id || header.Title != "Direct title (edition)" || header.Date != "2001" ||
		header.Disambiguation != "edition" || header.ArtistCredit != "First & Second" ||
		len(header.ArtistCredits) != 2 || header.ArtistCredits[1] != "Second" ||
		len(header.CatalogNumbers) != 1 || header.CatalogNumbers[0] != "CAT-1" ||
		header.PositionCount == nil || *header.PositionCount != 2 {
		t.Fatalf("unexpected header: %+v", header)
	}
	for _, tc := range []struct {
		name   string
		fields string
		known  bool
	}{
		{name: "absent", fields: `{"title":"Title","track-count":99}`},
		{name: "explicit empty", fields: `{"title":"Title","normalized_tracks":[]}`, known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers, err := mbcatalog.CanonicalHeaders([]persistence.MatchingCanonicalEntity{
				canonicalShortlistEntity("release", id, tc.fields),
			})
			if err != nil {
				t.Fatal(err)
			}
			if (headers[0].PositionCount != nil) != tc.known {
				t.Fatalf("count = %v, known = %v", headers[0].PositionCount, tc.known)
			}
			if tc.known && *headers[0].PositionCount != 0 {
				t.Fatalf("count = %d, want zero", *headers[0].PositionCount)
			}
		})
	}
	for _, fields := range []string{`null`, `{}`, `{"title":42}`, `{"title":"X","normalized_tracks":null}`, `{"title":"X","normalized_tracks":[null]}`} {
		t.Run("invalid "+fields, func(t *testing.T) {
			_, err := mbcatalog.CanonicalHeaders([]persistence.MatchingCanonicalEntity{
				canonicalShortlistEntity("release", id, fields),
			})
			if err == nil {
				t.Fatal("expected invalid card error")
			}
		})
	}
	for _, mutate := range []func(*persistence.MatchingCanonicalEntity){
		func(e *persistence.MatchingCanonicalEntity) { e.Ref.Kind = "artist" },
		func(e *persistence.MatchingCanonicalEntity) { e.Ref.MBID = "bad" },
		func(e *persistence.MatchingCanonicalEntity) { e.Ref.ContentRevision = 0 },
	} {
		invalid := entity
		mutate(&invalid)
		if _, err := mbcatalog.CanonicalHeaders([]persistence.MatchingCanonicalEntity{invalid}); err == nil {
			t.Fatalf("expected invalid reference error for %+v", invalid.Ref)
		}
	}
}

func TestShortlistDistinguishesReleaseEditions(t *testing.T) {
	const special = "00000000-0000-0000-0000-000000000001"
	const plain = "00000000-0000-0000-0000-000000000002"
	headers, err := mbcatalog.CanonicalHeaders([]persistence.MatchingCanonicalEntity{
		canonicalShortlistEntity("release", special, `{"title":"юность в стиле панк","disambiguation":" baby punk version "}`),
		canonicalShortlistEntity("release", plain, `{"title":"юность в стиле панк","disambiguation":" ","release-group":{"disambiguation":"other"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	for album, want := range map[string]string{"юность в стиле панк": plain, "юность в стиле панк (baby punk version)": special} {
		captured := []domain.CatalogMember{{MemberID: domain.MediaVariantID{1}, Tags: json.RawMessage(fmt.Sprintf(`{"ALBUM":[%q]}`, album))}}
		got, err := catalog.RankMatchingReleaseShortlist(captured, headers)
		if err != nil || len(got) != 2 || got[0] != want {
			t.Fatalf("%s: %v, %v", album, got, err)
		}
	}
}

func TestMatchingCanonicalArtistName(t *testing.T) {
	id := "00000000-0000-0000-0000-000000000001"
	entity := canonicalShortlistEntity("artist", id, `{"name":"Direct artist"}`)
	name, err := mbcatalog.ArtistName(entity)
	if err != nil || name != "Direct artist" {
		t.Fatalf("name = %q, err = %v", name, err)
	}
	for _, fields := range []string{`{}`, `{"name":""}`, `{"name":null}`, `{"name":42}`} {
		t.Run(fields, func(t *testing.T) {
			_, err := mbcatalog.ArtistName(canonicalShortlistEntity("artist", id, fields))
			if err == nil {
				t.Fatal("expected invalid card error")
			}
		})
	}
}

func TestMatchingCanonicalShortlistUsesFullSetAndCount(t *testing.T) {
	var browse persistence.ArtistDiscographySnapshot
	entities := make([]persistence.MatchingCanonicalEntity, 0, 11)
	for i := 1; i <= 11; i++ {
		count := 2
		tracks := `[{},{}]`
		if i == 11 {
			count = 1
			tracks = `[{}]`
		}
		entities = append(entities, canonicalShortlistEntity("release",
			fmt.Sprintf("00000000-0000-0000-0000-%012d", i),
			fmt.Sprintf(`{"title":"Album","normalized_tracks":%s}`, tracks)))
		id := entities[i-1].Ref.MBID
		browse.ReleaseKeys = append(browse.ReleaseKeys, id)
		browse.ReleaseHints = append(browse.ReleaseHints, persistence.ArtistDiscographyReleaseHint{ReleaseID: id, Title: "Album", TrackCount: &count})
	}
	headers, err := mbcatalog.CanonicalHeaders(entities)
	if err != nil {
		t.Fatal(err)
	}
	captured := []persistence.MatchingAcquisitionCapturedMember{{
		MemberID: domain.MediaVariantID{10}, Tags: json.RawMessage(`{"ALBUM":["Album"]}`),
	}}
	ranked, err := catalog.RankMatchingReleaseShortlist(captured, headers)
	if err != nil {
		t.Fatal(err)
	}
	want := entities[10].Ref.MBID
	if len(ranked) != 10 || ranked[0] != want {
		t.Fatalf("shortlist = %v, want first %s and 10 total", ranked, want)
	}
	expected := []string{want}
	for _, entity := range entities[:9] {
		expected = append(expected, entity.Ref.MBID)
	}
	if !slices.Equal(ranked, expected) {
		t.Fatalf("shortlist = %v, want %v", ranked, expected)
	}
	browseHeaders, err := mbcatalog.DiscographyHeaders(&browse)
	if err != nil {
		t.Fatal(err)
	}
	fromBrowse, err := catalog.RankMatchingReleaseShortlist(captured, browseHeaders)
	if err != nil || !slices.Equal(fromBrowse, expected) {
		t.Fatalf("discography shortlist = %v, err = %v, want %v", fromBrowse, err, expected)
	}
	slices.Reverse(headers)
	reversed, err := catalog.RankMatchingReleaseShortlist(captured, headers)
	if err != nil || !slices.Equal(reversed, expected) {
		t.Fatalf("reversed shortlist = %v, err = %v, want %v", reversed, err, expected)
	}
}
