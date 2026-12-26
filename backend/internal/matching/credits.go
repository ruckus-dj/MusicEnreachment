package matching

import (
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// IsVariousArtistsCredit also recognizes a compilation credited under an alias.
func IsVariousArtistsCredit(credit domain.ArtistCredit) bool {
	return textnorm.IsVariousArtists(credit.Name) || textnorm.IsVariousArtists(credit.EmbeddedName) ||
		credit.Artist != nil && textnorm.IsVariousArtists(credit.Artist.Name())
}

// ArtistNames keeps credited names in order, falling back only to the
// name supplied by the snapshot. Join phrases are not scoring inputs.
func ArtistNames(credits []domain.ArtistCredit) []string {
	names := make([]string, 0, len(credits))
	for _, credit := range credits {
		if name := credit.DisplayName(); name != "" {
			names = append(names, name)
		}
	}
	return names
}
