package musicbrainz

import (
	"strings"
	"testing"
)

func TestReleaseTrackIDIsEditionScoped(t *testing.T) {
	const release = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const other = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const track = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	id := ReleaseTrackID(release, track)
	if id != ReleaseTrackID(strings.ToUpper(release), strings.ToUpper(track)) {
		t.Fatal("MBID case changed identity")
	}
	if id == ReleaseTrackID(other, track) || id == ReleaseTrackID(track, release) {
		t.Fatal("distinct release/track pairs share an identity")
	}
}
