package persistence

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/uptrace/bun"
)

// A Local output edition can still have an exact MusicBrainz track binding.
func readPublicationLyricsMatchFacts(
	ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, medium, ordinal int, recordingID *uuid.UUID,
) (*firstPublicationProviderFacts, error) {
	accepted, err := readAcceptedProviderReleaseFields(ctx, tx, releaseID)
	if err != nil || accepted == nil {
		return nil, err
	}
	facts := newFirstPublicationProviderFacts()
	if _, ok := accepted.evidence["title"]; ok {
		facts.ReleaseTitle = jsonString(accepted.fields["title"])
	}
	return facts.readMusicBrainzPosition(ctx, tx, accepted, releaseID, positionID, medium, ordinal, recordingID)
}

func (facts *firstPublicationProviderFacts) lyricsMatch() lrclib.Metadata {
	if facts == nil || facts.MusicBrainzTrackID == uuid.Nil {
		return lrclib.Metadata{}
	}
	match := lrclib.Metadata{Album: facts.ReleaseTitle, Title: facts.TrackTitle}
	if strings.TrimSpace(match.Title) == "" {
		match.Title = facts.RecordingTitle
	}
	var artist strings.Builder
	var names []string
	for _, credit := range facts.PositionCredits {
		name := credit.CreditName
		if strings.TrimSpace(name) == "" {
			name = credit.ArtistName
		}
		if strings.TrimSpace(name) == "" {
			artist.Reset()
			names = nil
			break
		}
		names = append(names, name)
		artist.WriteString(name)
		artist.WriteString(credit.JoinPhrase)
	}
	match.Artist = strings.Join(names, "; ")
	if len(names) > 1 && match.Artist != artist.String() {
		match.FallbackArtist = artist.String()
	}
	for _, length := range []*int64{facts.TrackLengthMS, facts.RecordingLengthMS} {
		if length != nil && *length > 0 {
			match.Duration = float64(*length) / 1000
			break
		}
	}
	return match
}

// LyricsLookupMetadata keeps a matched position's names together. Only an
// unmatched source uses file tags. A probe supplies missing duration in seconds.
func (audio PublicationAudioInput) LyricsLookupMetadata() lrclib.Metadata {
	match := audio.LyricsMatch
	metadata := audio.AnalysedMetadata
	if metadata == nil {
		return match
	}
	if match == (lrclib.Metadata{}) {
		match.Artist = exactSingleAnalysedTag(metadata.Tags, "ARTIST")
		match.Title = exactSingleAnalysedTag(metadata.Tags, "TITLE")
		match.Album = exactSingleAnalysedTag(metadata.Tags, "ALBUM")
	}
	if match.Duration == 0 && metadata.DurationSeconds != nil {
		match.Duration = *metadata.DurationSeconds
	}
	return match
}
