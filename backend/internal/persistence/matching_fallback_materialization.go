package persistence

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type fallbackConverter func(ProviderMatchingSnapshot, string, []FrozenTrackAssignment, fallbackEntities) (FrozenMaterialization, error)

type fallbackMaterializationPass struct {
	convert fallbackConverter
	last    map[string]fallbackMaterialization
}

type fallbackMaterialization struct {
	source   ProviderSource
	revision string
	release  *catalogdb.MatchingRelease
	entities fallbackEntities
	value    FrozenMaterialization
}

func newFallbackMaterializationPass(convert fallbackConverter) *fallbackMaterializationPass {
	return &fallbackMaterializationPass{convert: convert, last: make(map[string]fallbackMaterialization)}
}

// The pass borrows immutable stage inputs. Artist and single-stage reads use
// the same converter without retaining any results.
func (pass *fallbackMaterializationPass) forStage(snapshot ProviderMatchingSnapshot) func(int) (FrozenMaterialization, error) {
	var entities fallbackEntities
	if pass != nil {
		entities = indexFallbackEntities(snapshot.ProjectionEntities)
	}
	return func(i int) (FrozenMaterialization, error) {
		release := &snapshot.Releases[i]
		if pass != nil {
			if prev, ok := pass.last[release.ProviderKey]; ok && prev.matches(snapshot, release, entities) {
				return cloneFallbackMaterialization(prev.value), nil
			}
		}
		assignments := make([]FrozenTrackAssignment, 0, len(release.Tracks))
		for _, track := range release.Tracks {
			assignments = append(assignments, FrozenTrackAssignment{
				ProviderTrackID: track.ID, ProviderReleaseID: release.ID, ReleaseKey: release.ProviderKey,
				RecordingKey: track.RecordingProviderKey, Medium: track.Medium, Position: track.Position,
			})
		}
		if pass == nil {
			return acceptedProjectionToMaterialization(snapshot, release.ProviderKey, assignments)
		}
		value, err := pass.convert(snapshot, release.ProviderKey, assignments, entities)
		if err != nil {
			return value, err
		}
		pass.last[release.ProviderKey] = fallbackMaterialization{
			source: snapshot.Source, revision: snapshot.AcceptedProjectionRevision,
			release: release, entities: entities, value: value,
		}
		return cloneFallbackMaterialization(value), nil
	}
}

// Use the same equivalence classes as strings.EqualFold, including non-ASCII keys.
func fallbackFold(key string) string {
	return strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII {
			return unicode.ToUpper(r)
		}
		first := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			first = min(first, next)
		}
		return first
	}, key)
}

type fallbackEntities map[[2]string]*MatchingProjectionEntity

func (index fallbackEntities) lookup(rows []MatchingProjectionEntity, kind, key string) *MatchingProjectionEntity {
	if index == nil {
		entity, _ := findProjectionEntity(rows, kind, key)
		return entity
	}
	return index[[2]string{kind, fallbackFold(key)}]
}

func indexFallbackEntities(rows []MatchingProjectionEntity) fallbackEntities {
	index := make(fallbackEntities, len(rows))
	for i := range rows {
		key := [2]string{rows[i].Kind, fallbackFold(rows[i].ProviderKey)}
		if _, exists := index[key]; exists {
			index[key] = nil // Ambiguous, distinct from absent.
		} else {
			index[key] = &rows[i]
		}
	}
	return index
}

func (prev *fallbackMaterialization) matches(snapshot ProviderMatchingSnapshot, release *catalogdb.MatchingRelease, entities fallbackEntities) bool {
	if prev.source.ID != snapshot.Source.ID || prev.source.ProviderID != snapshot.Source.ProviderID ||
		prev.source.ConfigurationIdentity != snapshot.Source.ConfigurationIdentity ||
		prev.revision != snapshot.AcceptedProjectionRevision || !reflect.DeepEqual(prev.release, release) {
		return false
	}
	// Let the converter report duplicate selections in the original order.
	for i := range snapshot.Releases {
		other := &snapshot.Releases[i]
		if other != release && strings.EqualFold(other.ProviderKey, release.ProviderKey) {
			return false
		}
	}
	same := func(kind, key string) bool {
		k := [2]string{kind, fallbackFold(key)}
		a, found := prev.entities[k]
		b, present := entities[k]
		return found == present && reflect.DeepEqual(a, b)
	}
	// Equal release and recording inputs fix the credit lists. Artist
	// lookups enrich names and evidence but never rewrite the lookup keys.
	sameArtists := func(credits []FrozenArtistCredit) bool {
		for _, credit := range credits {
			if !same("artist", credit.ArtistProviderKey) {
				return false
			}
		}
		return true
	}
	if !sameArtists(prev.value.Release.Credits) {
		return false
	}
	for _, track := range prev.value.Tracks {
		if !same("recording", track.RecordingProviderKey) || !sameArtists(track.RecordingCredits) || !sameArtists(track.Credits) {
			return false
		}
	}
	return true
}

func cloneFallbackMaterialization(value FrozenMaterialization) FrozenMaterialization {
	credits := func(src []FrozenArtistCredit) []FrozenArtistCredit {
		dst := slices.Clone(src)
		for i := range dst {
			dst[i].ArtistNameSource = copyTransitionValue(dst[i].ArtistNameSource)
			dst[i].Source = copyTransitionValue(dst[i].Source)
		}
		return dst
	}
	value.Release.Fields = slices.Clone(value.Release.Fields)
	value.Release.FieldSources = maps.Clone(value.Release.FieldSources)
	value.Release.Credits = credits(value.Release.Credits)
	value.Tracks = slices.Clone(value.Tracks)
	for i := range value.Tracks {
		t := &value.Tracks[i]
		t.TrackLengthMS = copyTransitionValue(t.TrackLengthMS)
		t.RecordingTitleSource = copyTransitionValue(t.RecordingTitleSource)
		t.RecordingCreditSource = copyTransitionValue(t.RecordingCreditSource)
		t.TitleSource = copyTransitionValue(t.TitleSource)
		t.CreditSource = copyTransitionValue(t.CreditSource)
		t.RecordingCredits = credits(t.RecordingCredits)
		t.Credits = credits(t.Credits)
	}
	return value
}
