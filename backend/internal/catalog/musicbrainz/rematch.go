package catalog

import (
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

// ParseRematchTarget extracts only a release key. Never use the submitted URL
// as a provider endpoint or normalize away extra path segments.
func ParseRematchTarget(value, website string) (uuid.UUID, error) {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, ":") {
		return parseSelectedID(value, ReleaseURLPrefix)
	}
	page, err := url.Parse(value)
	if err != nil || page.User != nil || page.Hostname() == "" || strings.ContainsAny(value, "?#\\") {
		return uuid.Nil, errInvalidManualQuery
	}
	for _, base := range []string{musicbrainz.OfficialWebsite, strings.TrimSpace(website)} {
		if musicbrainz.ValidateWebsiteBaseURL(base) != nil {
			continue
		}
		root, err := url.Parse(base)
		if err != nil || page.Scheme != root.Scheme || rematchHost(page) != rematchHost(root) {
			continue
		}
		prefix := strings.TrimRight(root.EscapedPath(), "/") + "/release/"
		if key, ok := strings.CutPrefix(page.EscapedPath(), prefix); ok && len(key) == 36 {
			return parseSelectedID(key, ReleaseURLPrefix)
		}
	}
	return uuid.Nil, errInvalidManualQuery
}

func rematchHost(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" {
		return strings.TrimSuffix(host, ":443")
	}
	return strings.TrimSuffix(host, ":80")
}
