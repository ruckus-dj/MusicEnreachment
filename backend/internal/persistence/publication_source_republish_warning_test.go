package persistence

import (
	"testing"

	"github.com/google/uuid"
)

func TestSourceRepublishProjectsLyricsLookupEvidence(t *testing.T) {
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
		projection.LookupKey != "" || projection.ResolutionWarningCode != "lyrics_lookup_failed" || projection.Outcome != PublicationInitialLyricsNotRequested {
		t.Fatalf("failed lookup projection = %+v, %v", projection, err)
	}
	key := testAssetDigest("query")
	projection.LookupKey = key
	if validPublicationInitialLyricsProjection(*projection, generation) {
		t.Fatal("failure claimed a definitive lookup")
	}
	input.Lyrics.WarningCode, input.Lyrics.LookupKey = "", key
	absent := PublicationLyricsOutcome{State: PublicationAssetAbsent}
	projection, err = sourceRepublishLyricsProjection(input, generation, absent, PublicationSourceRepublishLyricsNotRequested)
	if err != nil || projection == nil || projection.LookupKey != key || !validPublicationInitialLyricsProjection(*projection, generation) {
		t.Fatalf("confirmed absence = %+v, %v", projection, err)
	}
	projection, err = sourceRepublishLyricsProjection(input, generation, absent, PublicationSourceRepublishLyricsObservedAfterInterruption)
	if err != nil || projection == nil || projection.LookupKey != "" || !validPublicationInitialLyricsProjection(*projection, generation) {
		t.Fatalf("recovered absence = %+v, %v", projection, err)
	}
}
