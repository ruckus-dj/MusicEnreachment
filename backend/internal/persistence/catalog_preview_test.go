package persistence

import (
	"testing"

	"github.com/google/uuid"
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
}
