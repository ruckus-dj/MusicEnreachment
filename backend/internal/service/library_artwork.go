package service

import (
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// LibraryArtistPhotoQueue isolates provider photo resolution from other work.
const LibraryArtistPhotoQueue = persistence.LibraryArtistPhotoQueue

// LibraryArtistPhotoArgs identifies the artist and MusicBrainz identity to resolve.
type LibraryArtistPhotoArgs = persistence.LibraryArtistPhotoArgs

// CanonicalMusicBrainzArtistMBID exposes the exact-identity rule used by the
// artist photo resolver: one valid MusicBrainz artist UUID, or nothing.
func CanonicalMusicBrainzArtistMBID(providerKeys []string) string {
	return validatedMusicBrainzArtistMBID(providerKeys)
}

// CanonicalMusicBrainzArtistMBIDFromLinks accepts only MusicBrainz provider
// links and applies the same unambiguous-identity rule.
func CanonicalMusicBrainzArtistMBIDFromLinks(links []persistence.LibraryCatalogProviderLink) string {
	keys := make([]string, 0, len(links))
	for _, link := range links {
		if strings.EqualFold(strings.TrimSpace(link.ProviderCode), "musicbrainz") {
			keys = append(keys, link.ProviderKey)
		}
	}
	return CanonicalMusicBrainzArtistMBID(keys)
}

// CanonicalMusicBrainzReleaseMBID accepts only a canonical MusicBrainz release
// UUID. The edition worker uses the same rule as provider artwork.
func CanonicalMusicBrainzReleaseMBID(value string) (string, bool) {
	return exactReleaseMBID(value)
}
