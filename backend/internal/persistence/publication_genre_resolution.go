package persistence

import (
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// resolvePublicationGenreReferences applies the shared recording, release,
// then recording-artist precedence. Artist references are unioned in credit and
// source order, deduplicating by canonical genre MBID.
func resolvePublicationGenreReferences(recording, release []librarymetadata.GenreReference, artists [][]librarymetadata.GenreReference) ([]librarymetadata.GenreReference, librarymetadata.Scope) {
	if len(recording) != 0 {
		return append([]librarymetadata.GenreReference(nil), recording...), librarymetadata.ScopeRecording
	}
	if len(release) != 0 {
		return append([]librarymetadata.GenreReference(nil), release...), librarymetadata.ScopeRelease
	}
	var result []librarymetadata.GenreReference
	seen := make(map[string]struct{})
	for _, artistGenres := range artists {
		for _, genre := range artistGenres {
			id, err := domain.ParseUUID(genre.ID)
			if err != nil || id == uuid.Nil {
				continue
			}
			key := strings.ToLower(id.String())
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			genre.ID = id.String()
			result = append(result, genre)
		}
	}
	if len(result) == 0 {
		return nil, ""
	}
	return result, librarymetadata.ScopeArtist
}

// resolvePublicationRecordingArtistGenres applies per-artist local metadata
// before accepted provider artist genres, retaining recording credit order.
func resolvePublicationRecordingArtistGenres(artists []FirstPublicationGenreArtist, providerGenres map[string][]librarymetadata.GenreReference, providerCreditOrder []string) ([]librarymetadata.GenreReference, bool, error) {
	artistGenres := make([][]librarymetadata.GenreReference, 0, len(artists)+len(providerCreditOrder))
	owners := make(map[string]librarymetadata.FieldValue, len(artists))
	for _, artist := range artists {
		if artist.MBID != nil {
			owners[strings.ToLower(*artist.MBID)] = artist.Metadata.Desired["genre"]
		}
	}
	explicitEmpty := false
	appendArtist := func(field librarymetadata.FieldValue, fallback []librarymetadata.GenreReference) error {
		switch field.State {
		case librarymetadata.StateExplicitEmpty:
			explicitEmpty = true
			return nil
		case librarymetadata.StateValue:
			local, err := genreReferencesFromField(field)
			if err != nil {
				return err
			}
			if len(local) != 0 {
				fallback = local
			}
		}
		artistGenres = append(artistGenres, fallback)
		return nil
	}
	for _, key := range providerCreditOrder {
		if err := appendArtist(owners[key], providerGenres[key]); err != nil {
			return nil, false, err
		}
		delete(owners, key)
	}
	for _, artist := range artists {
		if artist.MBID != nil {
			if _, remaining := owners[strings.ToLower(*artist.MBID)]; !remaining {
				continue
			}
		}
		if err := appendArtist(artist.Metadata.Desired["genre"], nil); err != nil {
			return nil, false, err
		}
	}
	genres, _ := resolvePublicationGenreReferences(nil, nil, artistGenres)
	return genres, explicitEmpty && len(genres) == 0, nil
}
