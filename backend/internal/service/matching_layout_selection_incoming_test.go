package service

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestSelectIncomingMatchingLayoutFullEdition(t *testing.T) {
	t.Run("largest position count wins over exact mean", func(t *testing.T) {
		files := incomingLayoutFiles(3, false)
		input := incomingLayoutInput(files,
			incomingLayoutRelease("a", 3),
			incomingLayoutRelease("b", 2),
		)
		for position := 0; position < 3; position++ {
			input.Inputs = append(input.Inputs, incomingLayoutEdge(files[position].VariantID, "a", position, 0.60))
		}
		for position := 0; position < 2; position++ {
			input.Inputs = append(input.Inputs, incomingLayoutEdge(files[position].VariantID, "b", position, 0.99))
		}
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{
			SplitEligible: map[string]bool{"b": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "a" || !got.FullEdition {
			t.Fatalf("selected = %#v", got)
		}
		if len(got.Choices) != 3 {
			t.Fatalf("choices = %#v", got.Choices)
		}
		if math.Abs(got.Score-1.8) > 1e-12 {
			t.Fatalf("score = %v", got.Score)
		}
	})

	t.Run("equal position count compares exact sum then release key", func(t *testing.T) {
		files := incomingLayoutFiles(2, false)
		high := incomingLayoutInput(files,
			incomingLayoutRelease("a", 2),
			incomingLayoutRelease("b", 2),
		)
		high.Inputs = append(high.Inputs,
			incomingLayoutEdge(files[0].VariantID, "a", 0, 0.70),
			incomingLayoutEdge(files[1].VariantID, "a", 1, 0.70),
			incomingLayoutEdge(files[0].VariantID, "b", 0, 0.80),
			incomingLayoutEdge(files[1].VariantID, "b", 1, 0.80),
		)
		got, err := SelectIncomingMatchingLayout(t.Context(), high, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "b" || !got.FullEdition {
			t.Fatalf("higher exact sum must win: %#v", got)
		}

		tied := incomingLayoutInput(files,
			incomingLayoutRelease("a", 2),
			incomingLayoutRelease("b", 2),
		)
		for _, releaseID := range []string{"a", "b"} {
			tied.Inputs = append(tied.Inputs,
				incomingLayoutEdge(files[0].VariantID, releaseID, 0, 0.80),
				incomingLayoutEdge(files[1].VariantID, releaseID, 1, 0.80),
			)
		}
		got, err = SelectIncomingMatchingLayout(t.Context(), tied, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "a" || !got.FullEdition {
			t.Fatalf("equal sums must choose the lower release key: %#v", got)
		}
	})

	t.Run("distinct files maximize the exact assignment", func(t *testing.T) {
		files := incomingLayoutFiles(2, false)
		input := incomingLayoutInput(files, incomingLayoutRelease("album", 2))
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "album", 0, 0.90),
			incomingLayoutEdge(files[0].VariantID, "album", 1, 0.10),
			incomingLayoutEdge(files[1].VariantID, "album", 0, 0.90),
			incomingLayoutEdge(files[1].VariantID, "album", 1, 0.90),
		)
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "album" || !got.FullEdition {
			t.Fatalf("selected = %#v", got)
		}
		if got.Choices[files[0].VariantID.String()] != "album/0/0" ||
			got.Choices[files[1].VariantID.String()] != "album/0/1" {
			t.Fatalf("choices = %#v", got.Choices)
		}
		if math.Abs(got.Score-1.8) > 1e-12 {
			t.Fatalf("score = %v", got.Score)
		}
	})

	t.Run("equal position count uses the unrounded exact sum", func(t *testing.T) {
		files := incomingLayoutFiles(1, false)
		input := incomingLayoutInput(files,
			incomingLayoutRelease("near-one", 1),
			incomingLayoutRelease("one", 1),
		)
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "near-one", 0, math.Nextafter(1, 0)),
			incomingLayoutEdge(files[0].VariantID, "one", 0, 1),
		)
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "one" || !got.FullEdition {
			t.Fatalf("exact sum must not round: %#v", got)
		}
	})

	t.Run("no leftover allows singles and non-split editions", func(t *testing.T) {
		singleFiles := incomingLayoutFiles(1, false)
		single := incomingLayoutInput(singleFiles, incomingLayoutRelease("one", 1))
		single.Inputs = append(single.Inputs, incomingLayoutEdge(singleFiles[0].VariantID, "one", 0, 0.90))
		got, err := SelectIncomingMatchingLayout(t.Context(), single, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "one" || !got.FullEdition {
			t.Fatalf("one-position edition = %#v", got)
		}

		explicitFiles := incomingLayoutFiles(2, false)
		explicit := incomingLayoutInput(explicitFiles, incomingLayoutSingleRelease("explicit", 2))
		explicit.Inputs = append(explicit.Inputs,
			incomingLayoutEdge(explicitFiles[0].VariantID, "explicit", 0, 0.90),
			incomingLayoutEdge(explicitFiles[1].VariantID, "explicit", 1, 0.90),
		)
		got, err = SelectIncomingMatchingLayout(t.Context(), explicit, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "explicit" || !got.FullEdition {
			t.Fatalf("provider Single with no leftover = %#v", got)
		}
	})

	t.Run("leftover requires split eligibility", func(t *testing.T) {
		// The shared containing folder makes the second pass unable to assign
		// three files to two positions, so the result is unambiguous.
		files := incomingLayoutFiles(3, true)
		input := incomingLayoutInput(files, incomingLayoutRelease("album", 2))
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "album", 0, 0.90),
			incomingLayoutEdge(files[1].VariantID, "album", 1, 0.90),
		)
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionNone || got.FullEdition {
			t.Fatalf("non-split edition must not leave a file: %#v", got)
		}

		got, err = SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{
			SplitEligible: map[string]bool{"album": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "album" || !got.FullEdition {
			t.Fatalf("split-eligible edition = %#v", got)
		}
		if len(got.Choices) != 2 {
			t.Fatalf("choices = %#v", got.Choices)
		}
	})

	t.Run("single editions cannot leave leftovers", func(t *testing.T) {
		files := incomingLayoutFiles(2, true)
		input := incomingLayoutInput(files, incomingLayoutRelease("one", 1))
		input.Inputs = append(input.Inputs, incomingLayoutEdge(files[0].VariantID, "one", 0, 0.90))
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{
			SplitEligible: map[string]bool{"one": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionNone || got.FullEdition {
			t.Fatalf("one-position edition must not leave a file: %#v", got)
		}

		files = incomingLayoutFiles(3, true)
		input = incomingLayoutInput(files, incomingLayoutSingleRelease("explicit", 2))
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "explicit", 0, 0.90),
			incomingLayoutEdge(files[1].VariantID, "explicit", 1, 0.90),
		)
		got, err = SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{
			SplitEligible: map[string]bool{"explicit": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionNone || got.FullEdition {
			t.Fatalf("provider Single must not leave a file: %#v", got)
		}
	})

	t.Run("global all-files layout outranks an eligible split beyond the shortlist limit", func(t *testing.T) {
		files := incomingLayoutFiles(3, true)
		input := incomingLayoutInput(files, incomingLayoutRelease("split", 2))
		input.ReleaseLayouts[0].Fields = json.RawMessage(`{"release-group":{"primary-type":"Album"}}`)
		for i := range MatchingReleaseShortlistLimit {
			input.ReleaseLayouts = append(input.ReleaseLayouts, incomingLayoutRelease(fmt.Sprintf("other-%02d", i), 4))
		}
		input.ReleaseLayouts = append(input.ReleaseLayouts, incomingLayoutRelease("winner", 4))
		for i, file := range files {
			input.Inputs = append(input.Inputs, incomingLayoutEdge(file.VariantID, "winner", i, 0.60))
			if i < 2 {
				edge := incomingLayoutEdge(file.VariantID, "split", i, 1)
				edge.ReleaseScore.Factors = exactGlobalSplitFactors()
				input.Inputs = append(input.Inputs, edge)
			}
		}
		got, err := SelectGlobalMatchingLayout(t.Context(), input, 0.50)
		if err != nil || got.ReleaseID != "winner" || got.FullEdition || len(got.Choices) != 3 {
			t.Fatalf("all members must outrank a higher-scoring split: %#v, %v", got, err)
		}
	})

	t.Run("global coverage counts distinct positions across discs", func(t *testing.T) {
		files := incomingLayoutFiles(3, false)
		reuse := incomingLayoutRelease("reuse", 2)
		discs := incomingLayoutRelease("discs", 3)
		discs.Tracks[2].Medium, discs.Tracks[2].Position = 1, 0
		input := incomingLayoutInput(files, reuse, discs)
		for i, file := range files {
			distinct := incomingLayoutEdge(file.VariantID, "discs", discs.Tracks[i].Position, 0.8125)
			distinct.Medium = discs.Tracks[i].Medium
			input.Inputs = append(input.Inputs, distinct, incomingLayoutEdge(file.VariantID, "reuse", 0, 0.875))
		}
		got, err := SelectGlobalMatchingLayout(t.Context(), input, 0.50)
		if err != nil || got.ReleaseID != "discs" || !got.FullEdition || got.Score != 0.85 ||
			got.exactScore == nil || got.exactScore.RatString() != "39/16" {
			t.Fatalf("pair sum stays separate from the distinct position ranking: %#v, %v", got, err)
		}

		folderFiles := incomingLayoutFiles(2, false)
		folderInput := incomingLayoutInput(folderFiles, incomingLayoutRelease("folders", 2))
		for i, file := range folderFiles {
			folderInput.Inputs = append(folderInput.Inputs,
				incomingLayoutEdge(file.VariantID, "folders", 0, 0.875),
			)
			if i == 0 {
				folderInput.Inputs = append(folderInput.Inputs,
					incomingLayoutEdge(file.VariantID, "folders", 1, 0.625),
				)
			}
		}
		got, err = SelectGlobalMatchingLayout(t.Context(), folderInput, 0.50)
		if err != nil || got.ReleaseID != "folders" || got.FullEdition || got.Score != 0.80 ||
			got.exactScore == nil || got.exactScore.RatString() != "7/4" ||
			len(got.Choices) != 2 ||
			got.Choices[folderFiles[0].VariantID.String()] != "folders/0/0" ||
			got.Choices[folderFiles[1].VariantID.String()] != "folders/0/0" {
			t.Fatalf("both files must prefer position 1 with 1/2 distinct position coverage: %#v, %v", got, err)
		}
		copies := incomingLayoutInput(folderFiles, incomingLayoutRelease("copies", 1))
		for _, file := range folderFiles {
			copies.Inputs = append(copies.Inputs, incomingLayoutEdge(file.VariantID, "copies", 0, 0.875))
		}
		got, err = SelectGlobalMatchingLayout(t.Context(), copies, 0.50)
		if err != nil || got.FullEdition || got.Score != 0.90 || len(got.Choices) != 2 {
			t.Fatalf("copies cover 1/1 but cannot certify one file per position: %#v, %v", got, err)
		}
	})

	t.Run("global exact ranking detects ties regardless of edition coverage", func(t *testing.T) {
		files := incomingLayoutFiles(2, true)
		input := incomingLayoutInput(files, incomingLayoutRelease("b", 2), incomingLayoutRelease("a", 4))
		for i, file := range files {
			input.Inputs = append(input.Inputs,
				incomingLayoutEdge(file.VariantID, "a", i, 0.875),
				incomingLayoutEdge(file.VariantID, "b", i, 0.75),
			)
		}
		got, tied, err := SelectGlobalMatchingLayoutWithTie(t.Context(), input, 0.50)
		if err != nil || got.ReleaseID != "a" || !tied {
			t.Fatalf("an exact ranking tie should be flagged, with stable winner: %#v, %v, %v", got, tied, err)
		}
		input.Inputs[1].AssignmentScore.Confidence = math.Nextafter(0.75, 1)
		got, tied, err = SelectGlobalMatchingLayoutWithTie(t.Context(), input, 0.50)
		if err != nil || got.ReleaseID != "b" || tied || got.Score != 0.80 {
			t.Fatalf("sub-float-sum ranking differences must not tie: %#v, %v, %v", got, tied, err)
		}
	})

	t.Run("global split maximizes files and still requires exact album identity", func(t *testing.T) {
		files := incomingLayoutFiles(5, true)
		input := incomingLayoutInput(files,
			incomingLayoutRelease("two", 2),
			incomingLayoutRelease("three", 3),
			incomingLayoutRelease("inexact", 4),
			incomingLayoutSingleRelease("single", 4),
		)
		for i, release := range input.ReleaseLayouts {
			if i != 3 {
				input.ReleaseLayouts[i].Fields = json.RawMessage(`{"release-group":{"primary-type":"Album"}}`)
			}
			for j := range release.Tracks {
				confidence := 1.0
				if release.ProviderKey == "three" {
					confidence = 0.625
				}
				edge := incomingLayoutEdge(files[j].VariantID, release.ProviderKey, j, confidence)
				if release.ProviderKey != "inexact" {
					edge.ReleaseScore.Factors = exactGlobalSplitFactors()
				}
				input.Inputs = append(input.Inputs, edge)
			}
		}
		got, err := SelectGlobalMatchingLayout(t.Context(), input, 0.50)
		if err != nil || got.ReleaseID != "three" || !got.FullEdition || len(got.Choices) != 3 {
			t.Fatalf("the largest eligible split must win: %#v, %v", got, err)
		}
	})
}

func exactGlobalSplitFactors() []matching.MatchingFactor {
	return []matching.MatchingFactor{
		{
			Component: matching.MatchingReleaseTitle, State: matching.MatchingFactorAvailable, Value: 1,
			SourceNormalized: "album", CandidateNormalized: "album",
		},
		{
			Component: matching.MatchingReleaseArtist, State: matching.MatchingFactorAvailable, Value: 1,
			SourceNormalized: "artist", CandidateNormalized: "artist",
		},
	}
}

func TestSelectIncomingMatchingLayoutFallback(t *testing.T) {
	t.Run("partially covered editions assign all source members", func(t *testing.T) {
		files := incomingLayoutFiles(2, true)
		input := incomingLayoutInput(files,
			incomingLayoutRelease("large", 4),
			incomingLayoutRelease("small", 3),
		)
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "large", 0, 0.80),
			incomingLayoutEdge(files[1].VariantID, "large", 1, 0.80),
			incomingLayoutEdge(files[0].VariantID, "small", 0, 0.90),
			incomingLayoutEdge(files[1].VariantID, "small", 1, 0.90),
		)
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionSelected || got.ReleaseID != "small" || got.FullEdition {
			t.Fatalf("fallback = %#v", got)
		}
		if len(got.Choices) != 2 || got.Choices[files[0].VariantID.String()] != "small/0/0" ||
			got.Choices[files[1].VariantID.String()] != "small/0/1" {
			t.Fatalf("choices = %#v", got.Choices)
		}
		if math.Abs(got.Score-1.8) > 1e-12 {
			t.Fatalf("score = %v", got.Score)
		}
	})

	t.Run("stage one indeterminate does not fall back", func(t *testing.T) {
		files := incomingLayoutFiles(2, false)
		input := incomingLayoutInput(files, incomingLayoutRelease("overflow", 2))
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "overflow", 0, math.SmallestNonzeroFloat64),
			incomingLayoutEdge(files[1].VariantID, "overflow", 0, math.SmallestNonzeroFloat64),
			incomingLayoutEdge(files[0].VariantID, "overflow", 1, 0.90),
			incomingLayoutEdge(files[1].VariantID, "overflow", 1, 0.90),
		)
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionIndeterminate {
			t.Fatalf("overflow must be indeterminate: %#v", got)
		}
	})
}

func TestSelectIncomingMatchingLayoutFailClosed(t *testing.T) {
	t.Run("conflicting fingerprints reject the whole group", func(t *testing.T) {
		files := incomingLayoutFiles(2, false)
		input := incomingLayoutInput(files, incomingLayoutRelease("album", 2))
		input.Inputs = append(input.Inputs,
			incomingLayoutEdge(files[0].VariantID, "album", 0, 0.90),
			incomingLayoutEdge(files[1].VariantID, "album", 1, 0.90),
		)
		input.ConflictingFingerprints = map[domain.MediaVariantID]bool{files[0].VariantID: true}
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionNone || got.Reason == "" {
			t.Fatalf("conflicting fingerprints = %#v", got)
		}
	})

	t.Run("weak track evidence is ignored", func(t *testing.T) {
		files := incomingLayoutFiles(2, false)
		input := incomingLayoutInput(files, incomingLayoutRelease("album", 2))
		for position := range files {
			edge := experimentLayoutEdge(files[position].VariantID, "album", 0, position, 1, 1)
			edge.AssignmentScore.Factors = []matching.MatchingFactor{
				{Component: matching.MatchingTrackNumber, State: matching.MatchingFactorAvailable, Value: 1},
				{Component: matching.MatchingRecordingDuration, State: matching.MatchingFactorAvailable, Value: 1},
			}
			input.Inputs = append(input.Inputs, edge)
		}
		got, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutSelectionNone {
			t.Fatalf("weak evidence must not select a release: %#v", got)
		}
	})

	t.Run("duplicate edges are rejected", func(t *testing.T) {
		files := incomingLayoutFiles(2, false)
		input := incomingLayoutInput(files, incomingLayoutRelease("album", 2))
		edge := incomingLayoutEdge(files[0].VariantID, "album", 0, 0.90)
		input.Inputs = append(input.Inputs,
			edge, edge,
			incomingLayoutEdge(files[1].VariantID, "album", 1, 0.90),
		)
		if _, err := SelectIncomingMatchingLayout(t.Context(), input, 0.50, MatchingLayoutSelectionOptions{}); err == nil {
			t.Fatal("duplicate edge must be rejected")
		}
	})

	t.Run("invalid threshold is rejected", func(t *testing.T) {
		input := incomingLayoutInput(incomingLayoutFiles(1, false), incomingLayoutRelease("album", 1))
		if _, err := SelectIncomingMatchingLayout(t.Context(), input, 1.1, MatchingLayoutSelectionOptions{}); err == nil {
			t.Fatal("invalid threshold must be rejected")
		}
	})
}

func incomingLayoutFiles(count int, sameFolder bool) []IncomingFile {
	root := uuid.MustParse("00000000-0000-0000-0000-000000000010")
	files := make([]IncomingFile, 0, count)
	for index := 0; index < count; index++ {
		folder := "album"
		if !sameFolder {
			folder = fmt.Sprintf("album/%d", index)
		}
		files = append(files, IncomingFile{
			VariantID: domain.MediaVariantID{byte(index + 1)},
			Locations: []IncomingLocation{{
				RootID:       root,
				RelativePath: folder + "/track.flac",
			}},
		})
	}
	return files
}

func incomingLayoutInput(files []IncomingFile, releases ...catalogdb.MatchingRelease) MatchingGroupEvaluationInput {
	members := make([]persistence.IncomingMatchMemberFence, 0, len(files))
	for _, file := range files {
		members = append(members, persistence.IncomingMatchMemberFence{FileMemberID: file.VariantID})
	}
	return MatchingGroupEvaluationInput{Members: members, Files: files, ReleaseLayouts: releases}
}

func incomingLayoutRelease(key string, positions int) catalogdb.MatchingRelease {
	release := catalogdb.MatchingRelease{ProviderKey: key, Complete: true}
	for position := 0; position < positions; position++ {
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			ID: uuid.New(), Medium: 0, Position: position,
		})
	}
	return release
}

func incomingLayoutSingleRelease(key string, positions int) catalogdb.MatchingRelease {
	release := incomingLayoutRelease(key, positions)
	release.Fields = json.RawMessage(`{"release-group":{"primary-type":"Single"}}`)
	release.FieldEvidence = map[string]catalogdb.FieldEvidence{"release-group": {}}
	return release
}

func incomingLayoutEdge(file domain.MediaVariantID, release string, position int, confidence float64) MatchingInput {
	edge := experimentLayoutEdge(file, release, 0, position, 1, confidence)
	edge.AssignmentScore.Factors = []matching.MatchingFactor{{
		Component: matching.MatchingRecordingTitle, State: matching.MatchingFactorAvailable, Value: 1,
	}}
	return edge
}
