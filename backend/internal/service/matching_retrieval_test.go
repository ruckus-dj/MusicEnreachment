package service

import (
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingArtistFitUsesFullValuesAndExcludesMissing(t *testing.T) {
	captured := []persistence.MatchingAcquisitionCapturedMember{
		matchingRetrievalMember(`{"ALBUMARTIST":["Alpha","Beta"]}`),
		matchingRetrievalMember(`{"ALBUMARTIST":["Various Artists"]}`),
	}
	fit, available, err := persistence.MatchingCapturedArtistFit(captured, "Alpha Beta")
	if err != nil || !available || fit < 0.7 {
		t.Fatalf("full artist fit = %v, available=%v, err=%v", fit, available, err)
	}
	fit, available, err = persistence.MatchingCapturedArtistFit(captured, "Alpha")
	if err != nil || !available || fit >= 1 {
		t.Fatalf("artist fit must not maximize individual values: %v, available=%v, err=%v", fit, available, err)
	}
	if _, available, err := persistence.MatchingCapturedArtistFit(captured, "Various Artists"); err != nil || available {
		t.Fatalf("compilation credit should be unavailable, err=%v", err)
	}
	member := matchingRetrievalMember(`{"ARTIST":["Unrelated"]}`)
	member.TagEncoding = json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[
		{"key":"ARTIST","index":0,"original":"Unrelated","replacement":"Alpha Beta"}
	]}}`)
	fallback, available, err := persistence.MatchingCapturedArtistFit([]persistence.MatchingAcquisitionCapturedMember{member}, "Alpha Beta")
	if err != nil || !available || fallback != 1 {
		t.Fatalf("ARTIST fallback fit = %v, available=%v, err=%v", fallback, available, err)
	}
	if _, available, err := persistence.MatchingCapturedArtistFit([]persistence.MatchingAcquisitionCapturedMember{
		matchingRetrievalMember(`{"TITLE":["No artist"]}`),
	}, "Alpha"); err != nil || available {
		t.Fatalf("missing artist evidence should be unavailable, err=%v", err)
	}
}

func matchingRetrievalMember(tags string) persistence.MatchingAcquisitionCapturedMember {
	return persistence.MatchingAcquisitionCapturedMember{MemberID: sha256.Sum256([]byte(tags)), Tags: json.RawMessage(tags)}
}
