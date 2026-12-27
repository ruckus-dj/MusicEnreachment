package catalog

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestParseRematchTarget(t *testing.T) {
	const key = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const base = "https://example.test/music"
	const page = base + "/release/" + key
	for _, input := range []string{
		" " + strings.ToUpper(key) + " ",
		ReleaseURLPrefix + key,
		page,
		"https://EXAMPLE.test:443/music/release/" + strings.ToUpper(key),
	} {
		if got, err := ParseRematchTarget(input, base+"/"); err != nil || got.String() != key {
			t.Errorf("ParseRematchTarget(%q) = %s, %v", input, got, err)
		}
	}
	const local = "http://example.test:5000"
	if got, err := ParseRematchTarget(local+"/release/"+key, local); err != nil || got.String() != key {
		t.Errorf("configured HTTP site = %s, %v", got, err)
	}
	for _, input := range []string{
		"", uuid.Nil.String(), strings.ReplaceAll(key, "-", ""), "urn:uuid:" + key,
		"http://musicbrainz.org/release/" + key,
		"https://evil.test/music/release/" + key,
		"https://example.test:444/music/release/" + key,
		"http://example.test/music/release/" + key,
		"https://user@example.test/music/release/" + key,
		"https://example.test/release/" + key,
		base + "/release-group/" + key, base + "/artist/" + key,
		base + "/../music/release/" + key, base + "%2Frelease/" + key,
		base + "/release/" + uuid.Nil.String(), base + "/release/" + ReleaseURLPrefix + key,
		page + "/", page + "?x=1", page + "#fragment", page + "?", page + "#",
	} {
		if got, err := ParseRematchTarget(input, base); err == nil {
			t.Errorf("ParseRematchTarget(%q) accepted %s", input, got)
		}
	}
}
