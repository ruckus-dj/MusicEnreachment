package catalog

import (
	"sort"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

func SourceFields(tags map[string][]string) map[string][]string {
	fields := observedFields(tags)
	album, track := fields["album_artist"], fields["artist"]
	fields["album_artist"] = textnorm.ArtistValues(album, track)
	fields["artist"] = textnorm.ArtistValues(track, album)
	return fields
}

// AcceptedSourceFields retains the original projection for publication confidence.
func AcceptedSourceFields(tags map[string][]string) map[string][]string {
	fields := observedFields(tags)
	if !HasUsableText(fields["album_artist"]) {
		fields["album_artist"] = append(fields["album_artist"], fields["artist"]...)
	}
	return fields
}

func observedFields(tags map[string][]string) map[string][]string {
	fields := make(map[string][]string)
	keys := make([]string, 0, len(tags))
	for key := range tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		values := tags[key]
		canonical := strings.ToUpper(strings.TrimSpace(key))
		var target string
		switch canonical {
		case "ALBUM":
			target = "album"
		case "TITLE", "TRACKTITLE":
			target = "title"
		case "ARTIST":
			target = "artist"
		case "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST":
			target = "album_artist"
		case "TRACK", "TRACKNUMBER", "TRACK NUMBER", "TRACK_NUMBER":
			target = "track_number"
		case "TRACKTOTAL", "TOTALTRACKS", "TRACK TOTAL", "TRACK_TOTAL":
			target = "track_total"
		case "DISC", "DISCNUMBER", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER":
			target = "disc_number"
		case "DISCTOTAL", "TOTALDISCS", "DISC TOTAL", "DISC_TOTAL":
			target = "disc_total"
		case "MUSICBRAINZ_ALBUMID", "MUSICBRAINZ ALBUM ID", "MUSICBRAINZ_RELEASEID", "MUSICBRAINZ_RELEASE_ID", "RELEASEMBID":
			target = "release_mbid"
		case "MUSICBRAINZ_TRACKID", "MUSICBRAINZ RECORDING ID", "MUSICBRAINZ_RECORDINGID", "MUSICBRAINZ_RECORDING_ID":
			target = "recording_mbid"
		default:
			continue
		}
		fields[target] = append(fields[target], values...)
	}
	return fields
}

func HasUsableText(values []string) bool {
	for _, value := range values {
		if textnorm.HasNonWhitespaceRune(value) {
			return true
		}
	}
	return false
}
