package service

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// resolveInitialPublicationLyricsWithSetting classifies current local authority
// before consulting automatic sources. It never applies a local manual value.
func resolveInitialPublicationLyricsWithSetting(
	ctx context.Context,
	resolver *PublicationLyricsResolver,
	authority persistence.PublicationInitialLyricsInput,
	preparedSourceTags map[string][]string,
	lookupMetadata lrclib.Metadata,
	enabled bool, mode string,
) (persistence.PublicationInitialLyricsAcquisitionRecord, error) {
	record := persistence.PublicationInitialLyricsAcquisitionRecord{
		Version:   persistence.PublicationInitialLyricsVersion,
		Authority: authority,
		Source:    "none",
	}

	field := authority.Desired
	if protectedLyrics(field) {
		return record, nil
	}

	resolution, err := resolver.ResolveWithEnabled(ctx, PublicationLyricsResolutionRequest{
		SelectedSourceTags: cloneTagMap(preparedSourceTags),
		Metadata:           lookupMetadata,
		LyricsMode:         mode,
	}, enabled)
	if err != nil {
		return persistence.PublicationInitialLyricsAcquisitionRecord{}, err
	}
	record.LookupKey = resolution.LookupKey
	record.Source = resolution.Source
	record.Lyrics = resolution.Lyrics
	record.SHA256 = resolution.SHA256
	record.WarningCode = resolution.WarningCode
	return record, nil
}

func protectedLyrics(field *librarymetadata.FieldValue) bool {
	return field != nil && (field.Provenance.Kind == librarymetadata.ProvenanceManual ||
		field.Authority == librarymetadata.AuthorityManual || field.State == librarymetadata.StateExplicitEmpty)
}
