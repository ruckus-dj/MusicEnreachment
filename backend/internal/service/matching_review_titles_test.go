package service

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingReviewRefreshesReleaseTitles(t *testing.T) {
	id := uuid.New()
	saved := reviewProposalRelease{ProviderReleaseID: id, ReleaseID: "edition", Title: "Album"}
	proposal := reviewProposal{SelectedRelease: &saved, Releases: []reviewProposalRelease{saved}}
	review := MatchingReview{ProposalAvailable: true, Releases: []MatchingReviewRelease{{Title: "Album"}}}
	graph := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{
		{ID: id, ProviderKey: "another", Name: "Wrong"},
		{ID: id, ProviderKey: "edition", Name: "Album (CD)"},
	}}
	if err := review.refreshReleaseTitles(&proposal, graph); err != nil {
		t.Fatal(err)
	}
	var got reviewProposal
	if err := json.Unmarshal(review.Proposal, &got); err != nil || got.SelectedRelease == nil || got.SelectedRelease.Title != "Album (CD)" || got.Releases[0].Title != "Album (CD)" || review.Releases[0].Title != "Album (CD)" {
		t.Fatalf("displayed proposal %s, error %v", review.Proposal, err)
	}
}
