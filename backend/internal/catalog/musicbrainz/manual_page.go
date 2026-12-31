package catalog

import (
	"encoding/json"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

type ManualPickerPage = musicbrainz.ManualPickerPage

func ManualPage(kind string, raw json.RawMessage, incoming bool) (ManualPickerPage, error) {
	page, err := musicbrainz.DecodeManualPage(kind, raw, incoming)
	if err != nil || page.Releases == nil {
		return page, err
	}
	for i := range *page.Releases {
		card := &(*page.Releases)[i]
		card.URL = ReleaseURLPrefix + card.ID
		card.Title = domain.ReleaseTitle(card.Title, card.Disambiguation)
	}
	return page, nil
}
