package persistence

import (
	"encoding/json"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// Encode initial provider-owned metadata on newly materialized artists only.
// Subsequent matching never replaces edits (including a cleared sort name).
func encodeMatchedArtistMetadata(metadata map[string]any, sortName, sourceField, providerKey string) ([]byte, error) {
	if metadata == nil {
		metadata = make(map[string]any)
	}
	if strings.TrimSpace(sortName) != "" {
		metadata["local_metadata"] = librarymetadata.Envelope{
			Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeArtist,
			Desired: map[string]librarymetadata.FieldValue{
				"sort_name": {
					State: librarymetadata.StateValue, Value: sortName, Authority: librarymetadata.AuthorityAutomatic,
					Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider, SourceField: sourceField, Reference: providerKey},
				},
			},
		}
	}
	return json.Marshal(metadata)
}
