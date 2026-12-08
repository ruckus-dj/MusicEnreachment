package service

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingArtistFitUsesFullValuesAndExcludesMissing(t *testing.T) {
	captured := []persistence.MatchingAcquisitionCapturedMember{
		matchingRetrievalMember(`{"ALBUMARTIST":["Alpha","Beta"]}`),
		matchingRetrievalMember(`{"TITLE":["No artist"]}`),
	}
	fit, available, err := MatchingArtistFit(captured, "Alpha Beta")
	if err != nil || !available || fit < 0.7 {
		t.Fatalf("full artist fit = %v, available=%v, err=%v", fit, available, err)
	}
	fit, available, err = MatchingArtistFit(captured, "Alpha")
	if err != nil || !available || fit >= 1 {
		t.Fatalf("artist fit must not maximize individual values: %v, available=%v, err=%v", fit, available, err)
	}
	fallback, available, err := MatchingArtistFit([]persistence.MatchingAcquisitionCapturedMember{
		matchingRetrievalMember(`{"ARTIST":["Alpha Beta"]}`),
	}, "Alpha Beta")
	if err != nil || !available || fallback != 1 {
		t.Fatalf("ARTIST fallback fit = %v, available=%v, err=%v", fallback, available, err)
	}
	if _, available, err := MatchingArtistFit([]persistence.MatchingAcquisitionCapturedMember{
		matchingRetrievalMember(`{"TITLE":["No artist"]}`),
	}, "Alpha"); err != nil || available {
		t.Fatalf("missing artist evidence should be unavailable, err=%v", err)
	}
}

func matchingRetrievalMember(tags string) persistence.MatchingAcquisitionCapturedMember {
	return persistence.MatchingAcquisitionCapturedMember{MemberID: uuid.New(), Tags: json.RawMessage(tags)}
}
