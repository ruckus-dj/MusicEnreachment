package service

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingLayoutSplitEligible(t *testing.T) {
	exact := matching.MatchingScore{Factors: []matching.MatchingFactor{
		{Component: matching.MatchingReleaseArtist, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "artist", CandidateNormalized: "artist"},
		{Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "album", CandidateNormalized: "album"},
	}}
	inputs := []MatchingInput{{ReleaseID: "album", ReleaseScore: exact}}

	release := func(fields string) catalogdb.MatchingRelease {
		return catalogdb.MatchingRelease{ProviderKey: "album", Complete: true, Fields: json.RawMessage(fields)}
	}

	t.Run("album with exact title and artist is eligible", func(t *testing.T) {
		eligible := matchingLayoutSplitEligible([]catalogdb.MatchingRelease{
			release(`{"release-group":{"primary-type":"Album"}}`),
		}, inputs)
		if !eligible["album"] {
			t.Fatalf("eligible = %#v", eligible)
		}
	})

	t.Run("live secondary type keeps the album primary type eligible", func(t *testing.T) {
		eligible := matchingLayoutSplitEligible([]catalogdb.MatchingRelease{
			release(`{"release-group":{"primary-type":"Album","secondary-types":["Live"]}}`),
		}, inputs)
		if !eligible["album"] {
			t.Fatalf("eligible = %#v", eligible)
		}
	})

	t.Run("explicit single and unknown types fail closed", func(t *testing.T) {
		for name, fields := range map[string]string{
			"single":      `{"release-group":{"primary-type":"Single"}}`,
			"compilation": `{"release-group":{"primary-type":"Compilation"}}`,
			"missing":     `{}`,
			"malformed":   `{"release-group":`,
		} {
			t.Run(name, func(t *testing.T) {
				eligible := matchingLayoutSplitEligible([]catalogdb.MatchingRelease{
					release(fields),
				}, inputs)
				if eligible["album"] {
					t.Fatalf("ineligible type was accepted: %#v", eligible)
				}
			})
		}
	})

	t.Run("missing or inexact identity is not eligible", func(t *testing.T) {
		cases := map[string]matching.MatchingScore{
			"missing artist": {Factors: []matching.MatchingFactor{
				{Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "album", CandidateNormalized: "album"},
			}},
			"inexact title": {Factors: []matching.MatchingFactor{
				{Component: matching.MatchingReleaseArtist, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "artist", CandidateNormalized: "artist"},
				{Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: .8, SourceNormalized: "album", CandidateNormalized: "albumdeluxe"},
			}},
			"zero value": {Factors: []matching.MatchingFactor{
				{Component: matching.MatchingReleaseArtist, State: matching.MatchingFactorAvailable, Value: 0, SourceNormalized: "artist", CandidateNormalized: "artist"},
				{Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "album", CandidateNormalized: "album"},
			}},
		}
		for name, score := range cases {
			t.Run(name, func(t *testing.T) {
				eligible := matchingLayoutSplitEligible([]catalogdb.MatchingRelease{
					release(`{"release-group":{"primary-type":"Album"}}`),
				}, []MatchingInput{{ReleaseID: "album", ReleaseScore: score}})
				if eligible["album"] {
					t.Fatalf("inexact evidence was accepted: %#v", eligible)
				}
			})
		}
	})

	t.Run("transliterated identity is exact evidence", func(t *testing.T) {
		score := matching.MatchingScore{Factors: []matching.MatchingFactor{
			{
				Component: matching.MatchingReleaseArtist, State: matching.MatchingFactorAvailable, Value: 1,
				SourceNormalized: "кис-кис", CandidateNormalized: "kiskis",
				TransliteratedSourceNormalized: "kiskis", TransliteratedCandidateNormalized: "kiskis",
			},
			{
				Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: 1,
				SourceNormalized: "кис-кис", CandidateNormalized: "kiskis",
				TransliteratedSourceNormalized: "kiskis", TransliteratedCandidateNormalized: "kiskis",
			},
		}}
		eligible := matchingLayoutSplitEligible([]catalogdb.MatchingRelease{
			release(`{"release-group":{"primary-type":"Album"}}`),
		}, []MatchingInput{{ReleaseID: "album", AssignmentScore: score}})
		if !eligible["album"] {
			t.Fatalf("eligible = %#v", eligible)
		}
	})
}

func TestCalculateIncomingMatchingLayoutStage(t *testing.T) {
	if testing.Short() {
		t.Skip("layout stage test uses exact scoring helpers")
	}
	root := uuid.New()
	files := []domain.MediaVariantID{{1}, {2}, {3}}
	captures := make([]persistence.IncomingGroupingCapture, 0, len(files))
	for index, id := range files {
		captures = append(captures, matchingLayoutIncomingCapture(id, root, index+1))
	}
	album := matchingLayoutIncomingRelease("album", 2, `{"release-group":{"primary-type":"Album"}}`)
	length := int64(200000)
	for i := range album.Tracks {
		album.Tracks[i].ReleaseLengthMS = &length
		album.Tracks[i].RecordingLengthMS = &length
	}
	edges := make([]MatchingInput, 0, 2)
	for position := 0; position < 2; position++ {
		edges = append(edges, matchingLayoutIncomingExactEdge(files[position], "album", position))
	}

	t.Run("full recovery edition beats an independently passing partial edition", func(t *testing.T) {
		groupID := uuid.New()
		members := make([]map[string]any, 0, len(captures))
		tagEvidence := make([]map[string]any, 0, len(captures))
		for _, capture := range captures {
			location := persistence.IncomingGroupingMemberLocation{
				VariantID: capture.MemberID(), RootID: capture.RootID, WorkID: capture.WorkID,
				LocationID: capture.LocationID, RelativePath: capture.RelativePath,
				ConfiguredPath: capture.ConfiguredPath, InventoryPath: capture.InventoryPath,
				SizeBytes: capture.SizeBytes, Mtime: capture.Mtime,
			}
			members = append(members, map[string]any{
				"variant_id": capture.VariantID, "ready": true,
				"locations": []persistence.IncomingGroupingMemberLocation{location},
				"captures":  []persistence.IncomingGroupingCapture{capture},
			})
			tagEvidence = append(tagEvidence, map[string]any{"location_id": capture.LocationID, "tag_encoding": nil})
		}
		target, err := json.Marshal(map[string]any{
			"schema_version": 1,
			"pair_threshold": "0.5", "captures": tagEvidence,
			"target": map[string]any{
				"schema_version": 2, "group_id": groupID, "group_revision": "r1", "members": members,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		input := persistence.RecoveryDiagnosticInput{
			Group:  persistence.IncomingGroupingGroup{ID: groupID},
			Intent: persistence.MatchingAcquisitionIntent{LayoutTarget: target},
		}

		expanded := matchingLayoutIncomingRelease("expanded", 4, `{"release-group":{"primary-type":"Album"}}`)
		sharedRecording := album.Tracks[0].RecordingProviderKey
		expanded.Tracks[3].RecordingProviderKey = sharedRecording
		for i := range expanded.Tracks {
			expanded.Tracks[i].ReleaseLengthMS = &length
			expanded.Tracks[i].RecordingLengthMS = &length
		}
		ids := []string{expanded.ProviderKey, album.ProviderKey}
		snapshots := []persistence.ProviderMatchingSnapshot{
			{Releases: []catalogdb.MatchingRelease{expanded}},
			{Releases: []catalogdb.MatchingRelease{album}},
		}
		partial, _, err := CheckRecoveryEdition(t.Context(), input, snapshots[0])
		if err != nil || partial.Decision.Status != MatchingLayoutSelectionSelected || partial.Decision.FullEdition {
			t.Fatalf("expanded edition alone = %#v, %v; want a selected partial edition", partial, err)
		}
		stage, scored, err := SelectRecoveryLayout(t.Context(), input, ids, snapshots)
		if err != nil {
			t.Fatal(err)
		}
		if stage.Decision.Status != MatchingLayoutSelectionSelected || stage.Decision.ReleaseID != album.ProviderKey ||
			!stage.Decision.FullEdition || !stage.SplitLeftovers {
			t.Fatalf("stage = %#v", stage)
		}
		if len(scored) != len(files)*(len(expanded.Tracks)+len(album.Tracks)) || stage.ScoredPairs != len(scored) {
			t.Fatalf("scored %d pairs (stage counted %d)", len(scored), stage.ScoredPairs)
		}
		for _, edge := range scored {
			if edge.RecordingID != sharedRecording {
				continue
			}
			want := "Track 1"
			if edge.ReleaseID == expanded.ProviderKey {
				want = "Track 4"
			}
			if titles := edge.AssignmentInput.RecordingTitle.Candidate; len(titles) != 1 || titles[0] != want {
				t.Fatalf("release %q borrowed recording evidence: got %v, want %q", edge.ReleaseID, titles, want)
			}
		}
		if len(stage.Assignments) != 2 || len(stage.Decision.Choices) != 2 {
			t.Fatalf("assignments = %#v choices = %#v", stage.Assignments, stage.Decision.Choices)
		}
		assigned := make(map[domain.MediaVariantID]bool, len(stage.Assignments))
		for _, assignment := range stage.Assignments {
			assigned[assignment.FileMemberID] = true
		}
		if assigned[files[2]] {
			t.Fatalf("leftover member was assigned: %#v", stage.Assignments)
		}
	})

	t.Run("provider single and unknown types never split", func(t *testing.T) {
		for name, fields := range map[string]string{
			"single":      `{"release-group":{"primary-type":"Single"}}`,
			"compilation": `{"release-group":{"primary-type":"Compilation"}}`,
			"missing":     `{}`,
		} {
			t.Run(name, func(t *testing.T) {
				release := matchingLayoutIncomingRelease("album", 2, fields)
				stage, err := calculateIncomingMatchingLayoutStage(
					t.Context(), captures, []string{"album"}, []catalogdb.MatchingRelease{release}, 0.5,
					func() ([]MatchingInput, error) { return edges, nil },
				)
				if err != nil {
					t.Fatal(err)
				}
				if stage.Decision.Status != MatchingLayoutSelectionNone || stage.SplitLeftovers {
					t.Fatalf("stage = %#v", stage)
				}
			})
		}
	})

	t.Run("generic selector keeps the all-member fence", func(t *testing.T) {
		stage, err := calculateMatchingLayoutStage(
			t.Context(), captures, []string{"album"}, []catalogdb.MatchingRelease{album}, 0.5,
			func() ([]MatchingInput, error) { return edges, nil },
		)
		if err != nil {
			t.Fatal(err)
		}
		if stage.Decision.Status != MatchingLayoutSelectionNone || stage.SplitLeftovers {
			t.Fatalf("generic selector must not split: %#v", stage)
		}
	})
}

func TestEvaluateMatchingSnapshotEnablesSplitOnlyForV2Layouts(t *testing.T) {
	files := []domain.MediaVariantID{{1}, {2}, {3}}
	root := uuid.New()
	captures := make([]persistence.IncomingGroupingCapture, 0, len(files))
	groupingFiles := make([]IncomingFile, 0, len(files))
	members := make([]domain.MediaVariantID, 0, len(files))
	for index, id := range files {
		capture := matchingLayoutIncomingCapture(id, root, index+1)
		captures = append(captures, capture)
		groupingFiles = append(groupingFiles, IncomingFile{
			VariantID: id, CaptureAnalysisID: *capture.CaptureAnalysisID,
			Locations: []IncomingLocation{{RootID: root, RelativePath: fmt.Sprintf("album/%02d.flac", index+1)}},
		})
		members = append(members, id)
	}
	release := matchingLayoutIncomingRelease("album", 2, `{"release-group":{"primary-type":"Album"}}`)
	for index := range release.Tracks {
		length := int64(200000)
		release.Tracks[index].RecordingLengthMS = &length
		release.Tracks[index].ReleaseLengthMS = &length
	}
	provider := persistence.ProviderMatchingSnapshot{
		Source:   persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "mb", Endpoint: "https://mb.example", ConfigurationIdentity: "config"},
		Releases: []catalogdb.MatchingRelease{release},
	}
	group := IncomingGroup{ID: uuid.New(), Revision: "group-r1", Members: domain.MediaMembers(members)}
	threshold := 0.5
	base := MatchingEvaluationSnapshot{
		Grouping: IncomingGroupingSnapshot{Epoch: 1, Groups: []IncomingGroup{group}, Files: groupingFiles},
		Captures: captures, Provider: provider, RequestedGroupIDs: []uuid.UUID{group.ID},
		ReleaseKeysByFile: map[domain.MediaVariantID][]string{}, SearchKeysByFile: map[domain.MediaVariantID]MatchingSearchKeys{},
		allowMissingSearchKeys: true, layoutThreshold: &threshold,
	}
	for _, id := range members {
		base.ReleaseKeysByFile[id] = []string{"album"}
		base.SearchKeysByFile[id] = MatchingSearchKeys{}
	}

	t.Run("v2 keeps the leftover subset", func(t *testing.T) {
		snapshot := base
		snapshot.TargetFenceVersion = 2
		results, err := EvaluateMatchingSnapshot(t.Context(), snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].Decision != MatchingDecisionSelected {
			t.Fatalf("results = %#v", results)
		}
		decision, err := DecodeMatchingDecision(results[0].Result.Groups[0].Evidence)
		if err != nil {
			t.Fatal(err)
		}
		if !decision.SplitLeftovers || len(decision.Assignments) != 2 {
			t.Fatalf("decision = %#v", decision)
		}
	})

	t.Run("legacy fence never splits", func(t *testing.T) {
		for _, fenceVersion := range []int{0, 1} {
			snapshot := base
			snapshot.TargetFenceVersion = fenceVersion
			results, err := EvaluateMatchingSnapshot(t.Context(), snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Decision == MatchingDecisionSelected {
				t.Fatalf("legacy fence %d selected a leftover split: %#v", fenceVersion, results)
			}
		}
	})
}

func TestRenderMatchingGroupResultAuthorizesProvenLeftoverSubset(t *testing.T) {
	root := uuid.New()
	files := []domain.MediaVariantID{{1}, {2}, {3}}
	group := IncomingGroup{ID: uuid.New(), Revision: "group-r1", Members: domain.MediaMembers(files)}
	members := make([]persistence.IncomingMatchMemberFence, 0, len(files))
	groupingFiles := make([]IncomingFile, 0, len(files))
	for _, id := range files {
		members = append(members, persistence.IncomingMatchMemberFence{FileMemberID: id, WorkID: uuid.New()})
		groupingFiles = append(groupingFiles, IncomingFile{
			VariantID: id, Locations: []IncomingLocation{{RootID: root, RelativePath: "album/track.flac"}},
		})
	}
	release := matchingLayoutIncomingRelease("album", 2, `{"release-group":{"primary-type":"Album"}}`)
	maxed := matchingLayoutIncomingRelease("maxed", 3, `{"release-group":{"primary-type":"Album"}}`)
	provider := persistence.ProviderMatchingSnapshot{
		Source:   persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "mb", Endpoint: "https://mb.example", ConfigurationIdentity: "config"},
		Releases: []catalogdb.MatchingRelease{release},
	}
	snapshot := MatchingEvaluationSnapshot{
		Provider: provider,
		Grouping: IncomingGroupingSnapshot{Epoch: 1, Groups: []IncomingGroup{group}, Files: groupingFiles},
	}
	stage := MatchingLayoutStage{
		PairThreshold: .5,
		Decision: MatchingLayoutSelection{
			Status: MatchingLayoutSelectionSelected, ReleaseID: "album", FullEdition: true,
			Choices: map[string]string{
				files[0].String(): matchingLayoutChoiceID("album", 0, 0),
				files[1].String(): matchingLayoutChoiceID("album", 0, 1),
			},
		},
		ProviderReleaseID: &release.ID,
		Assignments: []MatchingLayoutAssignment{
			{FileMemberID: files[0], ProviderTrackID: release.Tracks[0].ID},
			{FileMemberID: files[1], ProviderTrackID: release.Tracks[1].ID},
		},
		SplitLeftovers: true,
	}

	result, decision, _, err := renderMatchingGroupResult(
		t.Context(), snapshot, "groups-r1", group, members, nil, []string{"album"}, map[string]*string{}, &stage,
	)
	if err != nil {
		t.Fatal(err)
	}
	if decision != MatchingDecisionSelected {
		t.Fatalf("decision = %q", decision)
	}
	decoded, err := DecodeMatchingDecision(result.Groups[0].Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if !decoded.SplitLeftovers || len(decoded.Assignments) != 2 {
		t.Fatalf("decision = %#v", decoded)
	}
	for _, assignment := range decoded.Assignments {
		if assignment.FileMemberID == files[2] {
			t.Fatalf("leftover member received an assignment: %#v", decoded.Assignments)
		}
	}

	t.Run("unproven subset remains rejected", func(t *testing.T) {
		unproven := stage
		unproven.SplitLeftovers = false
		if _, _, _, err := renderMatchingGroupResult(
			t.Context(), snapshot, "groups-r1", group, members, nil, []string{"album"}, map[string]*string{}, &unproven,
		); err == nil {
			t.Fatal("subset without the explicit authorization was accepted")
		}
	})

	t.Run("incomplete track coverage is rejected", func(t *testing.T) {
		incomplete := stage
		incomplete.Assignments = incomplete.Assignments[:1]
		incomplete.Decision.Choices = map[string]string{files[0].String(): matchingLayoutChoiceID("album", 0, 0)}
		if _, _, _, err := renderMatchingGroupResult(
			t.Context(), snapshot, "groups-r1", group, members, nil, []string{"album"}, map[string]*string{}, &incomplete,
		); err == nil {
			t.Fatal("incomplete selected track coverage was accepted")
		}
		reused := stage
		reused.Assignments = []MatchingLayoutAssignment{
			{FileMemberID: files[0], ProviderTrackID: release.Tracks[0].ID},
			{FileMemberID: files[1], ProviderTrackID: release.Tracks[0].ID},
		}
		if _, _, _, err := renderMatchingGroupResult(
			t.Context(), snapshot, "groups-r1", group, members, nil, []string{"album"}, map[string]*string{}, &reused,
		); err == nil {
			t.Fatal("reused selected position was accepted as exact coverage")
		}
	})

	t.Run("maxed full edition keeps the all-member fence", func(t *testing.T) {
		maxedStage := MatchingLayoutStage{
			PairThreshold: .5,
			Decision:      MatchingLayoutSelection{Status: MatchingLayoutSelectionSelected, ReleaseID: "maxed", FullEdition: true},
			Assignments: []MatchingLayoutAssignment{
				{FileMemberID: files[0], ProviderTrackID: maxed.Tracks[0].ID},
				{FileMemberID: files[1], ProviderTrackID: maxed.Tracks[1].ID},
				{FileMemberID: files[2], ProviderTrackID: maxed.Tracks[2].ID},
			},
		}
		maxedSnapshot := snapshot
		maxedSnapshot.Provider.Releases = []catalogdb.MatchingRelease{maxed}
		_, decision, _, err := renderMatchingGroupResult(
			t.Context(), maxedSnapshot, "groups-r1", group, members, nil, []string{"maxed"}, map[string]*string{}, &maxedStage,
		)
		if err != nil {
			t.Fatal(err)
		}
		if decision != MatchingDecisionSelected {
			t.Fatalf("decision = %q", decision)
		}
	})
}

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

func matchingLayoutIncomingExactEdge(file domain.MediaVariantID, release string, position int) MatchingInput {
	edge := experimentLayoutEdge(file, release, 0, position, .9, .9)
	edge.AssignmentScore.Factors = []matching.MatchingFactor{{
		Component: matching.MatchingRecordingTitle, State: matching.MatchingFactorAvailable, Value: 1,
	}}
	edge.ReleaseScore.Factors = []matching.MatchingFactor{
		{Component: matching.MatchingReleaseArtist, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "artist", CandidateNormalized: "artist"},
		{Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: 1, SourceNormalized: "album", CandidateNormalized: "album"},
	}
	return edge
}
