package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

func TestPublicationFirstLyricsInputDigest(t *testing.T) {
	measured := 182.5
	current := PublicationAssetCurrentInput{
		InitialLyrics: &PublicationInitialLyricsInput{ExpectedMetadataRevision: 1},
		Metadata: &PublicationAnalysedMetadata{
			Tags:            map[string][]string{"GENRE": {"Rock"}, "TITLE": {"Original"}},
			DurationSeconds: &measured,
		},
		LyricsMatch:   lrclib.Metadata{Title: "Final", Artist: "A; B", FallbackArtist: "A & B", Duration: 180},
		LRCLIBEnabled: true,
		LyricsMode:    "any",
	}
	digest := PublicationFirstLyricsInputDigest(current)
	current.InitialLyrics.ExpectedMetadataRevision++
	current.Metadata.Tags["GENRE"] = []string{"Jazz"}
	current.Metadata.Tags["TITLE"] = []string{"Still overridden"}
	measured = 180
	if PublicationFirstLyricsInputDigest(current) != digest {
		t.Fatal("unrelated metadata invalidated the prepared lookup")
	}
	current.LyricsMatch.Duration = 0
	if PublicationFirstLyricsInputDigest(current) != digest {
		t.Fatal("same effective duration invalidated the prepared lookup")
	}

	requireChange := func(field string) {
		t.Helper()
		next := PublicationFirstLyricsInputDigest(current)
		if next == digest {
			t.Fatalf("missed change to %s", field)
		}
		digest = next
	}
	measured++
	requireChange("measured duration")
	current.LyricsMatch.Title = ""
	requireChange("projected title")
	current.LyricsMatch.FallbackArtist = "A feat. B"
	requireChange("fallback artist")
	current.LyricsMode = "plain"
	requireChange("mode")
	current.Metadata.Tags["lyrics"] = []string{"one", "two"}
	requireChange("ambiguous embedded lyrics")
	current.Metadata.Tags["lyrics"] = []string{"one"}
	requireChange("embedded lyrics")
	manual := librarymetadata.ManualFieldValue(librarymetadata.StateValue, "[00:01]one", true)
	current.InitialLyrics.Desired = &manual
	requireChange("manual authority")
	manual.Value = "[00:01]two"
	requireChange("manual text")
	manual = librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	requireChange("explicit absence")
}

func TestPublicationPreparedLyricsValidation(t *testing.T) {
	lyrics := "[00:01.00]hello\n[00:02.50]world\n"
	digest := sha256.Sum256([]byte(lyrics))
	validDigest := hex.EncodeToString(digest[:])
	for _, test := range []struct {
		name      string
		prepared  PublicationPreparedLyrics
		wantError bool
	}{
		{name: "settled absence", prepared: PublicationPreparedLyrics{Source: "none"}},
		{name: "settled absence warning", prepared: PublicationPreparedLyrics{Source: "none", WarningCode: "lyrics_lookup_failed"}},
		{name: "source lyrics", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: validDigest}},
		{name: "lrclib lyrics", prepared: PublicationPreparedLyrics{Source: "lrclib", Lyrics: lyrics, SHA256: validDigest}},
		{name: "none with text", prepared: PublicationPreparedLyrics{Source: "none", Lyrics: lyrics}, wantError: true},
		{name: "none with digest", prepared: PublicationPreparedLyrics{Source: "none", SHA256: validDigest}, wantError: true},
		{name: "none with unsupported warning", prepared: PublicationPreparedLyrics{Source: "none", WarningCode: "cover_failed"}, wantError: true},
		{name: "unknown source", prepared: PublicationPreparedLyrics{Source: "unknown"}, wantError: true},
		{name: "text with warning", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: validDigest, WarningCode: "lyrics_lookup_failed"}, wantError: true},
		{name: "default accepts plain", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "plain text", SHA256: testAssetDigest("plain text")}},
		{name: "synced rejects plain", prepared: PublicationPreparedLyrics{Mode: "synced", Source: "source", Lyrics: "plain text", SHA256: testAssetDigest("plain text")}, wantError: true},
		{name: "manual requires timestamp", prepared: PublicationPreparedLyrics{Source: "manual", Lyrics: "[ar:Artist]\n", SHA256: testAssetDigest("[ar:Artist]\n")}, wantError: true},
		{name: "digest mismatch", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: strings.Repeat("0", 64)}, wantError: true},
		{name: "uppercase digest", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: strings.ToUpper(validDigest)}, wantError: true},
		{name: "oversized lyrics", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "[00:01.00]" + strings.Repeat("a", maxPublicationPreparedLyricsBytes), SHA256: validDigest}, wantError: true},
		{name: "invalid utf8", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "[00:01.00]\xff", SHA256: validDigest}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.prepared.Validate(); (err != nil) != test.wantError {
				t.Fatalf("Validate() error = %v, wantError %t", err, test.wantError)
			}
		})
	}
}

func TestFirstLyricsSelectsExactStoredVariant(t *testing.T) {
	synced, plain := "[00:01]line", "line\r\n"
	a, b := sha256.Sum256([]byte(synced)), sha256.Sum256([]byte(plain))
	result := PublicationFirstLyricsResult{LookupKey: testAssetDigest("query"), Outcome: "found", Lyrics: &synced, LyricsSHA256: a[:], PlainLyrics: &plain, PlainSHA256: b[:]}
	for mode, want := range map[string]string{"synced": synced, "any": synced, "plain": plain} {
		got, err := result.Prepared(mode)
		if err != nil || got.Lyrics != want || got.LookupKey != result.LookupKey {
			t.Fatalf("%s: %+v, %v", mode, got, err)
		}
	}
	result.Lyrics, result.LyricsSHA256 = &plain, b[:]
	if _, err := result.Prepared("any"); err == nil {
		t.Fatal("accepted plain text in the synced field of a found result")
	}
	result.Outcome, result.Lyrics, result.LyricsSHA256 = "no_synced_lyrics", nil, nil
	if got, err := result.Prepared("synced"); err != nil || got.Source != "none" || got.LookupKey != result.LookupKey {
		t.Fatalf("plain leaked into synced publication: %+v, %v", got, err)
	}
	if got, err := result.Prepared("any"); err != nil || got.Lyrics != plain {
		t.Fatalf("lost plain fallback: %+v, %v", got, err)
	}
	result.PlainSHA256 = a[:]
	if _, err := result.Prepared("plain"); err == nil {
		t.Fatal("accepted wrong plain digest")
	}
}

func TestProviderLyricsReceipt(t *testing.T) {
	input := PublicationInputs{ProviderTags: &PublicationProviderTagInput{CheckLyrics: true}, DesiredTags: map[string][]string{"TITLE": {"New"}, "LYRICS": {"old"}}}
	if _, _, err := input.ProviderOutput(nil); err == nil {
		t.Fatal("missing preflight receipt accepted")
	}
	before := PublicationAssetCurrentInput{LyricsMode: "any", LRCLIBEnabled: true, LyricsMatch: lrclib.Metadata{Title: "New", Artist: "Artist", Album: "Record", Duration: 180}}
	receipt := PublicationPreparedLyrics{Source: "lrclib", Lyrics: "new lyrics", SHA256: testAssetDigest("new lyrics"), Mode: before.LyricsMode,
		LookupKey: PublicationLyricsKey(before.LyricsMatch, before.LyricsMode), InputDigest: PublicationFirstLyricsInputDigest(before)}
	tags, assets, err := input.ProviderOutput(&receipt)
	if err != nil || len(tags["LYRICS"]) != 1 || tags["LYRICS"][0] != receipt.Lyrics || assets.Lyrics.SHA256 != receipt.SHA256 || input.DesiredTags["LYRICS"][0] != "old" {
		t.Fatalf("new lyrics = %v, %v, %v", tags, assets, err)
	}
	empty := PublicationPreparedLyrics{Source: "none", InputDigest: receipt.InputDigest}
	if _, _, err := input.ProviderOutput(&empty); err == nil || before.acceptsProviderLyrics(&empty, input.ProviderTags.Current) {
		t.Fatal("empty receipt authorized removal")
	}
	empty.KeepCurrent, empty.WarningCode = true, "lyrics_lookup_metadata_incomplete"
	if tags, _, err := input.ProviderOutput(&empty); err != nil || !before.acceptsProviderLyrics(&empty, input.ProviderTags.Current) || tags["LYRICS"][0] != "old" {
		t.Fatalf("skipped lookup lost CURRENT: %v, %v", tags, err)
	}
	absence := PublicationPreparedLyrics{Source: "none", LookupKey: receipt.LookupKey}
	if tags, _, err := input.ProviderOutput(&absence); err != nil || !before.acceptsProviderLyrics(&absence, input.ProviderTags.Current) || len(tags["LYRICS"]) != 0 {
		t.Fatalf("confirmed absence retained stale lyrics: %v, %v", tags, err)
	}
	after := before
	after.LyricsLookupKey = absence.LookupKey
	if after.acceptsProviderLyrics(&absence, input.ProviderTags.Current) {
		t.Fatal("same key authorized removal")
	}
	after = before
	after.LyricsMatch.Album = "Other"
	if PublicationFirstLyricsInputDigest(after) == receipt.InputDigest {
		t.Fatal("late lyrics still current")
	}
	after = before
	after.KeepLyrics = true
	if PublicationFirstLyricsInputDigest(after) == receipt.InputDigest || after.acceptsProviderLyrics(&absence, input.ProviderTags.Current) {
		t.Fatal("manual authority did not revoke acquisition")
	}

	witness := PublicationCurrentWitness{Tags: input.DesiredTags, Assets: PublicationAssetOutcomes{
		Version: PublicationAssetOutcomesVersion, Cover: PublicationCoverOutcome{State: PublicationAssetAbsent},
		Lyrics: PublicationLyricsOutcome{State: PublicationAssetEmbedded, Format: "plain", SHA256: testAssetDigest("old")},
	}}
	input.ProviderTags.Current = witness
	failed := PublicationPreparedLyrics{Source: "none", Mode: "synced", WarningCode: "lyrics_lookup_failed"}
	after = before
	after.LyricsMode, after.LyricsLookupKey = "synced", receipt.LookupKey
	if before.acceptsProviderLyrics(&failed, witness) || !after.acceptsProviderLyrics(&failed, witness) ||
		after.acceptsProviderLyrics(&empty, witness) {
		t.Fatal("failed lookup ignored the selected mode")
	}
	tags, assets, err = input.ProviderOutput(&failed)
	if err != nil || len(tags["LYRICS"]) != 0 || tags["TITLE"][0] != "New" || assets.Lyrics.State != PublicationAssetAbsent ||
		input.DesiredTags["LYRICS"][0] != "old" {
		t.Fatalf("incompatible fallback = %v, %v, %v", tags, assets, err)
	}
	after.KeepLyrics = true
	if after.acceptsProviderLyrics(&failed, witness) || !after.acceptsProviderLyrics(&empty, witness) {
		t.Fatal("mode conflict overrode protected lyrics")
	}
	failed.Mode = "any"
	if _, _, err := input.ProviderOutput(&failed); err == nil {
		t.Fatal("failed lookup removed compatible plain lyrics")
	}
}

func TestKeepProviderLyrics(t *testing.T) {
	current := PublicationCurrentWitness{Tags: map[string][]string{"LYRICS": {"old"}}}
	current.Assets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetEmbedded, SHA256: testAssetDigest("old")}
	prior := PublicationInitialLyricsProjection{Source: "lrclib", Authority: "automatic", SHA256: current.Assets.Lyrics.SHA256,
		Outcome: PublicationOptionalLyricsExactRoundTrip, LookupKey: strings.Repeat("a", 64)}
	if keepProviderLyrics(current, prior, nil) {
		t.Fatal("verified automatic lyrics protected from a new answer")
	}
	for _, desired := range []*librarymetadata.FieldValue{
		{Authority: librarymetadata.AuthorityManual},
		{State: librarymetadata.StateExplicitEmpty},
	} {
		if !keepProviderLyrics(current, prior, desired) {
			t.Fatal("manual decision lost")
		}
	}
	for _, source := range []string{"manual", "source", "unknown", ""} {
		saved := prior
		saved.Source, saved.LookupKey = source, ""
		if !keepProviderLyrics(current, saved, nil) {
			t.Fatalf("unproven lyrics replaceable: %q", source)
		}
	}
	// The receipt remains strict. Only the previous successful answer
	// survives a later failure in the stored projection.
	currentInput := PublicationAssetCurrentInput{LyricsMode: "any", LRCLIBEnabled: true,
		LyricsMatch: lrclib.Metadata{Title: "Old", Artist: "Artist", Duration: 180}}
	oldKey := PublicationLyricsKey(currentInput.LyricsMatch, currentInput.LyricsMode)
	prior.Version, prior.Source, prior.LookupKey = PublicationInitialLyricsVersion, "current", oldKey
	prior.retainLyricsWithWarning("lyrics_lookup_failed")
	if prior.LookupKey != oldKey || prior.ResolutionWarningCode != "lyrics_lookup_failed" ||
		!validPublicationInitialLyricsProjection(prior, current.Generation) || keepProviderLyrics(current, prior, nil) ||
		validLyricsLookupKey(oldKey, prior.Source, prior.ResolutionWarningCode) {
		t.Fatal("failed refresh lost or reassigned the previous answer")
	}
	currentInput.LyricsLookupKey = prior.LookupKey
	if currentInput.acceptsProviderLyrics(&PublicationPreparedLyrics{Source: "none", LookupKey: oldKey}, current) {
		t.Fatal("unnecessary replacement at the previous key")
	}
	currentInput.LyricsMatch.Title = "New"
	next := PublicationLyricsKey(currentInput.LyricsMatch, currentInput.LyricsMode)
	if !currentInput.acceptsProviderLyrics(&PublicationPreparedLyrics{Source: "none", LookupKey: next}, current) {
		t.Fatal("failed refresh prevented retry at the new key")
	}
	prior.SHA256 = testAssetDigest("different")
	if !keepProviderLyrics(current, prior, nil) || !keepProviderLyrics(current, PublicationInitialLyricsProjection{}, nil) {
		t.Fatal("recovered or mismatched lyrics replaceable")
	}
}
