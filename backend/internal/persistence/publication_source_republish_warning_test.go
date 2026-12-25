package persistence

import (
	"testing"

	"github.com/google/uuid"
)

func TestSourceRepublishProjectsFailedLyricsLookup(t *testing.T) {
	generation := uuid.New()
	input := &PublicationSourceRepublishInput{
		Lyrics: PublicationRepublishLyrics{State: "absent", Origin: "none", WarningCode: "lyrics_lookup_failed"},
	}
	if err := input.Lyrics.Validate(); err != nil {
		t.Fatal(err)
	}
	projection, err := sourceRepublishLyricsProjection(input, generation,
		PublicationLyricsOutcome{State: PublicationAssetAbsent}, PublicationSourceRepublishLyricsNotRequested)
	if err != nil || projection == nil || !validPublicationInitialLyricsProjection(*projection, generation) ||
		projection.ResolutionWarningCode != "lyrics_lookup_failed" || projection.Outcome != PublicationInitialLyricsNotRequested {
		t.Fatalf("failed lookup projection = %+v, %v", projection, err)
	}
}
