package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// CanonicalHeaders projects direct canonical cards, not browse
// summaries. In particular, only a complete normalized track collection is a
// known position count.
func CanonicalHeaders(entities []persistence.MatchingCanonicalEntity) ([]MatchingReleaseHeader, error) {
	headers := make([]MatchingReleaseHeader, 0, len(entities))
	for _, entity := range entities {
		if entity.Ref.Kind != "release" || entity.Ref.ContentRevision <= 0 {
			return nil, fmt.Errorf("invalid canonical release reference")
		}
		id, err := CanonicalMBID(entity.Ref.MBID)
		if err != nil || id == uuid.Nil.String() {
			return nil, fmt.Errorf("invalid canonical release identity %q", entity.Ref.MBID)
		}
		header, err := matchingCanonicalReleaseHeader(id, entity.Fields)
		if err != nil {
			return nil, err
		}
		headers = append(headers, header)
	}
	return headers, nil
}

func matchingCanonicalReleaseHeader(id string, payload json.RawMessage) (MatchingReleaseHeader, error) {
	fields, err := matchingCanonicalFields(payload)
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q: %w", id, err)
	}
	// Exclude even malformed browse counts; they are not direct evidence.
	delete(fields, "track-count")
	directFields, err := json.Marshal(fields)
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("encode canonical release %q: %w", id, err)
	}
	var release ReleaseHeader
	if err := json.Unmarshal(directFields, &release); err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("decode canonical release %q: %w", id, err)
	}
	if strings.TrimSpace(release.Title) == "" {
		return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q is missing its title", id)
	}
	release.ID = id
	// Count only the accepted direct collection, not an external count hint.
	if raw, ok := fields["normalized_tracks"]; ok {
		var tracks []json.RawMessage
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &tracks) != nil {
			return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q has invalid normalized tracks", id)
		}
		for _, track := range tracks {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(track, &object); err != nil || object == nil {
				return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q has invalid normalized track", id)
			}
		}
		count := len(tracks)
		release.TrackCount = &count
	}
	header, err := release.ShortlistHeader()
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q: %w", id, err)
	}
	return header, nil
}

func ArtistName(entity persistence.MatchingCanonicalEntity) (string, error) {
	if entity.Ref.Kind != "artist" || entity.Ref.ContentRevision <= 0 {
		return "", fmt.Errorf("invalid canonical artist reference")
	}
	id, err := CanonicalMBID(entity.Ref.MBID)
	if err != nil || id == uuid.Nil.String() {
		return "", fmt.Errorf("invalid canonical artist identity %q", entity.Ref.MBID)
	}
	fields, err := matchingCanonicalFields(entity.Fields)
	if err != nil {
		return "", fmt.Errorf("canonical artist: %w", err)
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil || strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("canonical artist is missing its name")
	}
	return name, nil
}

func matchingCanonicalFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode fields: %w", err)
	}
	if fields == nil {
		return nil, fmt.Errorf("fields are not an object")
	}
	return fields, nil
}

// ReleaseHeader is the release entity shared by artist
// browse, release search, and the releases nested under a recording hit.
// Nested media may contain only the medium on which the recording was found.
// Only a release-level track-count is a usable total.
type ReleaseHeader struct {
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

func (release ReleaseHeader) ShortlistHeader() (MatchingReleaseHeader, error) {
	id, err := CanonicalMBID(release.ID)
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
			ID: id, Title: domain.ReleaseTitle(release.Title, release.Disambiguation), Disambiguation: release.Disambiguation, Date: release.Date,
			ArtistCredit: caption.String(), ArtistCredits: credits, CatalogNumbers: catalogNumbers,
		},
		PositionCount: count,
	}, nil
}

// ValidateHeaderKeys requires the release header projection to
// cover exactly the manifest's accepted release identities. Neither side may
// silently drop a nested recording release or invent an extra release.
func ValidateHeaderKeys(manifestIDs []string, headers []MatchingReleaseHeader) error {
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

func CanonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("JSON has trailing data")
	}
	return json.Marshal(value)
}
