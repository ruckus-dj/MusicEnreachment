package persistence

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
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
	withoutText := LibraryPublicationCurrent{
		Record:        TrackPublication{Generation: generation},
		InitialLyrics: projection,
		Metadata:      PublicationCommitMetadata{Version: 1, Tags: map[string][]string{"TITLE": {"Edited"}, "ARTIST": {"Artist"}}},
		Assets: PublicationAssetOutcomes{Version: PublicationAssetOutcomesVersion,
			Cover: PublicationCoverOutcome{State: PublicationAssetAbsent}, Lyrics: PublicationLyricsOutcome{State: PublicationAssetAbsent}},
	}
	if got, ok := withoutText.LyricsRetryKey(); !ok || got != "" {
		t.Fatalf("failure without compatible text blocked retry or claimed a key: %q, %v", got, ok)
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

	const text = "[00:01.00]Saved"
	digest := testAssetDigest(text)
	tags := map[string][]string{"TITLE": {"Old"}, "ARTIST": {"Artist"}, "LYRICS": {text}}
	assets := PublicationAssetOutcomes{Version: PublicationAssetOutcomesVersion, Cover: PublicationCoverOutcome{State: PublicationAssetAbsent},
		Lyrics: PublicationLyricsOutcome{State: PublicationAssetEmbedded, Format: "lrc", SHA256: digest}}
	oldKey := PublicationLyricsKey(LyricsMatchForTags(tags, 180, lrclib.Metadata{}), "synced")
	prior := PublicationInitialLyricsProjection{Version: PublicationInitialLyricsVersion, Generation: generation,
		Source: "lrclib", Authority: "automatic", Outcome: PublicationOptionalLyricsExactRoundTrip, SHA256: digest, LookupKey: oldKey}
	input.Lyrics = PublicationRepublishLyrics{State: "value", Origin: "current", Text: text, SHA256: digest, WarningCode: "lyrics_lookup_failed"}
	for _, title := range []string{"Edited", "Edited again"} {
		input.Current = PublicationCurrentWitness{Generation: prior.Generation, Tags: tags, Assets: assets}
		next := uuid.New()
		projection, err = sourceRepublishLyricsProjection(input, next, assets.Lyrics, PublicationSourceRepublishLyricsExactRoundTrip)
		if err != nil || projection == nil || projection.LookupKey != "" {
			t.Fatalf("failed lookup claimed an answer: %+v, %v", projection, err)
		}
		for _, source := range []string{"manual", "source", "unknown", "current"} {
			unproven := prior
			unproven.Source, unproven.LookupKey = source, ""
			if source == "unknown" {
				unproven.Outcome = PublicationInitialLyricsObservedAfterInterruption
			}
			projection.retainSourceRepublishKey(input, &TrackPublication{Generation: prior.Generation, InitialLyrics: mustPublicationJSON(unproven)})
			if projection.LookupKey != "" {
				t.Fatalf("invented provider key for %s", source)
			}
		}
		projection.retainSourceRepublishKey(input, &TrackPublication{Generation: prior.Generation, InitialLyrics: mustPublicationJSON(prior)})
		tags = map[string][]string{"TITLE": {title}, "ARTIST": {"Artist"}, "LYRICS": {text}}
		current := LibraryPublicationCurrent{Record: TrackPublication{Generation: next}, InitialLyrics: projection,
			Metadata: PublicationCommitMetadata{Version: 1, Tags: tags}, Assets: assets}
		got, ok := current.LyricsRetryKey()
		if !ok || got != oldKey || projection.ResolutionWarningCode != input.Lyrics.WarningCode {
			t.Fatalf("lost original key or blocked retry: %+v", projection)
		}
		retry := PublicationAutomaticLyricsRetryInput{CurrentLookupKey: got, CurrentAssets: assets}
		capture := PublicationAssetCurrentInput{LRCLIBEnabled: true, LyricsMode: "synced", LyricsLookupKey: got,
			LyricsMatch: LyricsMatchForTags(current.Metadata.Tags, 0, lrclib.Metadata{})}
		miss := PublicationPreparedLyrics{Source: "none", Mode: "synced", MeasuredDuration: 180, LookupKey: oldKey}
		if retry.matchesLookup(&miss, capture) {
			t.Fatal("old answer accepted for edited tags")
		}
		miss.LookupKey = PublicationLyricsKey(lrclib.Metadata{Title: title, Artist: "Artist", Duration: 180}, miss.Mode)
		if !retry.matchesLookup(&miss, capture) || retry.unchanged(&miss) {
			t.Fatal("confirmed absence for edited tags could not remove old text")
		}
		prior = *projection
	}
}
