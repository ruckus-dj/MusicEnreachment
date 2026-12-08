package service

import (
	"fmt"
	"strings"
)

// musicBrainzMatchingReleaseHeader is the release entity shared by artist
// browse, release search, and the releases nested under a recording hit.
// Nested media may contain only the medium on which the recording was found.
// Only a release-level track-count is a usable total.
type musicBrainzMatchingReleaseHeader struct {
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

func (release musicBrainzMatchingReleaseHeader) shortlistHeader() (MatchingReleaseHeader, error) {
	id, err := canonicalMBID(release.ID)
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("release header has an invalid MusicBrainz identity")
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
	count := release.TrackCount
	if count != nil && *count < 0 {
		return MatchingReleaseHeader{}, fmt.Errorf("release header has a negative MusicBrainz track count")
	}
	return MatchingReleaseHeader{
		MatchingRetrievalCandidate: MatchingRetrievalCandidate{
			ID: id, Title: release.Title, Disambiguation: release.Disambiguation, Date: release.Date,
			ArtistCredit: caption.String(), ArtistCredits: credits, CatalogNumbers: catalogNumbers,
		},
		PositionCount: count,
	}, nil
}

// validateMatchingSearchHeaderKeys requires the release header projection to
// cover exactly the manifest's accepted release identities. Neither side may
// silently drop a nested recording release or invent an extra release.
func validateMatchingSearchHeaderKeys(manifestIDs []string, headers []MatchingReleaseHeader) error {
	accepted := make(map[string]struct{}, len(manifestIDs))
	for _, id := range manifestIDs {
		accepted[id] = struct{}{}
	}
	if len(accepted) != len(manifestIDs) || len(accepted) != len(headers) {
		return fmt.Errorf("accepted fallback search headers do not match its release identities")
	}
	for _, header := range headers {
		if _, ok := accepted[header.ID]; !ok {
			return fmt.Errorf("accepted fallback search headers do not match its release identities")
		}
		delete(accepted, header.ID)
	}
	return nil
}
