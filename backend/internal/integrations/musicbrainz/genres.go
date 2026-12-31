package musicbrainz

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

var errZeroGenreID = fmt.Errorf("%w: zero genre id", ErrInvalidResponse)

// DecodeGenres reads the exact fields used by publication. Missing and null
// are distinct from an observed empty list. A card may repeat a genre.
func DecodeGenres(raw json.RawMessage) ([]Genre, error) {
	if isMissingOrNull(raw) {
		return nil, nil
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil, ErrInvalidResponse
	}
	genres := make([]Genre, 0, len(entries))
	for _, entry := range entries {
		var fields map[string]json.RawMessage
		var id, name string
		if json.Unmarshal(entry, &fields) != nil || unmarshalString(fields["id"], &id) != nil {
			continue
		}
		parsed, err := domain.ParseUUID(id)
		if err != nil {
			continue
		}
		if parsed == uuid.Nil {
			return nil, errZeroGenreID
		}
		if unmarshalString(fields["name"], &name) != nil || strings.TrimSpace(name) == "" {
			continue
		}
		genres = append(genres, Genre{ID: parsed.String(), Name: name})
	}
	// Inspect every entry for a zero ID even after a malformed entry, but
	// never publish the valid subset of a malformed genre list.
	if len(genres) != len(entries) {
		return nil, ErrInvalidResponse
	}
	return genres, nil
}
