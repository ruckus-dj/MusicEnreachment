package tagencoding

import (
	"encoding/json"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// CatalogTags projects the saved report onto the raw observation.
func CatalogTags(member domain.CatalogMember) (map[string][]string, error) {
	var tags map[string][]string
	if err := json.Unmarshal(member.Tags, &tags); err != nil {
		return nil, fmt.Errorf("decode captured matching tags: %w", err)
	}
	effective, _, err := ProjectSaved(tags, member.TagEncoding)
	return effective, err
}
