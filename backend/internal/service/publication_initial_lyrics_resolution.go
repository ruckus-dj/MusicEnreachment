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
	enabled *bool,
) (persistence.PublicationInitialLyricsAcquisitionRecord, error) {
	record := persistence.PublicationInitialLyricsAcquisitionRecord{
		Version:   persistence.PublicationInitialLyricsVersion,
		Authority: authority,
		Source:    "none",
	}

	field := authority.Desired
	if field != nil && field.State != librarymetadata.StateAbsent && (field.Authority == librarymetadata.AuthorityManual || field.State == librarymetadata.StateExplicitEmpty) {
		return record, nil
	}

	resolution, err := resolver.resolve(ctx, PublicationLyricsResolutionRequest{
		SelectedSourceTags: cloneTagMap(preparedSourceTags),
		Metadata:           lookupMetadata,
	}, enabled)
	if err != nil {
		return persistence.PublicationInitialLyricsAcquisitionRecord{}, err
	}
	record.Source = resolution.Source
	record.Lyrics = resolution.Lyrics
	record.SHA256 = resolution.SHA256
	record.WarningCode = resolution.WarningCode
	return record, nil
}
