package applemusic

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	appleMusicPageHost = "music.apple.com"

	// maxPageURLBytes bounds a validated canonical page URL. Slugs are the only
	// unbounded part of a legitimate page route.
	maxPageURLBytes = 2048
)

// PageKind is one Apple Music artwork page kind.
type PageKind uint8

const (
	// AlbumPage identifies a music.apple.com album page.
	AlbumPage PageKind = iota + 1
	// ArtistPage identifies a music.apple.com artist page.
	ArtistPage
)

// Page is a validated Apple Music album or artist page. URL is the canonical
// HTTPS route without tracking query parameters or a fragment.
type Page struct {
	Kind       PageKind
	Storefront string
	ID         string
	URL        string
}

// ParsePageURL validates an exact public music.apple.com album or artist page
// URL and returns its canonical identity. Only the /<storefront>/album/... and
// /<storefront>/artist/... routes are accepted; song, music-video, playlist and
// non-storefront routes are rejected. Usual tracking query parameters are
// ignored, while ?i=<id> (a song inside the album) is rejected.
func ParsePageURL(raw string) (Page, bool) {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Page{}, false
	}
	return parsePageURL(value)
}

// NormalizeAlbumURL returns the canonical album page URL. Artist pages are
// rejected.
func NormalizeAlbumURL(raw string) (string, bool) {
	page, ok := ParsePageURL(raw)
	if !ok || page.Kind != AlbumPage {
		return "", false
	}
	return page.URL, true
}

// NormalizeArtistURL returns the canonical artist page URL. Album pages are
// rejected.
func NormalizeArtistURL(raw string) (string, bool) {
	page, ok := ParsePageURL(raw)
	if !ok || page.Kind != ArtistPage {
		return "", false
	}
	return page.URL, true
}

func parsePageURL(value *url.URL) (Page, bool) {
	if value == nil || value.Scheme != "https" || value.Opaque != "" || value.User != nil ||
		value.Fragment != "" || value.Hostname() == "" {
		return Page{}, false
	}
	query, err := url.ParseQuery(value.RawQuery)
	if err != nil {
		return Page{}, false
	}
	if _, songs := query["i"]; songs {
		// ?i=<id> selects one song inside the album. MusicBrainz relations to
		// songs must not be treated as the album artwork page.
		return Page{}, false
	}
	if !strings.EqualFold(value.Hostname(), appleMusicPageHost) || (value.Port() != "" && value.Port() != "443") {
		return Page{}, false
	}
	path := value.EscapedPath()
	if path == "" || path[0] != '/' || len(path) > maxPageURLBytes {
		return Page{}, false
	}
	segments := strings.Split(path[1:], "/")
	if len(segments) != 3 && len(segments) != 4 {
		return Page{}, false
	}
	storefront := segments[0]
	if !validStorefront(storefront) {
		return Page{}, false
	}
	kind, ok := parsePageKind(segments[1])
	if !ok {
		return Page{}, false
	}
	var escapedSlug string
	if len(segments) == 4 {
		escapedSlug = segments[2]
		if !validPageSlug(escapedSlug) {
			return Page{}, false
		}
	}
	id, ok := canonicalPositiveDecimal(segments[len(segments)-1])
	if !ok {
		return Page{}, false
	}
	page := Page{Kind: kind, Storefront: storefront, ID: id}
	page.URL = page.canonicalURL(escapedSlug)
	return page, true
}

func parsePageKind(value string) (PageKind, bool) {
	switch value {
	case "album":
		return AlbumPage, true
	case "artist":
		return ArtistPage, true
	default:
		return 0, false
	}
}

func (page Page) kindPath() string {
	if page.Kind == AlbumPage {
		return "album"
	}
	return "artist"
}

func (page Page) canonicalURL(escapedSlug string) string {
	if escapedSlug == "" {
		return fmt.Sprintf("https://%s/%s/%s/%s", appleMusicPageHost, page.Storefront, page.kindPath(), page.ID)
	}
	return fmt.Sprintf("https://%s/%s/%s/%s/%s", appleMusicPageHost, page.Storefront, page.kindPath(), escapedSlug, page.ID)
}

func validStorefront(value string) bool {
	if len(value) != 2 {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < 'a' || value[index] > 'z' {
			return false
		}
	}
	return true
}

func validPageSlug(escaped string) bool {
	if escaped == "" || len(escaped) > maxPageURLBytes {
		return false
	}
	slug, err := url.PathUnescape(escaped)
	if err != nil || slug == "" || slug == "." || slug == ".." || !utf8.ValidString(slug) {
		return false
	}
	for _, character := range slug {
		if character == '/' || character == '\\' || character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

func canonicalPositiveDecimal(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return "", false
		}
	}
	number, err := strconv.ParseUint(value, 10, 64)
	if err != nil || number == 0 || strconv.FormatUint(number, 10) != value {
		return "", false
	}
	return value, true
}
