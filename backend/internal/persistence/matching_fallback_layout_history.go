package persistence

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func fallbackLayoutProjectionValues(snapshot ProviderMatchingSnapshot) ([]byte, error) {
	snapshot.Releases = slices.Clone(snapshot.Releases)
	snapshot.ProjectionEntities = slices.Clone(snapshot.ProjectionEntities)
	for i := range snapshot.Releases {
		release := &snapshot.Releases[i]
		release.FetchOrder = 0
		release.RawSource = nil
		release.FieldEvidence = maps.Clone(release.FieldEvidence)
		release.Credits = slices.Clone(release.Credits)
		release.Tracks = slices.Clone(release.Tracks)
		omitFallbackLayoutFieldFetchOrder(release.FieldEvidence)
		for j := range release.Credits {
			release.Credits[j].FetchOrder = 0
		}
		for j := range release.Tracks {
			release.Tracks[j].FetchOrder = 0
		}
	}
	for i := range snapshot.ProjectionEntities {
		entity := &snapshot.ProjectionEntities[i]
		entity.FetchOrder = 0
		entity.RawSource = nil
		if len(entity.FieldEvidence) == 0 {
			continue
		}
		var fields map[string]catalogdb.FieldEvidence
		if err := json.Unmarshal(entity.FieldEvidence, &fields); err != nil {
			return nil, err
		}
		omitFallbackLayoutFieldFetchOrder(fields)
		normalized, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		entity.FieldEvidence = normalized
	}
	encoded, err := json.Marshal(struct {
		Releases []catalogdb.MatchingRelease
		Entities []MatchingProjectionEntity
	}{snapshot.Releases, snapshot.ProjectionEntities})
	if err != nil {
		return nil, err
	}
	return canonicalMatchingJSON(encoded)
}

func omitFallbackLayoutFieldFetchOrder(fields map[string]catalogdb.FieldEvidence) {
	for name, evidence := range fields {
		evidence.FetchOrder = 0
		fields[name] = evidence
	}
}
