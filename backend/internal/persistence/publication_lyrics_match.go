package persistence

import (
	"context"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func (position firstPublicationPosition) readLyricsMatch(ctx context.Context, tx bun.Tx, snapshot *LibraryFirstPublicationContext) (lrclib.Metadata, error) {
	facts := snapshot.providerFacts
	// A Local edition may still have an exact MusicBrainz duration.
	if snapshot.MetadataEdition != "musicbrainz" {
		releaseID := snapshot.Library.ReleaseID
		accepted, err := readAcceptedProviderReleaseFields(ctx, tx, releaseID)
		if err != nil {
			return lrclib.Metadata{}, err
		}
		if accepted != nil {
			facts, err = newFirstPublicationProviderFacts().readMusicBrainzPosition(ctx, tx, accepted,
				releaseID, position.PositionID, position.Medium, position.Ordinal, position.RecordingID)
			if err != nil {
				return lrclib.Metadata{}, err
			}
		}
	}
	return snapshot.lyricsMatch(facts), nil
}

func (snapshot *LibraryFirstPublicationContext) lyricsMatch(facts *firstPublicationProviderFacts) lrclib.Metadata {
	projection, err := publication.ProjectTags(WithFirstPublicationTitle(snapshot).Tags)
	if err != nil {
		// Preview reports invalid tags as blockers. Keep the snapshot readable.
		return lrclib.Metadata{}
	}
	var duration float64
	for _, length := range []*int64{facts.TrackLengthMS, facts.RecordingLengthMS} {
		if length != nil && *length > 0 {
			duration = float64(*length) / 1000
			break
		}
	}
	return LyricsMatchForTags(projection.Tags, duration, lyricsArtistVariants(snapshot.Tags.Position.Artist))
}

func lyricsArtistVariants(credits []librarymetadata.ArtistCredit) lrclib.Metadata {
	if len(credits) < 2 {
		return lrclib.Metadata{}
	}
	var artist strings.Builder
	names := make([]string, len(credits))
	for i, credit := range credits {
		if strings.TrimSpace(credit.CreditName) == "" {
			return lrclib.Metadata{}
		}
		names[i] = credit.CreditName
		artist.WriteString(credit.CreditName)
		artist.WriteString(credit.JoinPhrase)
	}
	return lrclib.Metadata{Artist: strings.Join(names, "; "), FallbackArtist: artist.String()}
}

// LyricsMatchForTags uses credit variants only when their original spelling
// exactly reproduces the projected, frozen or observed ARTIST.
func LyricsMatchForTags(tags map[string][]string, duration float64, variants lrclib.Metadata) lrclib.Metadata {
	match := lrclib.Metadata{
		Title:    exactSingleAnalysedTag(tags, "TITLE"),
		Artist:   exactSingleAnalysedTag(tags, "ARTIST"),
		Album:    exactSingleAnalysedTag(tags, "ALBUM"),
		Duration: duration,
	}
	if match.Artist != "" && match.Artist == variants.FallbackArtist && variants.Artist != "" && variants.Artist != match.Artist {
		match.Artist, match.FallbackArtist = variants.Artist, match.Artist
	}
	return match
}

// LyricsLookupMetadata uses source analysis only for missing duration.
func (audio PublicationAudioInput) LyricsLookupMetadata() lrclib.Metadata {
	match := audio.LyricsMatch
	if metadata := audio.AnalysedMetadata; match.Duration == 0 && metadata != nil && metadata.DurationSeconds != nil {
		match.Duration = *metadata.DurationSeconds
	}
	return match
}
