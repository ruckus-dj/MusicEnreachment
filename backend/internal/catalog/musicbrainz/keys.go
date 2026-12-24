package catalog

import (
	"fmt"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

const (
	ArtistDiscographyPrefix = "artist-discography:"
	artistBrowsePrefix      = "artist-release-browse:"
	lookupSeparator         = "-lookup:"
)

// Callers own normalization. Persisted evidence must compare byte for byte.
func LookupKey(kind, id string) string {
	return kind + lookupSeparator + id
}

// CutLookupKey splits the first separator without validating the kind or MBID.
func CutLookupKey(key string) (kind, id string, ok bool) {
	return strings.Cut(key, lookupSeparator)
}

func IsReleaseLookupKey(key string) bool {
	return strings.HasPrefix(key, LookupKey("release", ""))
}

func ArtistDiscographyKey(id string) string {
	return ArtistDiscographyPrefix + id
}

func ArtistReleaseBrowseKey(id string, offset, limit int) string {
	return fmt.Sprintf("%s%s:%d:%d", artistBrowsePrefix, id, offset, limit)
}

func SearchKey(kind string, offset, limit int, query string) string {
	return searchPageKey(kind+"-search", offset, limit, query)
}

func searchPageKey(prefix string, offset, limit int, query string) string {
	return fmt.Sprintf("%s:%d:%d:%s", prefix, offset, limit, query)
}

func artistSearchKey(query string) string {
	return SearchKey("artist", 0, 1, query)
}

func isArtistSearchKey(key string) bool {
	return strings.HasPrefix(key, artistSearchKey(""))
}

func isAlbumSearchKey(key string) bool {
	return strings.HasPrefix(key, SearchKey("release", 0, 10, "")) ||
		strings.HasPrefix(key, SearchKey("recording", 0, 10, ""))
}

func IsDiscoveryKey(key string) bool {
	return strings.HasPrefix(key, "artist-search:") || strings.HasPrefix(key, "release-search:") ||
		strings.HasPrefix(key, "recording-search:") || strings.HasPrefix(key, artistBrowsePrefix)
}

func StageKey(stage policy.TypedFallbackQueryStage) (kind, key string, ok bool) {
	kind, prefix, ok := policy.ProviderKindForFallbackStage(stage.Kind)
	if !ok {
		return "", "", false
	}
	if kind == "provider_release_lookup" {
		return kind, prefix + ":" + stage.Query, true
	}
	return kind, searchPageKey(prefix, stage.Offset, stage.Limit, stage.Query), true
}
