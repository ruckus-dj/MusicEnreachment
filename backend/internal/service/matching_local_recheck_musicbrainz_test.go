package service

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func TestMatchingDiscographyHeadersPreservesBrowseRankingEvidence(t *testing.T) {
	const id = "12345678-1234-1234-1234-123456789abc"
	count := 12
	raw := []byte(`{"id":"12345678-1234-1234-1234-123456789abc","title":"Album","disambiguation":"Deluxe","date":"2001-02-03","track-count":12,"artist-credit":[{"name":"First","joinphrase":" & "},{"name":"Second"}],"label-info":[{"catalog-number":"ABC"},{"catalog-number":""}]}`)
	var release mbcatalog.ReleaseHeader
	if err := json.Unmarshal(raw, &release); err != nil {
		t.Fatal(err)
	}
	want, err := release.ShortlistHeader()
	if err != nil {
		t.Fatal(err)
	}
	catalog := &persistence.ArtistDiscographySnapshot{
		ReleaseKeys: []string{id},
		ReleaseHints: []persistence.ArtistDiscographyReleaseHint{{
			ReleaseID: id, Title: "Album", Disambiguation: "Deluxe", Date: "2001-02-03",
			TrackCount: &count, ArtistCredit: "First & Second", ArtistCredits: []string{"First", "Second"},
			CatalogNumbers: []string{"ABC", ""},
		}},
	}
	got, err := mbcatalog.DiscographyHeaders(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []MatchingReleaseHeader{want}) {
		t.Fatalf("headers = %#v, want %#v", got, want)
	}
}

func TestMatchingDiscographyHeadersRankPerFolder(t *testing.T) {
	first := "12345678-1234-1234-1234-123456789abc"
	second := "12345678-1234-1234-1234-123456789abd"
	headers, err := mbcatalog.DiscographyHeaders(&persistence.ArtistDiscographySnapshot{
		ReleaseKeys: []string{first, second},
		ReleaseHints: []persistence.ArtistDiscographyReleaseHint{
			{ReleaseID: first, Title: "First Album"},
			{ReleaseID: second, Title: "Second Album"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		album string
		want  string
	}{{"First Album", first}, {"Second Album", second}} {
		t.Run(tt.album, func(t *testing.T) {
			tags, err := json.Marshal(map[string][]string{"ALBUM": {tt.album}})
			if err != nil {
				t.Fatal(err)
			}
			members := []persistence.MatchingAcquisitionCapturedMember{{MemberID: domain.MediaVariantID{10}, Tags: tags}}
			ranked, err := catalog.RankMatchingReleaseShortlist(members, headers)
			if err != nil {
				t.Fatal(err)
			}
			if len(ranked) != 2 || ranked[0] != tt.want {
				t.Fatalf("shortlist = %v, want first %s", ranked, tt.want)
			}
		})
	}
}

func TestMatchingDiscographyHeadersRejectsIncompleteMembership(t *testing.T) {
	const id = "12345678-1234-1234-1234-123456789abc"
	negative := -1
	tests := []struct {
		name  string
		keys  []string
		hints []persistence.ArtistDiscographyReleaseHint
	}{
		{name: "missing hint", keys: []string{id}},
		{name: "extra hint", hints: []persistence.ArtistDiscographyReleaseHint{{ReleaseID: id}}},
		{name: "duplicate hint", keys: []string{id, id}, hints: []persistence.ArtistDiscographyReleaseHint{{ReleaseID: id}, {ReleaseID: id}}},
		{name: "zero identity", keys: []string{"00000000-0000-0000-0000-000000000000"}, hints: []persistence.ArtistDiscographyReleaseHint{{ReleaseID: "00000000-0000-0000-0000-000000000000"}}},
		{name: "invalid identity", keys: []string{"invalid"}, hints: []persistence.ArtistDiscographyReleaseHint{{ReleaseID: "invalid"}}},
		{name: "negative count", keys: []string{id}, hints: []persistence.ArtistDiscographyReleaseHint{{ReleaseID: id, TrackCount: &negative}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := mbcatalog.DiscographyHeaders(&persistence.ArtistDiscographySnapshot{ReleaseKeys: tt.keys, ReleaseHints: tt.hints})
			if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
				t.Fatalf("error = %v, want incomplete", err)
			}
		})
	}
}

const missingRecordingKey = `recording-search:0:10:isrc:"USABC1234568"`

func TestMusicBrainzRecoveryRequiresExactISRCReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, tags string
		partial    bool
	}{
		{"changed local lookup key", `{"ARTIST":["Unknown Artist"],"TITLE":["Direct Song"],"ISRC":["USABC1234567"]}`, false},
		{"missing search after partial local hit", `{"ARTIST":["Unknown Artist"],"TITLE":["Direct Song"],"ISRC":["USABC1234567","USABC1234568"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			members := []persistence.MatchingAcquisitionCapturedMember{{Tags: []byte(tc.tags)}}
			tags, err := persistence.MatchingCapturedTagSets(members)
			if err != nil {
				t.Fatal(err)
			}
			stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, tags)
			if len(stages) != 1 || stages[0].Kind != "isrc" {
				t.Fatalf("recovery stages: %+v", stages)
			}
			stage := stages[0].Key
			receipts := []policy.RecoveryReceipt{
				{Stage: "initial", Key: mbcatalog.SearchKey("artist", 0, 1, policy.PlanArtistQuery(tags))},
				{Stage: stage, Key: "local-isrc:" + stage, Count: 1},
			}
			if tc.partial {
				receipts[1].MissingISRC = []string{"USABC1234568"}
				receipts = append(receipts, policy.RecoveryReceipt{Stage: stage, Key: missingRecordingKey})
			}
			recovery := &mbcatalog.Recovery{Version: policy.RecoveryPlanVersion, Receipts: receipts}
			if err := mbcatalog.ValidateRecoveryTarget(members, recovery); err != nil {
				t.Fatalf("valid receipts: %v", err)
			}
			if tc.partial {
				recovery.Receipts = receipts[:2]
			} else {
				receipts[1].Key += " changed"
			}
			if err := mbcatalog.ValidateRecoveryTarget(members, recovery); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
				t.Fatalf("invalid receipts: got %v, want incomplete", err)
			}
		})
	}
}
