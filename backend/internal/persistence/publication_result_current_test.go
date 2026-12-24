package persistence

import (
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestFirstAudioCoverSelectionMatchesSelectedGenerationOnly(t *testing.T) {
	generation, other := uuid.New(), uuid.New()
	absent := PublicationAttemptCoverInput{State: "absent"}
	if !firstAudioCoverSelectionMatches(absent, nil) {
		t.Fatal("absent receipt rejected while the release still has no selected cover")
	}
	if firstAudioCoverSelectionMatches(absent, &generation) {
		t.Fatal("absent receipt accepted after a new selected cover appeared")
	}
	value := PublicationAttemptCoverInput{State: "value", Generation: &generation}
	if !firstAudioCoverSelectionMatches(value, &generation) {
		t.Fatal("value receipt rejected while its selected generation is current")
	}
	if firstAudioCoverSelectionMatches(value, nil) {
		t.Fatal("value receipt accepted after the selected cover was cleared")
	}
	if firstAudioCoverSelectionMatches(value, &other) {
		t.Fatal("value receipt accepted after the selected generation changed")
	}
	// A pending manual draft changes revision and mode but not the selected
	// generation; only the latter participates in this check.
	if !firstAudioCoverSelectionMatches(value, &generation) {
		t.Fatal("pending draft invalidated an unchanged selected generation")
	}
	if firstAudioCoverSelectionMatches(PublicationAttemptCoverInput{State: "unknown"}, nil) {
		t.Fatal("unknown receipt state accepted")
	}
}

func TestProviderTagCurrentUsesCompleteFrozenWitness(t *testing.T) {
	input := publicationProviderTagFixture(t)
	witness := input.ProviderTags.Current
	epoch := uuid.New()
	current := TrackPublication{
		PositionID: uuid.New(), Epoch: epoch, Generation: witness.Generation, RelativePath: witness.RelativePath,
		Ownership:      mustPublicationJSON(PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: witness.Ownership}),
		ActualAudio:    mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: witness.AudioFacts}),
		ActualMetadata: mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: witness.Tags}),
		ActualAssets:   mustPublicationJSON(witness.Assets),
	}
	if !providerTagCurrent(current, input, epoch) {
		t.Fatal("exact frozen CURRENT witness rejected")
	}

	current.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{
		Version: 1, Tags: map[string][]string{"TITLE": {"changed"}},
	})
	if providerTagCurrent(current, input, epoch) {
		t.Fatal("CURRENT with changed metadata accepted")
	}
}

func TestSourceRepublishCurrentRequiresExactWitnessAndBaselineAuthority(t *testing.T) {
	input := publicationAudioUpgradeFixture(t)
	witness := input.AudioUpgrade.Current
	epoch, positionID := uuid.New(), uuid.New()
	authority := PositionSourceAuthority{
		PositionID: positionID, Mode: "automatic", Revision: uuid.New(), PublicationEpoch: epoch,
		PublicationGeneration: witness.Generation, SourceLocationID: uuid.New(), MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))),
	}
	input.Version = PublicationSourceRepublishInputsVersion
	input.SourceAuthorityMode = ""
	input.AudioUpgrade = nil
	input.InitialLyrics = nil
	tags := make(map[string][]string, len(witness.Tags))
	for key, values := range witness.Tags {
		if key != "LYRICS" {
			tags[key] = append([]string(nil), values...)
		}
	}
	input.DesiredTags = tags
	input.SourceRepublish = &PublicationSourceRepublishInput{
		Current: witness, Mode: "ordinary",
		SourceAuthority: PublicationSourceAuthority{
			Present: true, PositionID: authority.PositionID, Mode: authority.Mode, Revision: authority.Revision,
			PublicationEpoch: authority.PublicationEpoch, PublicationGeneration: authority.PublicationGeneration,
			SourceLocationID: authority.SourceLocationID, MediaVariantID: &authority.MediaVariantID,
		},
		Association:     PublicationRepublishAssociation{ID: uuid.New(), LocationID: input.Audio.LocationID, MediaVariantID: input.Audio.MediaVariantID},
		Lyrics:          PublicationRepublishLyrics{State: "absent", Origin: "none"},
		LyricsAuthority: PublicationInitialLyricsInput{ExpectedMetadataRevision: 1},
		Cover:           PublicationRepublishCover{ReleaseID: uuid.New(), AuthorityRevision: 1, AuthorityMode: "manual", Derivation: "absent"},
	}
	if !validSourceRepublishPreparation(input) {
		t.Fatal("valid v4 payload with present baseline authority did not pass its guarded-reader eligibility check")
	}
	current := TrackPublication{
		PositionID: positionID, Epoch: epoch, Generation: witness.Generation, RelativePath: witness.RelativePath,
		Ownership:      mustPublicationJSON(PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: witness.Ownership}),
		ActualAudio:    mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: witness.AudioFacts}),
		ActualMetadata: mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: witness.Tags}),
		ActualAssets:   mustPublicationJSON(witness.Assets),
	}
	if !sourceRepublishCurrent(current, authority, input, epoch) {
		t.Fatal("matching CURRENT and baseline authority were rejected when selected source differs")
	}
	changedAuthority := authority
	changedAuthority.Revision = uuid.New()
	if sourceRepublishCurrent(current, changedAuthority, input, epoch) {
		t.Fatal("changed baseline authority revision was accepted")
	}
	current.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{
		Version: 1, Tags: map[string][]string{"TITLE": {"changed"}},
	})
	if sourceRepublishCurrent(current, authority, input, epoch) {
		t.Fatal("changed CURRENT metadata was accepted")
	}
}
