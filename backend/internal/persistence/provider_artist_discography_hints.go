package persistence

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// ArtistDiscographyReleaseHint contains release-level matching evidence from a
// proved artist browse page, not a fully hydrated release.
type ArtistDiscographyReleaseHint struct {
	ReleaseID      string   `json:"release_id"`
	Title          string   `json:"title"`
	Disambiguation string   `json:"disambiguation"`
	Date           string   `json:"date"`
	TrackCount     *int     `json:"track_count"`
	ArtistCredit   string   `json:"artist_credit"`
	ArtistCredits  []string `json:"artist_credits"`
	CatalogNumbers []string `json:"catalog_numbers"`
}

func decodeArtistDiscographyReleaseHint(raw json.RawMessage) (ArtistDiscographyReleaseHint, error) {
	var release struct {
		ID             string `json:"id"`
		Title          string `json:"title"`
		Disambiguation string `json:"disambiguation"`
		Date           string `json:"date"`
		TrackCount     *int   `json:"track-count"`
		ArtistCredit   []struct {
			Name       string `json:"name"`
			JoinPhrase string `json:"joinphrase"`
		} `json:"artist-credit"`
		LabelInfo []struct {
			CatalogNumber string `json:"catalog-number"`
		} `json:"label-info"`
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		return ArtistDiscographyReleaseHint{}, fmt.Errorf("decode release header: %w", err)
	}
	id, err := uuid.Parse(strings.TrimSpace(release.ID))
	if err != nil || id == uuid.Nil {
		return ArtistDiscographyReleaseHint{}, fmt.Errorf("release header has an invalid MusicBrainz identity")
	}
	if release.TrackCount != nil && *release.TrackCount < 0 {
		return ArtistDiscographyReleaseHint{}, fmt.Errorf("release header has a negative MusicBrainz track count")
	}
	var caption strings.Builder
	credits := make([]string, 0, len(release.ArtistCredit))
	for _, item := range release.ArtistCredit {
		if item.Name != "" {
			credits = append(credits, item.Name)
		}
		caption.WriteString(item.Name)
		caption.WriteString(item.JoinPhrase)
	}
	catalogNumbers := make([]string, 0, len(release.LabelInfo))
	for _, label := range release.LabelInfo {
		catalogNumbers = append(catalogNumbers, label.CatalogNumber)
	}
	return ArtistDiscographyReleaseHint{
		ReleaseID: id.String(), Title: release.Title, Disambiguation: release.Disambiguation,
		Date: release.Date, TrackCount: release.TrackCount, ArtistCredit: caption.String(),
		ArtistCredits: credits, CatalogNumbers: catalogNumbers,
	}, nil
}
