package catalog

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// ManualPickerPage returns only the collection requested, including an empty
// array for a successful search with no hits.
type ManualPickerPage struct {
	Provider string               `json:"provider"`
	Count    int                  `json:"count"`
	Offset   int                  `json:"offset"`
	Artists  *[]ManualArtistCard  `json:"artists,omitempty"`
	Releases *[]ManualReleaseCard `json:"releases,omitempty"`
}

type ManualArtistCard struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Disambiguation string `json:"disambiguation,omitempty"`
	Country        string `json:"country,omitempty"`
	Score          *int   `json:"score,omitempty"`
}

type ManualReleaseCard struct {
	ID             string               `json:"id"`
	Title          string               `json:"title"`
	URL            string               `json:"url"`
	Disambiguation string               `json:"disambiguation,omitempty"`
	Date           string               `json:"date,omitempty"`
	Country        string               `json:"country,omitempty"`
	Score          *int                 `json:"score,omitempty"`
	TrackCount     *int                 `json:"track-count,omitempty"`
	ArtistCredit   []ManualArtistCredit `json:"artist-credit,omitempty"`
	ReleaseGroup   *ManualReleaseGroup  `json:"release-group,omitempty"`
	Media          []ManualMedium       `json:"media,omitempty"`
	Labels         []ManualLabelInfo    `json:"label-info,omitempty"`
}

type ManualArtistCredit struct {
	Name       string            `json:"name,omitempty"`
	JoinPhrase string            `json:"joinphrase,omitempty"`
	Artist     *ManualArtistCard `json:"artist,omitempty"`
}

type ManualReleaseGroup struct {
	Title string `json:"title"`
}

type ManualMedium struct {
	Format     string `json:"format,omitempty"`
	TrackCount *int   `json:"track-count,omitempty"`
}

type ManualLabelInfo struct {
	CatalogNumber string       `json:"catalog-number,omitempty"`
	Label         *ManualLabel `json:"label,omitempty"`
}

type ManualLabel struct {
	Name string `json:"name"`
}

func ManualPage(kind string, raw json.RawMessage) (ManualPickerPage, error) {
	var source struct {
		ManualPickerPage
		ReleaseCount  int `json:"release-count"`
		ReleaseOffset int `json:"release-offset"`
	}
	if err := json.Unmarshal(raw, &source); err != nil {
		return ManualPickerPage{}, err
	}
	page := source.ManualPickerPage
	page.Provider = "musicbrainz"
	if kind == "artist_search" {
		if page.Artists == nil {
			return ManualPickerPage{}, errors.New("missing MusicBrainz artist page")
		}
		for _, artist := range *page.Artists {
			if !ValidMBID(artist.ID) {
				return ManualPickerPage{}, errors.New("invalid MusicBrainz artist key")
			}
		}
		page.Releases = nil
		return page, nil
	}
	if kind == "artist_release_browse" {
		page.Count, page.Offset = source.ReleaseCount, source.ReleaseOffset
	}
	page.Artists = nil
	if page.Releases == nil {
		return ManualPickerPage{}, errors.New("missing MusicBrainz release page")
	}
	for i := range *page.Releases {
		card := &(*page.Releases)[i]
		if !ValidMBID(card.ID) {
			return ManualPickerPage{}, errors.New("invalid MusicBrainz release key")
		}
		card.ID = strings.ToLower(card.ID)
		card.URL = ReleaseURLPrefix + card.ID
		card.Title = domain.ReleaseTitle(card.Title, card.Disambiguation)
	}
	return page, nil
}
