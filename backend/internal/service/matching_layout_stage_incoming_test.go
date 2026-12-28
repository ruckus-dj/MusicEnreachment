package service

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func matchingLayoutIncomingCapture(id domain.MediaVariantID, root uuid.UUID, position int) persistence.IncomingGroupingCapture {
	analysisID := uuid.New()
	return persistence.IncomingGroupingCapture{
		VariantID: &id, WorkID: uuid.New(), LocationID: uuid.New(), RootID: root,
		CaptureAnalysisID: &analysisID, Ready: true, Fingerprint: new("fp"),
		RelativePath: fmt.Sprintf("%s.flac", id), ConfiguredPath: "/music", InventoryPath: "/music",
		Mtime: time.Unix(1, 0),
		Tags: json.RawMessage(fmt.Sprintf(
			`{"ALBUM":["Album"],"ALBUMARTIST":["Artist"],"ARTIST":["Artist"],"TITLE":["Track %d"],"TRACKNUMBER":["%d"]}`,
			position, position,
		)),
		ProbeResult: json.RawMessage(`{"format":{"duration":"200"},"streams":[{"codec_type":"audio","duration":"200"}]}`),
	}
}

func matchingLayoutIncomingRelease(key string, positions int, fields string) catalogdb.MatchingRelease {
	release := catalogdb.MatchingRelease{
		ID: uuid.New(), ProviderKey: key, Name: "Album", Complete: true,
		Credits: []catalogdb.MatchingReleaseCredit{{Position: 0, Name: "Artist"}},
		Fields:  json.RawMessage(fields),
	}
	for position := 0; position < positions; position++ {
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			ID: uuid.New(), Medium: 0, Position: position, DisplayedNumber: fmt.Sprintf("%d", position+1),
			RecordingProviderKey: fmt.Sprintf("%s-recording-%d", key, position), RecordingTitle: fmt.Sprintf("Track %d", position+1),
		})
	}
	return release
}

func TestCatalogThresholdAndManualPreview(t *testing.T) {
	root := uuid.New()
	captures := []persistence.IncomingGroupingCapture{
		matchingLayoutIncomingCapture(domain.MediaVariantID{1}, root, 1),
		matchingLayoutIncomingCapture(domain.MediaVariantID{2}, root, 2),
	}
	captures[1].Tags = json.RawMessage(`{"TITLE":["ZZZZZZZ"]}`)
	edition := matchingLayoutIncomingRelease("edition", 2, "{}")
	candidates, err := (catalog.Candidates{Shortlist: []string{edition.ProviderKey}, Layouts: []catalogdb.MatchingRelease{edition}}).Restore(uuid.New(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := CalculateMatchingLayoutStage(t.Context(), captures, candidates, nil, .7)
	if err != nil || len(stage.Assignments) != 1 || stage.Assignments[0].FileMemberID != *captures[0].VariantID {
		t.Fatalf("partial edition: %+v, %v", stage, err)
	}
	stage, err = CalculateMatchingLayoutStage(t.Context(), captures, candidates, nil, 1)
	if err != nil || stage.ProviderReleaseID != nil {
		t.Fatalf("album below threshold: %+v, %v", stage, err)
	}
	stage, edges, err := calculateMatchingLayout(t.Context(), captures, candidates, matchingScoringOptions{threshold: 1, manual: true}, true)
	if err != nil || len(stage.Assignments) != 1 || len(edges) != 4 || stage.Decision.Score >= 1 {
		t.Fatalf("manual preview: %+v, %v", stage, err)
	}

	// Both tracks match, but the album title and album artist disagree.
	for i := range captures {
		captures[i].Tags = json.RawMessage(fmt.Sprintf(
			`{"TITLE":["Track %d"],"TRACKNUMBER":["%d"],"ARTIST":["Artist"],"ALBUM":["ZZZZ"],"ALBUMARTIST":["ZZZZ"]}`, i+1, i+1,
		))
	}
	stage, edges, err = calculateMatchingLayout(t.Context(), captures, candidates, matchingScoringOptions{threshold: .7}, true)
	if err != nil || stage.Decision.Status != MatchingLayoutSelectionNone || stage.ProviderReleaseID != nil || len(stage.Assignments) != 0 {
		t.Fatalf("edition below .7: %+v, %v", stage, err)
	}
	qualified := 0
	for _, edge := range edges {
		if edge.suggested && edge.AssignmentScore.Confidence >= .7 && edge.ReleaseScore.Confidence < .7 {
			qualified++
		}
	}
	if qualified != 2 {
		t.Fatalf("expected two qualifying pairs below the edition threshold: %+v", edges)
	}
}
