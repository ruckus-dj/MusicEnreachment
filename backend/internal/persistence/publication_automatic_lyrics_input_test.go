package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestLyricsPolicyChanged(t *testing.T) {
	enabled, disabled := "true", "false"
	defaultMode := `{"lyrics_mode":"any"}`
	plain := `{"lyrics_mode":"plain","covers":["apple_music"]}`
	otherCover := `{"lyrics_mode":"plain","covers":["caa"]}`
	if lyricsPolicyChanged(settings.LRCLIBEnabledKey, nil, &enabled) ||
		lyricsPolicyChanged(settings.MediaPolicyKey, &defaultMode, nil) ||
		lyricsPolicyChanged(settings.MediaPolicyKey, &plain, &otherCover) {
		t.Fatal("equivalent lyrics settings would block a retry")
	}
	if !lyricsPolicyChanged(settings.LRCLIBEnabledKey, &disabled, nil) ||
		!lyricsPolicyChanged(settings.MediaPolicyKey, &plain, nil) {
		t.Fatal("restoring a different default must guard the retry")
	}
}

func TestAutomaticLyricsRetryInputRejectsManualAuthorityAndMixedModes(t *testing.T) {
	input := publicationInputsFixture(t, "rewrite")
	input.Format = publication.AudioFormatSource
	input.DesiredTags = map[string][]string{"TITLE": {"Track"}, "ARTIST": {"Artist"}}
	input.AutomaticLyricsRetry = &PublicationAutomaticLyricsRetryInput{
		ExpectedMetadataRevision: 3, ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration,
		CurrentAssets: PublicationAssetOutcomes{Version: PublicationAssetOutcomesVersion, Cover: PublicationCoverOutcome{State: PublicationAssetAbsent}, Lyrics: PublicationLyricsOutcome{State: PublicationAssetAbsent}},
	}
	if err := input.Validate(); err != nil {
		t.Fatalf("valid retry input rejected: %v", err)
	}
	attempt := TrackPublicationAttempt{
		IntentKind: "rewrite", ExpectedGeneration: &input.Rewrite.CurrentGeneration,
		ResumeMode: PublicationResumeModePrepare, FrozenInputs: mustPublicationJSON(input),
	}
	if !publicationInputsRequireAssetPreparation(input) || !recoverableMissingRewriteDelivery(&attempt, input) ||
		publicationAttemptReadyForTrackDelivery(&attempt) {
		t.Fatal("retry without a receipt must return to assets")
	}
	attempt.ExecutionStart = &CurrentPublicationExecutionStart{Version: 1, Inputs: input}
	attempt.PreparedLyrics = &PublicationPreparedLyrics{Source: "none", Mode: "synced", MeasuredDuration: 123,
		LookupKey: PublicationLyricsKey(lrclib.Metadata{Title: "Track", Artist: "Artist", Duration: 123}, "synced")}
	if !recoverableMissingRewriteDelivery(&attempt, input) || !publicationAttemptReadyForTrackDelivery(&attempt) ||
		publicationUsesPreparationQueue(input, attempt.ExpectedGeneration, false) {
		t.Fatal("prepared retry must return to the sequential installer")
	}
	manual := librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	input.AutomaticLyricsRetry.Desired = &manual
	if err := input.Validate(); err == nil {
		t.Fatal("explicit-empty manual authority permitted automatic retry")
	}
	input.AutomaticLyricsRetry.Desired = nil
	input.ManualLyrics = &PublicationManualLyricsInput{ExpectedMetadataRevision: 3, ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration, State: "explicit_empty"}
	if err := input.Validate(); err == nil {
		t.Fatal("mixed manual and automatic retry modes were accepted")
	}
}

func TestAutomaticLyricsRetryReceipt(t *testing.T) {
	match := lrclib.Metadata{Title: "Track", Artist: "Artist", Duration: 183.375}
	key := PublicationLyricsKey(match, "synced")
	current := PublicationAssetCurrentInput{LRCLIBEnabled: true, LyricsMode: "synced", LyricsLookupKey: key, LyricsMatch: match}
	current.LyricsMatch.Duration = 0
	const text = "[00:01.00]old"
	digest := sha256.Sum256([]byte(text))
	hit := PublicationPreparedLyrics{
		Source: "lrclib", Mode: "synced", Lyrics: text, SHA256: hex.EncodeToString(digest[:]),
		MeasuredDuration: match.Duration, LookupKey: key,
	}
	retry := PublicationAutomaticLyricsRetryInput{CurrentLookupKey: key, ConfirmedCurrentGeneration: uuid.New()}
	retry.CurrentAssets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetEmbedded, SHA256: hit.SHA256, Format: "lrc"}
	miss := PublicationPreparedLyrics{Source: "none", Mode: hit.Mode, MeasuredDuration: hit.MeasuredDuration, LookupKey: key}
	prior := retry.Projection(&hit)
	prior.Generation = retry.ConfirmedCurrentGeneration
	current.priorLyrics = mustPublicationJSON(prior)
	for _, receipt := range []PublicationPreparedLyrics{hit, miss} {
		if !retry.matchesLookup(&receipt, current) || !retry.unchanged(&receipt) ||
			retry.unchangedEvidence(&receipt, current.priorLyrics) != nil {
			t.Fatalf("same-key %s must leave CURRENT alone", receipt.Source)
		}
		next := current
		next.LyricsMatch.Title = "Changed"
		if retry.matchesLookup(&receipt, next) {
			t.Fatal("accepted a response for an obsolete title")
		}
		changed := next.LyricsMatch
		changed.Duration = receipt.MeasuredDuration
		receipt.LookupKey = PublicationLyricsKey(changed, receipt.Mode)
		if !retry.matchesLookup(&receipt, next) || retry.unchanged(&receipt) != (receipt.Source == "lrclib") {
			t.Fatalf("unexpected rewrite decision for new-key %s", receipt.Source)
		}
		if receipt.Source == "lrclib" {
			want := prior
			want.LookupKey = receipt.LookupKey
			if !sameJSONValue(retry.unchangedEvidence(&receipt, current.priorLyrics), mustPublicationJSON(want)) {
				t.Fatal("identical text did not confirm the new key on CURRENT")
			}
		}
	}
	absent := PublicationAutomaticLyricsRetryInput{ConfirmedCurrentGeneration: prior.Generation}
	absent.CurrentAssets.Lyrics.State = PublicationAssetAbsent
	miss.WarningCode = "lyrics_instrumental"
	var evidence PublicationInitialLyricsProjection
	raw := absent.unchangedEvidence(&miss, nil)
	if !absent.unchanged(&miss) || absent.unchanged(&hit) || decodeStrictJSON(raw, &evidence) != nil ||
		!validPublicationInitialLyricsProjection(evidence, prior.Generation) || evidence.LookupKey != key ||
		evidence.ResolutionWarningCode != miss.WarningCode || evidence.Outcome != PublicationAutomaticLyricsRetryNoResult ||
		absent.unchangedEvidence(&miss, raw) != nil {
		t.Fatalf("unexpected repeated absence evidence: %+v", evidence)
	}
	before := PublicationFirstLyricsInputDigest(current)
	prior.ResolutionWarningCode = "lyrics_lookup_failed"
	current.priorLyrics = mustPublicationJSON(prior)
	if before == PublicationFirstLyricsInputDigest(current) || retry.unchangedEvidence(&hit, current.priorLyrics) == nil {
		t.Fatal("changed CURRENT warning was ignored")
	}
	for _, change := range []string{"duration", "mode", "disabled", "empty key", "error"} {
		before, result := current, miss
		switch change {
		case "duration":
			result.MeasuredDuration = 183
		case "mode":
			before.LyricsMode = "plain"
		case "disabled":
			before.LRCLIBEnabled = false
		case "empty key":
			result.LookupKey = ""
		case "error":
			result.WarningCode = "lyrics_lookup_failed"
		}
		if retry.matchesLookup(&result, before) {
			t.Fatalf("accepted unsafe receipt after %s", change)
		}
	}
}
