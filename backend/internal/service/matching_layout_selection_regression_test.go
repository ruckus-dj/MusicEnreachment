package service

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingLayoutFullAssignmentOutranksHigherScoringPartial(t *testing.T) {
	t.Parallel()

	const members, floor = 4, 70
	rows := make([]*matchingLayoutRow, members)
	for i := range rows {
		edges := []matchingLayoutEdge{{position: i, score: floor, qualifying: true}}
		if i+1 < members {
			edges = append(edges, matchingLayoutEdge{position: i + 1, score: 100, qualifying: true})
		}
		byPosition := make(map[int]matchingLayoutEdge, len(edges))
		for _, edge := range edges {
			byPosition[edge.position] = edge
		}
		rows[i] = &matchingLayoutRow{edges: edges, edgeByPosition: byPosition}
	}
	choices, score, full := matchingLayoutHungarianAssignment(t.Context(), rows, members, true, -1, -1)
	if !full || score != members*floor || !slices.Equal(choices, []int{0, 1, 2, 3}) {
		t.Fatalf("must retain the only full assignment, got %v, %d, %t", choices, score, full)
	}
}

func TestSelectMatchingLayoutRequiresEveryMemberInLargeGroup(t *testing.T) {
	t.Parallel()

	const members = 21
	root := uuid.New()
	release := catalogdb.MatchingRelease{ProviderKey: "edition", Complete: true}
	input := MatchingGroupEvaluationInput{}
	for i := 0; i < members; i++ {
		file := domain.MediaVariantID{byte(i), byte(i >> 8)}
		input.Members = append(input.Members, persistence.IncomingMatchMemberFence{FileMemberID: file})
		input.Files = append(input.Files, IncomingFile{
			VariantID: file,
			Locations: []IncomingLocation{{RootID: root, RelativePath: fmt.Sprintf("album/%02d.flac", i)}},
		})
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			ID: uuid.New(), Medium: 0, Position: i,
		})
		edge := experimentLayoutEdge(file, release.ProviderKey, 0, i, 0.9, 0.9)
		edge.AssignmentScore.Factors = []matching.MatchingFactor{{
			Component: matching.MatchingRecordingTitle, State: matching.MatchingFactorAvailable, Value: 0.9,
		}}
		input.Inputs = append(input.Inputs, edge)
	}
	input.ReleaseLayouts = []catalogdb.MatchingRelease{release}

	selected, err := SelectMatchingLayout(t.Context(), input, 0.7)
	if err != nil {
		t.Fatal(err)
	}
	if selected.Status != MatchingLayoutSelectionSelected || selected.ReleaseID != release.ProviderKey ||
		len(selected.Choices) != members {
		t.Fatalf("complete layout was not selected: %+v", selected)
	}
	for i, member := range input.Members {
		want := fmt.Sprintf("edition/0/%d", i)
		if selected.Choices[member.FileMemberID.String()] != want {
			t.Fatalf("member %s choice = %q, want %q", member.FileMemberID, selected.Choices[member.FileMemberID.String()], want)
		}
	}

	input.ReleaseLayouts[0].Tracks = release.Tracks[:members-1]
	input.Inputs = input.Inputs[:members-1]
	partial, err := SelectMatchingLayout(t.Context(), input, 0.7)
	if err != nil {
		t.Fatal(err)
	}
	if partial.Status != MatchingLayoutSelectionNone || len(partial.Choices) != 0 {
		t.Fatalf("incomplete layout must not produce a partial assignment: %+v", partial)
	}
}
