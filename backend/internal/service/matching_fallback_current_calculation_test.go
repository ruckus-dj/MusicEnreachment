package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func directRecording(track catalogdb.MatchingReleaseTrack) persistence.MatchingProjectionEntity {
	return persistence.MatchingProjectionEntity{
		Kind: "recording", ProviderKey: track.RecordingProviderKey, Name: track.RecordingTitle,
		FieldEvidence: json.RawMessage(`{"` + persistence.DirectRecordingLookupEvidence + `":{"authority":3,"fetch_order":1}}`),
	}
}

func addDirectRecordings(snapshot *persistence.ProviderMatchingSnapshot) {
	for i := range snapshot.Releases {
		release := &snapshot.Releases[i]
		var normalized []map[string]any
		for _, track := range release.Tracks {
			snapshot.ProjectionEntities = append(snapshot.ProjectionEntities, directRecording(track))
			normalized = append(normalized, map[string]any{"position": track.Position, "recording_provider_key": track.RecordingProviderKey, "recording": map[string]string{"id": track.RecordingProviderKey}})
		}
		release.Fields, _ = json.Marshal(map[string]any{"media": []any{}, "artist-credit": []any{}, "normalized_artist_credits": release.Credits, "normalized_tracks": normalized})
	}
}

func TestCurrentFallbackSearchScoresStayWithinSelectedEdition(t *testing.T) {
	t.Parallel()
	capture := matchingLayoutIncomingCapture(domain.MediaVariantID{1}, uuid.New(), 1)
	release := matchingLayoutIncomingRelease("release", 1, `{}`)
	captures := []persistence.IncomingGroupingCapture{capture}
	releases := []catalogdb.MatchingRelease{release}
	review := MatchingReview{ProposalAvailable: true,
		Members: []domain.MediaVariantID{*capture.VariantID},
		Releases: []MatchingReviewRelease{{
			ReleaseID: release.ProviderKey, ProviderReleaseID: release.ID,
			Positions: []MatchingReviewLayoutPosition{{TrackID: release.Tracks[0].ID}},
		}},
	}
	input := struct {
		persistence.IncomingMatchCurrentReviewInputs
		Fact persistence.MatchingFallbackStageFact
	}{
		IncomingMatchCurrentReviewInputs: persistence.IncomingMatchCurrentReviewInputs{
			Captures: captures, Projection: persistence.ProviderMatchingSnapshot{Releases: releases},
		},
		Fact: persistence.MatchingFallbackStageFact{
			Stage: policy.TypedFallbackQueryStage{Query: "album:Album"},
			Result: persistence.MatchingFallbackUniverse{
				Kind: "provider_release_search",
				Hits: []persistence.MatchingFallbackUniverseHit{{ID: release.ProviderKey, Score: new(0.0)}},
			},
		},
	}
	input.Fact.Result.ReleaseIDs = []string{release.ProviderKey}
	input.Projection.Source.ProviderID = uuid.New()
	addDirectRecordings(&input.Projection)
	provider := mbcatalog.Catalog{Stages: []persistence.CurrentFallbackStageInput{{Fact: input.Fact, Projection: input.Projection}}}
	selection, err := provider.Candidates(t.Context(), persistence.MatchingMembersFromCaptures(captures), domain.CacheOnly)
	if err != nil {
		t.Fatal(err)
	}
	checkCatalogGraph(t, provider, selection, "musicbrainz", "MusicBrainz")
	t.Run("cache only accepts a stored browse without a lookup", func(t *testing.T) {
		projection := input.Projection
		projection.ProjectionEntities = slices.Clone(projection.ProjectionEntities)
		projection.ProjectionEntities[0].FieldEvidence = json.RawMessage(`{"__release_recording_browse":{"authority":3,"fetch_order":1,
			"browse":{"release_id":"10000000-0000-4000-8000-000000000001","offset":0,"index":0,"count":1}}}`)
		cached := mbcatalog.Catalog{Transport: struct{ mbcatalog.Transport }{}, Stages: []persistence.CurrentFallbackStageInput{{Fact: input.Fact, Projection: projection}}}
		got, err := cached.Candidates(t.Context(), persistence.MatchingMembersFromCaptures(captures), domain.CacheOnly)
		if err != nil || len(got.Releases) != 1 || got.Releases[0].Key() != selection.Releases[0].Key() {
			t.Fatalf("cached browse selection: %v, releases=%d", err, len(got.Releases))
		}
	})
	if selection.Releases[0].Key().ProviderID != input.Projection.Source.ProviderID {
		t.Fatal("lost fallback provider identity")
	}
	edges, err := reviewCatalog(t.Context(), captures, selection, matchingScoringOptions{threshold: .7})
	if err != nil || len(edges) != 1 {
		t.Fatalf("score fallback: %d pairs, %v", len(edges), err)
	}
	edge := edges[0]
	if edge.ReleaseScoreInput.ReleaseMusicBrainzScore != nil ||
		edge.AssignmentInput.ReleaseMusicBrainzScore != nil || edge.AssignmentInput.RecordingMusicBrainzScore != nil {
		t.Fatal("fallback pair scores contain provider search confidence")
	}
	candidates, err := scoreMatchingReview(t.Context(), review, input.Captures, input.Projection)
	if err != nil || len(candidates) != 1 || len(candidates[0].Positions) != 1 {
		t.Fatalf("reconstruct fallback review candidates: %+v, %v", candidates, err)
	}
	candidate := candidates[0]
	confidence := candidate.Positions[0].AssignmentConfidence
	if candidate.ReleaseConfidence != edge.ReleaseScore.Confidence ||
		confidence == nil || *confidence != edge.AssignmentScore.Confidence {
		t.Fatalf("review scores did not match calculation without search scores: %+v", candidate)
	}

	// Only the tag lookup finds the edition. The fingerprint has no AcoustID response.
	capture.Tags = json.RawMessage(`{"TITLE":["ZZZZZZZ"],"MUSICBRAINZ_TRACKID":["` + recordingMBID + `"]}`)
	captures = []persistence.IncomingGroupingCapture{capture}
	members := persistence.MatchingMembersFromCaptures(captures)
	plan, err := mbcatalog.AlbumPlan(members)
	if err != nil || len(plan.Stages) != 2 || plan.Stages[0].Kind != "recording_id" || plan.Stages[1].Kind != "track" {
		t.Fatalf("recording and text searches: %+v, %v", plan, err)
	}
	pages := map[string]json.RawMessage{
		`recording-search:0:10:(rid:"` + recordingMBID + `") AND reid:*`: json.RawMessage(`{"count":1,"offset":0,"recordings":[
			{"id":"` + recordingMBID + `","score":100,"releases":[{"id":"` + releaseMBID + `"}]}]}`),
		`recording-search:0:10:(recording:"ZZZZZZZ") AND reid:*`: json.RawMessage(`{"count":0,"offset":0,"recordings":[]}`),
	}
	var receipts []mbcatalog.AlbumReceipt
	for _, stage := range plan.Stages {
		kind, key, _ := mbcatalog.StageKey(stage)
		ids, err := persistence.FallbackSearchReleaseIDs(kind, pages[key])
		if err != nil {
			t.Fatalf("search %q: %v", key, err)
		}
		receipts = append(receipts, mbcatalog.AlbumReceipt{Key: key, ReleaseIDs: ids})
	}
	keys := mbcatalog.AlbumEvidence(receipts).ReleaseKeys
	if !slices.Equal(keys, []string{releaseMBID}) {
		t.Fatalf("recording search returned editions %v", keys)
	}
	found := matchingLayoutIncomingRelease(keys[0], 1, "{}")
	found.Tracks[0].RecordingProviderKey = recordingMBID
	hits, err := (catalog.Candidates{Shortlist: keys, Layouts: []catalogdb.MatchingRelease{found}}).Prepare(mbcatalog.Catalog{}, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	layout, pairs, err := calculateMatchingLayout(t.Context(), captures, hits, matchingScoringOptions{threshold: .7}, true)
	if err != nil || len(pairs) != 1 || pairs[0].RecordingID != recordingMBID || !slices.Equal(pairs[0].SourceRecordingMBIDs, []string{recordingMBID}) {
		t.Fatalf("expected the tagged recording in the scoring graph: %+v, %v", pairs, err)
	}
	pair := pairs[0]
	if pair.AssignmentInput.AcoustIDScore != nil || pair.AssignmentScore.TotalWeight != 4 ||
		pair.AssignmentScore.Confidence != 0 || pair.suggested ||
		layout.Decision.Status != MatchingLayoutSelectionNone || len(layout.Assignments) != 0 {
		t.Fatalf("tag hit with a wrong title: layout=%+v pair=%+v", layout, pair)
	}
}

func TestCurrentFallbackRequiresExhaustion(t *testing.T) {
	t.Parallel()
	capture := matchingLayoutIncomingCapture(domain.MediaVariantID{1}, uuid.New(), 1)
	capture.Tags = json.RawMessage(`{"ALBUM":["Album"],"TITLE":["Track 1"],"TRACKNUMBER":["1"]}`)
	captures := []persistence.IncomingGroupingCapture{capture}
	partial := matchingLayoutIncomingRelease("partial", 2, `{}`)
	full := matchingLayoutIncomingRelease("full", 1, `{}`)
	makeStage := func(index int, kind string, releases ...catalogdb.MatchingRelease) persistence.CurrentFallbackStageInput {
		providerKind, _, _ := policy.ProviderKindForFallbackStage(kind)
		stage := persistence.CurrentFallbackStageInput{
			Index: index,
			Fact: persistence.MatchingFallbackStageFact{
				Stage:  policy.TypedFallbackQueryStage{Kind: kind, Query: kind + ":query", Limit: 10},
				Result: persistence.MatchingFallbackUniverse{Kind: providerKind, Version: persistence.MatchingFallbackUniverseVersion},
			},
		}
		for _, release := range releases {
			stage.Shortlist = append(stage.Shortlist, release.ProviderKey)
			stage.Fact.Result.ReleaseIDs = append(stage.Fact.Result.ReleaseIDs, release.ProviderKey)
			stage.Projection.Releases = append(stage.Projection.Releases, release)
		}
		addDirectRecordings(&stage.Projection)
		stage.Witness.StageIndex = index
		stage.Witness.RankedReleaseIDs = stage.Shortlist
		return stage
	}
	t.Run("empty cache-only selection requires a receipt", func(t *testing.T) {
		members := persistence.MatchingMembersFromCaptures(captures)
		provider := mbcatalog.Catalog{Transport: struct{ mbcatalog.Transport }{}, Artist: &mbcatalog.ArtistSelection{}}
		if _, err := provider.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
			t.Errorf("unconfirmed artist: %v", err)
		}
		provider.Artist.ReleaseIDs = []string{}
		if _, err := provider.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
			t.Errorf("empty artist list without a witness: %v", err)
		}
		provider.Artist = nil
		provider.Stages = []persistence.CurrentFallbackStageInput{makeStage(0, "album")}
		stage := &provider.Stages[0]
		stage.Witness.RankedReleaseIDs = []string{}
		stage.Witness.StageFactSHA256 = fmt.Sprintf("%064x", 1)
		if _, err := provider.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
			t.Errorf("missing result lists: %v", err)
		}
		stage.Fact.Result.ReleaseIDs = []string{}
		stage.Fact.Result.Hits = []persistence.MatchingFallbackUniverseHit{}
		digest, err := stage.Fact.Digest()
		if err != nil {
			t.Fatal(err)
		}
		stage.Witness.StageFactSHA256 = digest
		if got, err := provider.Candidates(t.Context(), members, domain.CacheOnly); err != nil || len(got.Releases) != 0 {
			t.Fatalf("accepted empty stage: %v, releases=%d", err, len(got.Releases))
		}
		empty := persistence.CurrentFallbackCalculationInput{
			Target: persistence.CurrentArtistCalculationInput{PairThreshold: .7, ScoringCaptures: captures},
			Stages: provider.Stages, Exhausted: true,
		}
		if key, err := currentFallbackScoreKey(t.Context(), empty); err != nil || key == "" {
			t.Fatalf("confirmed empty stage has no key: %v", err)
		}
		stage.Fact.Stage.Query = "different query"
		if _, err := provider.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
			t.Errorf("unconfirmed stage: %v", err)
		}
		if key, err := currentFallbackScoreKey(t.Context(), empty); err != nil || key != "" {
			t.Fatalf("unconfirmed empty stage returned a key: %q, %v", key, err)
		}
	})
	baseInput := persistence.CurrentFallbackCalculationInput{
		Target: persistence.CurrentArtistCalculationInput{PairThreshold: .7, ScoringCaptures: captures},
	}

	t.Run("a complete edition never ends acquisition early", func(t *testing.T) {
		input := baseInput
		input.Stages = []persistence.CurrentFallbackStageInput{makeStage(0, "album", full)}
		result, err := CalculateCurrentFallbackLayout(t.Context(), input)
		if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionNone || result.Layout.ScoredPairs != 0 {
			t.Fatalf("fallback scored a non-terminal stage: %+v, %v", result, err)
		}
		if _, err := CurrentFallbackTerminalResult(input, result); err == nil {
			t.Fatal("non-exhausted fallback produced a terminal witness")
		}

		// Compare two exhausted candidate sets for the same file. A tie can
		// replace its position without changing the number of assignments.
		file := capture
		file.Tags = json.RawMessage(`{"ALBUM":["Album"],"ARTIST":["Artist"],"TITLE":["Track 1"],"TRACKNUMBER":["1"],"ISRC":["XXABC2600001"]}`)
		input.Target.ScoringCaptures = []persistence.IncomingGroupingCapture{file}
		input.Stages = append(input.Stages, makeStage(1, "isrc", partial), makeStage(2, "track", full))
		input.Exhausted = true
		before, err := CalculateCurrentFallbackLayout(t.Context(), input)
		if err != nil || len(before.Layout.Assignments) != 1 || before.Layout.Assignments[0].ProviderTrackID != full.Tracks[0].ID {
			t.Fatalf("before artist release search: %+v, %v", before, err)
		}
		peer := matchingLayoutIncomingRelease("another", 1, "{}")
		input.Stages = append(input.Stages, makeStage(3, "artist_releases", peer))
		after, err := CalculateCurrentFallbackLayout(t.Context(), input)
		if err != nil || after.StageIndex != 3 || !after.Layout.Decision.tied || after.Layout.ScoredPairs != 4 ||
			len(after.Layout.Assignments) != 1 || after.Layout.Assignments[0].FileMemberID != before.Layout.Assignments[0].FileMemberID ||
			after.Layout.Assignments[0].ProviderTrackID != peer.Tracks[0].ID {
			t.Fatalf("unexpected replacement after expanding the search: %+v, %v", after, err)
		}
	})

	t.Run("later edition wins across the uncapped universe and is scored only once", func(t *testing.T) {
		input := baseInput
		input.Exhausted = true
		early := matchingLayoutIncomingRelease("zz-early", 1, `{}`)
		crowded := make([]catalogdb.MatchingRelease, 0, MatchingReleaseShortlistLimit+1)
		for i := range MatchingReleaseShortlistLimit {
			crowded = append(crowded, matchingLayoutIncomingRelease(fmt.Sprintf("edition-%02d", i), 2, `{}`))
		}
		// Last in the stage but highest global rank: better position coverage
		// than the two-position editions, and ahead of the tied early edition.
		winner := matchingLayoutIncomingRelease("z-full", 1, `{}`)
		crowded = append(crowded, winner)
		input.Stages = []persistence.CurrentFallbackStageInput{
			makeStage(0, "album", partial, early), makeStage(1, "isrc", crowded...), makeStage(2, "track", winner),
		}
		input.Stages[0].Fact.Result.Hits = []persistence.MatchingFallbackUniverseHit{
			{ID: early.ProviderKey, Score: new(100.0)},
		}
		input.Stages[2].Fact.Result.Hits = []persistence.MatchingFallbackUniverseHit{
			{ID: winner.Tracks[0].RecordingProviderKey, ReleaseIDs: []string{winner.ProviderKey}, Score: new(0.0)},
		}
		keys, err := RankCurrentFallbackReleases(captures, crowded)
		if err != nil || len(keys) != len(crowded) || !slices.Contains(keys, winner.ProviderKey) {
			t.Fatalf("stage omitted release identities: %v, %v", keys, err)
		}
		result, err := CalculateCurrentFallbackLayout(t.Context(), input)
		if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionSelected ||
			result.StageIndex != 1 || result.Layout.Decision.ReleaseID != winner.ProviderKey {
			t.Fatalf("global fallback selected the wrong release or stage: %+v, %v", result, err)
		}
		wantPairs := 2*(MatchingReleaseShortlistLimit+1) + 2
		if result.Layout.ScoredPairs != wantPairs {
			t.Fatalf("scored %d pairs, want %d", result.Layout.ScoredPairs, wantPairs)
		}
		terminal, err := CurrentFallbackTerminalResult(input, result)
		if err != nil || terminal.Witness.Completion != "exhausted" || len(terminal.Witness.ScoredStages) != len(input.Stages) ||
			terminal.Witness.SelectedStageIndex == nil || *terminal.Witness.SelectedStageIndex != 1 {
			t.Fatalf("incorrect terminal fallback witness: %+v, %v", terminal.Witness, err)
		}
		// The stored winner is unchanged, but a competitor from the first
		// stage now has exact coverage. Rebuild from the witness alone.
		input.Target.Projection.Releases = append([]catalogdb.MatchingRelease{partial, early}, crowded...)
		addDirectRecordings(&input.Target.Projection)
		header := persistence.IncomingMatchEvaluationHeader{ResultKind: persistence.MatchingFallbackCurrentResultKind, CurrentFallbackInput: &terminal.Witness}
		unchanged, err := MatchingApplyKey(t.Context(), input.Target, header)
		if err != nil || unchanged == "" || unchanged != result.ScoreKey {
			t.Fatalf("accepted union changed without new inputs: %v", err)
		}
		competitor := partial
		competitor.Tracks = competitor.Tracks[:1]
		input.Target.GroupID = uuid.New()
		input.Target.Projection.ProjectionEntities = nil
		input.Target.Projection.Releases = append([]catalogdb.MatchingRelease{competitor, early}, crowded...)
		addDirectRecordings(&input.Target.Projection)
		terminal.Witness.ScoredStages = append(terminal.Witness.ScoredStages, persistence.CurrentFallbackScoredStageV1{
			StageIndex: len(input.Stages), RankedReleaseIDs: []string{}, StageFactSHA256: fmt.Sprintf("%064x", 1),
		})
		changed, err := MatchingApplyKey(t.Context(), input.Target, header)
		if err != nil || changed == unchanged {
			t.Fatalf("losing competitor was omitted from the apply projection: %v", err)
		}
		raw, err := ReevaluateCurrentMatching(t.Context(), input.Target, persistence.IncomingMatchEvaluationHeader{
			ResultKind: persistence.MatchingFallbackCurrentResultKind, CurrentFallbackInput: &terminal.Witness,
		})
		if err != nil {
			t.Fatal(err)
		}
		fresh, err := DecodeMatchingDecision(raw)
		if err != nil || fresh.SelectedRelease == nil || fresh.SelectedRelease.ProviderReleaseID != competitor.ID {
			t.Fatalf("apply missed the changed competitor: %+v, %v", fresh, err)
		}
	})

	t.Run("empty artist recovery tie selects stable ID across stages", func(t *testing.T) {
		input := baseInput
		input.Exhausted = true
		input.Target.GroupID = uuid.New()
		peer := matchingLayoutIncomingRelease("peer", 1, "{}")
		input.Stages = []persistence.CurrentFallbackStageInput{makeStage(0, "album", peer), makeStage(1, "track", full)}
		input.Stages[1].Witness.Recovery = true
		var reserved string
		reserve := func(key string) error {
			if reserved != "" {
				t.Fatal("resumed fallback attempted another score reservation")
			}
			reserved = key
			return nil
		}
		result, err := calculateCurrentFallbackLayout(t.Context(), input, reserve, nil)
		if err != nil || result.StageIndex != 1 || !result.Layout.Decision.tied || result.Layout.Decision.ReleaseID != full.ProviderKey {
			t.Fatalf("wrong recovery winner: %+v, %v", result, err)
		}
		terminal, err := CurrentFallbackTerminalResult(input, result)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := DecodeMatchingDecision(terminal.Evidence)
		if err != nil || decision.Outcome != MatchingDecisionOutcomeUnique || len(decision.Assignments) != 1 ||
			decision.Assignments[0].ProviderTrackID != full.Tracks[0].ID {
			t.Fatalf("tie outcome: %+v, %v", decision, err)
		}
		saved := terminal.Scored
		if saved == nil || reserved == "" || saved.Key != reserved || saved.Outcome != "unique" {
			t.Fatalf("missing reserved decision: %+v", saved)
		}
		// Different discovery order, identical competitors. Rebuild provenance
		// and positions from this delivery without another score.
		input.Stages = []persistence.CurrentFallbackStageInput{makeStage(0, "album", full), makeStage(1, "track", peer)}
		restored, err := calculateCurrentFallbackLayout(t.Context(), input, reserve, saved)
		if err != nil || restored.Layout.ScoredPairs != 0 || restored.StageIndex != 0 {
			t.Fatalf("resume: %+v, %v", restored, err)
		}
		fresh, err := CurrentFallbackTerminalResult(input, restored)
		if err != nil || fresh.Scored != nil || !slices.Equal(fresh.Evidence, terminal.Evidence) ||
			fresh.Witness.SelectedStageIndex == nil || *fresh.Witness.SelectedStageIndex != 0 {
			t.Fatalf("stale provenance or changed decision: %+v, %v", fresh, err)
		}
		bad := *saved
		bad.Assignments = slices.Clone(saved.Assignments)
		bad.Assignments[0].Position++
		if _, err := calculateCurrentFallbackLayout(t.Context(), input, reserve, &bad); err == nil {
			t.Fatal("accepted a saved assignment outside its original position")
		}
		input.Stages[1].Projection.Releases = nil
		if key, err := currentFallbackScoreKey(t.Context(), input); err != nil || key != "" {
			t.Fatalf("incomplete scope returned a key: %q, %v", key, err)
		}
		if _, err := calculateCurrentFallbackLayout(t.Context(), input, reserve, saved); !errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) || errors.Is(err, persistence.ErrCurrentFallbackScoreChanged) {
			t.Fatalf("missing hydration discarded the pending decision: %v", err)
		}
		input.Stages[1] = makeStage(1, "track", matchingLayoutIncomingRelease("peer", 2, "{}"))
		for _, stages := range [][]persistence.CurrentFallbackStageInput{input.Stages, nil} {
			input.Stages = stages
			if key, err := currentFallbackScoreKey(t.Context(), input); err != nil || key == "" || key == reserved {
				t.Fatalf("changed universe not detected: %q, %v", key, err)
			}
			if _, err := calculateCurrentFallbackLayout(t.Context(), input, reserve, saved); !errors.Is(err, persistence.ErrCurrentFallbackScoreChanged) {
				t.Fatalf("changed universe retained the pending decision: %v", err)
			}
		}
	})
	t.Run("missing hydration fails closed even when another stage has the edition", func(t *testing.T) {
		input := baseInput
		input.Exhausted = true
		input.Stages = []persistence.CurrentFallbackStageInput{makeStage(0, "album", full), makeStage(1, "isrc", full)}
		input.Stages[1].Projection.Releases = nil
		result, err := CalculateCurrentFallbackLayout(t.Context(), input)
		if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionIndeterminate || result.Layout.ScoredPairs != 0 {
			t.Fatalf("fallback silently ignored missing stage hydration: %+v, %v", result, err)
		}
	})

	t.Run("duplicate copies do not claim exact full-edition coverage", func(t *testing.T) {
		input := baseInput
		input.Exhausted = true
		copyCapture := matchingLayoutIncomingCapture(domain.MediaVariantID{2}, uuid.New(), 1)
		input.Target.ScoringCaptures = []persistence.IncomingGroupingCapture{capture, copyCapture}
		input.Stages = []persistence.CurrentFallbackStageInput{makeStage(0, "album", full)}
		result, err := CalculateCurrentFallbackLayout(t.Context(), input)
		if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionSelected ||
			len(result.Layout.Assignments) != 2 {
			t.Fatalf("fallback mislabeled duplicate copies: %+v, %v", result, err)
		}
		terminal, err := CurrentFallbackTerminalResult(input, result)
		if err != nil || terminal.Witness.Completion != "exhausted" {
			t.Fatalf("incorrect terminal disposition for duplicate copies: %+v, %v", terminal.Witness, err)
		}
	})

	t.Run("terminal inventory witnesses the last stage even without a winner", func(t *testing.T) {
		input := baseInput
		input.Exhausted = true
		input.Target.PairThreshold = 1
		reject := func(key string) catalogdb.MatchingRelease {
			release := matchingLayoutIncomingRelease(key, 1, `{}`)
			release.Name = "Unrelated"
			release.Tracks[0].RecordingTitle = "Another song"
			return release
		}
		last := reject("last")
		input.Stages = []persistence.CurrentFallbackStageInput{
			makeStage(0, "album", reject("first")), makeStage(1, "track", last),
		}
		result, err := calculateCurrentFallbackLayout(t.Context(), input, func(string) error { return nil }, nil)
		if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionNone || result.Layout.ScoredPairs != 2 {
			t.Fatalf("fallback did not score both nonqualifying editions: %+v, %v", result, err)
		}
		terminal, err := CurrentFallbackTerminalResult(input, result)
		inventory := terminal.Witness.TerminalInventory
		if err != nil || terminal.Witness.Completion != "exhausted" || terminal.Witness.SelectedStageIndex != nil ||
			inventory == nil || inventory.StageIndex != 1 || !slices.Equal(inventory.ReleaseIDs, []string{last.ProviderKey}) {
			t.Fatalf("wrong no-match review inventory: %+v, %v", terminal.Witness, err)
		}
		if terminal.Scored == nil || terminal.Scored.Outcome != "infeasible" || terminal.Scored.Assignments == nil {
			t.Fatalf("missing reserved no-match: %+v", terminal.Scored)
		}
		restored, err := calculateCurrentFallbackLayout(t.Context(), input, nil, terminal.Scored)
		if err != nil || restored.Layout.ScoredPairs != 0 {
			t.Fatalf("resumed no-match: %+v, %v", restored, err)
		}
		fresh, err := CurrentFallbackTerminalResult(input, restored)
		if err != nil || fresh.Scored != nil || !slices.Equal(fresh.Evidence, terminal.Evidence) {
			t.Fatalf("changed no-match: %+v, %v", fresh, err)
		}
	})
}
