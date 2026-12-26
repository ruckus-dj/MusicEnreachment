package service

import (
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPublicationLyricsLookupKeyBindsExactIntent(t *testing.T) {
	releaseID, positionID := uuid.New(), uuid.New()
	revision := uuid.New()
	canonical := sha256.Sum256([]byte("source"))
	selected := &persistence.FirstPublicationSource{
		AssociationID: uuid.New(),
		Selection:     persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: canonical},
	}
	current := &persistence.LibraryPublicationCurrent{
		Record:          persistence.TrackPublication{Generation: uuid.New()},
		SourceAuthority: &persistence.CurrentSourceAuthority{Status: "present", Revision: revision},
	}
	duration := 120.5
	selected.Input = persistence.PublicationAudioInput{
		LyricsMatch: lrclib.Metadata{Artist: "A; B", FallbackArtist: "A & B", Title: "Edited"},
		AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
			MetadataResultID: uuid.New(), WinningResultID: uuid.New(), DurationSeconds: &duration,
			Tags: map[string][]string{"ARTIST": {"Source"}, "TITLE": {"Original"}, "ALBUM": {"Original"}},
		},
	}
	lookup := publicationRepublishLyricsLookup(&selected.Input, true, "any")
	if !lookup.Enabled || lookup.Artist != "A; B" || lookup.FallbackArtist != "A & B" || lookup.Track != "Edited" ||
		lookup.Album != "" || lookup.DurationSeconds == nil || *lookup.DurationSeconds != duration {
		t.Fatalf("republish lookup = %+v", lookup)
	}
	first, err := publicationLyricsLookupKey(releaseID, positionID, current, selected, lookup)
	if err != nil || len(first) != 64 {
		t.Fatalf("lookup key = %q, %v", first, err)
	}
	again, err := publicationLyricsLookupKey(releaseID, positionID, current, selected, lookup)
	if err != nil || again != first {
		t.Fatalf("lookup key is not stable: %q vs %q, %v", first, again, err)
	}

	changed := lookup
	changed.Mode = "plain"
	if other, err := publicationLyricsLookupKey(releaseID, positionID, current, selected, changed); err != nil || other == first {
		t.Fatalf("lyrics mode did not change the key: %q, %v", other, err)
	}
	changed = lookup
	changed.Track = "Other"
	if other, err := publicationLyricsLookupKey(releaseID, positionID, current, selected, changed); err != nil || other == first {
		t.Fatalf("lookup field change did not change the key: %q, %v", other, err)
	}
	changed = lookup
	changed.DurationSeconds = func() *float64 { value := 120.6; return &value }()
	if other, err := publicationLyricsLookupKey(releaseID, positionID, current, selected, changed); err != nil || other == first {
		t.Fatalf("duration change did not change the key: %q, %v", other, err)
	}
	current.SourceAuthority.Revision = uuid.New()
	if other, err := publicationLyricsLookupKey(releaseID, positionID, current, selected, lookup); err != nil || other == first {
		t.Fatalf("source authority change did not change the key: %q, %v", other, err)
	}
}

func TestPublicationLyricsPendingErrorCarriesOperation(t *testing.T) {
	operationID := uuid.New()
	err := &PublicationLyricsPendingError{OperationID: operationID}
	if err.OperationID != operationID || err.Error() == "" {
		t.Fatalf("pending error = %#v", err)
	}
}
