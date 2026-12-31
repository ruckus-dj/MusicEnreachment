package musicbrainz

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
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

// DecodeManualPage is shared by capture, recovery and API projection.
// Only the incoming release picker requires an RFC variant and version 1–8.
func DecodeManualPage(kind string, raw json.RawMessage, incoming bool) (ManualPickerPage, error) {
	var source struct {
		ManualPickerPage
		Error         json.RawMessage `json:"error"`
		ReleaseCount  int             `json:"release-count"`
		ReleaseOffset int             `json:"release-offset"`
	}
	if json.Unmarshal(raw, &source) != nil || source.Error != nil {
		return ManualPickerPage{}, ErrInvalidResponse
	}
	page := source.ManualPickerPage
	page.Provider = "musicbrainz"
	if kind == "artist_release_browse" {
		page.Count, page.Offset = source.ReleaseCount, source.ReleaseOffset
	}
	if page.Count < 0 || page.Count > 1<<53-1 || page.Offset < 0 {
		return ManualPickerPage{}, ErrInvalidResponse
	}
	seen := make(SearchHits)
	switch kind {
	case "artist_search":
		if page.Artists == nil {
			return ManualPickerPage{}, ErrInvalidResponse
		}
		for _, artist := range *page.Artists {
			if !seen.Accept(artist.ID, artist.Name) || !validManualScore(artist.Score) {
				return ManualPickerPage{}, ErrInvalidResponse
			}
		}
		page.Releases = nil
	case "release_search", "artist_release_browse":
		if page.Releases == nil || kind == "release_search" && page.Offset > 0 && page.Count <= page.Offset {
			return ManualPickerPage{}, ErrInvalidResponse
		}
		for i := range *page.Releases {
			card := &(*page.Releases)[i]
			if kind == "artist_release_browse" {
				if !validMBID(card.ID) {
					return ManualPickerPage{}, ErrInvalidResponse
				}
			} else {
				if !seen.Accept(card.ID, card.Title) || !validManualScore(card.Score) {
					return ManualPickerPage{}, ErrInvalidResponse
				}
				if incoming {
					id, err := uuid.Parse(card.ID)
					if err != nil || id.Variant() != uuid.RFC4122 || id.Version() < 1 || id.Version() > 8 {
						return ManualPickerPage{}, ErrInvalidResponse
					}
				}
			}
			card.ID = strings.ToLower(card.ID)
		}
		page.Artists = nil
	default:
		return ManualPickerPage{}, ErrInvalidResponse
	}
	return page, nil
}

func validManualScore(score *int) bool {
	return score == nil || *score >= 0 && *score <= 100
}

type manualPickerKey struct{}

// WithManualPicker binds the consuming view to this delivery, including replay.
func WithManualPicker(ctx context.Context, incoming bool) context.Context {
	return context.WithValue(ctx, manualPickerKey{}, incoming)
}

func pickerResult(ctx context.Context, kind string, result SearchResult) (SearchResult, error) {
	incoming, ok := ctx.Value(manualPickerKey{}).(bool)
	if ok {
		if _, err := DecodeManualPage(kind, result.Raw, incoming); err != nil {
			return SearchResult{}, err
		}
	}
	return result, nil
}
