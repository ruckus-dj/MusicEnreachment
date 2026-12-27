package persistence

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

func TestCatalogPreviewAlbum(t *testing.T) {
	current, candidate := uuid.New(), uuid.New()
	base := catalogPreviewRow{
		ReleaseID: uuid.New(), CurrentID: current, CurrentCode: "local",
		CandidateID: candidate, CandidateCode: "musicbrainz",
		PinnedPositions: 1, Covered: 3, Total: 3,
	}
	for _, tc := range []struct {
		reason string
		adjust func(*catalogPreviewRow)
	}{
		{"review", func(r *catalogPreviewRow) { r.Review, r.Fixed = true, true }},
		{"fixed", func(r *catalogPreviewRow) { r.Fixed = true }},
		{"unavailable", func(r *catalogPreviewRow) { r.CandidateID = uuid.Nil }},
		{"same", func(r *catalogPreviewRow) { r.CandidateID = current }},
		{"partial", func(r *catalogPreviewRow) { r.Covered-- }},
		{"change", func(*catalogPreviewRow) {}},
	} {
		row := base
		tc.adjust(&row)
		got := row.album()
		if got.Reason != tc.reason || got.ReleaseID != base.ReleaseID || got.PinnedPositions != 1 ||
			got.Current == nil || got.Current.ProviderReleaseID != current {
			t.Fatalf("want %s with saved edition and position pin, got %+v", tc.reason, got)
		}
		if tc.reason == "partial" || tc.reason == "change" {
			if got.Proposed == nil || got.Proposed.ProviderReleaseID != candidate || got.Coverage == nil ||
				got.Coverage.Covered != row.Covered || got.Coverage.Total != row.Total {
				t.Fatalf("%s: proposed=%+v coverage=%+v", tc.reason, got.Proposed, got.Coverage)
			}
		} else if got.Proposed != nil || got.Coverage != nil {
			t.Fatalf("%s: unexpected proposal or coverage", tc.reason)
		}
	}

	// Discovery may promote only the first catalog, even if the second
	// is disabled. Preview alone can propose a lower enabled alternative.
	for _, order := range [][]CatalogPolicy{
		{{Code: "musicbrainz", Enabled: true}, {Code: "local"}},
		{{Code: "local", Enabled: true}, {Code: "musicbrainz"}},
	} {
		higher, lower := order[0].Code, order[1].Code
		if !publishedCatalogPreferred(order, lower, higher) || publishedCatalogPreferred(order, higher, higher) {
			t.Fatalf("unexpected automatic preference for %v", order)
		}
		order[0].Enabled, order[1].Enabled = false, true
		if publishedCatalogPreferred(order, lower, higher) || publishedCatalogPreferred(order, higher, lower) {
			t.Fatalf("disabled catalog changed automatic preference for %v", order)
		}
	}
	first, second := uuid.New(), uuid.New()
	positions := []publishedCatalogPosition{{PositionID: first, TrackID: uuid.New()}, {PositionID: second, TrackID: uuid.New()}}
	tracks := map[uuid.UUID]uuid.UUID{first: positions[0].TrackID}
	check := func(want ...uuid.UUID) {
		t.Helper()
		if lost := uncoveredPublishedPositions(positions, tracks); !slices.Equal(lost, want) {
			t.Fatalf("uncovered positions = %v, want %v", lost, want)
		}
	}
	check(second) // An old link without a passing pair is insufficient.
	tracks[second] = uuid.New()
	check(second) // Occupied by a different track.
	tracks[second] = positions[1].TrackID
	check()
	secondTrack := positions[1].TrackID
	positions[1].TrackID, tracks[second] = tracks[first], tracks[first]
	check(first, second)
	tracks[second] = secondTrack
	positions[0].Overridden = true
	positions[1].TrackID = uuid.Nil
	check(first, second)
}

func TestCatalogManualTags(t *testing.T) {
	id := uuid.New()
	current := &LibraryPublicationCurrent{Metadata: PublicationCommitMetadata{Tags: map[string][]string{"MUSICBRAINZ_ALBUMID": {id.String()}}}}
	first := &LibraryFirstPublicationContext{
		Library:       &LibraryPublicationContext{Current: current},
		providerFacts: &firstPublicationProviderFacts{ReleaseID: &id},
	}
	value := func(v any) librarymetadata.FieldValue {
		return librarymetadata.ManualFieldValue(librarymetadata.StateValue, v, true)
	}
	for _, tc := range []struct {
		name  string
		field librarymetadata.FieldValue
		tags  map[string][]string
		ok    bool
	}{
		{"label", value([]string{"B", "A"}), map[string][]string{"LABEL": {"B", "A"}}, true},
		{"label", value([]string{"B", "A"}), map[string][]string{"LABEL": {"A", "B"}}, false},
		{"label", resolutionExplicitEmpty(), map[string][]string{"LABEL": {"B"}}, false},
		{"artist_credit", resolutionExplicitEmpty(), map[string][]string{"ALBUMARTIST": {}}, true},
		{"artist_credit", resolutionExplicitEmpty(), map[string][]string{"ALBUMARTISTS": {"B"}}, false},
		{"content_advisory", value("explicit"), map[string][]string{"ITUNESADVISORY": {"1"}}, true},
		{"content_advisory", value("clean"), map[string][]string{"ITUNESADVISORY": {"1"}}, false},
		{"release_mbid", value(id.String()), map[string][]string{"MUSICBRAINZ_ALBUMID": {id.String()}}, true},
		{"release_mbid", resolutionExplicitEmpty(), map[string][]string{}, true},
	} {
		first.Metadata.Release.Envelope = resolutionEnvelope(librarymetadata.ScopeRelease, map[string]librarymetadata.FieldValue{tc.name: tc.field})
		if catalogManualFieldsPreserved(first, false, tc.tags) != tc.ok {
			t.Fatalf("unexpected decision for %s and %v", tc.name, tc.tags)
		}
	}
}
