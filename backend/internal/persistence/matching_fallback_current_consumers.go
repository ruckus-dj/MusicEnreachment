package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// currentFallbackReviewScope keeps ranked automatic authority distinct from
// the terminal manual inventory. It carries no previously computed facts.
type currentFallbackReviewScope struct {
	decision    *persistedMatchingDecision
	fullEdition bool
	releaseIDs  []string
}

func currentFallbackScope(header IncomingMatchEvaluationHeader) (currentFallbackReviewScope, error) {
	var scope currentFallbackReviewScope
	input := header.CurrentFallbackInput
	if header.ResultKind != MatchingFallbackCurrentResultKind || input == nil {
		return scope, ErrIncomingMatchConflict
	}
	var envelope struct {
		FullEdition *bool `json:"fallback_full_edition"`
	}
	if err := json.Unmarshal(header.EvaluationEvidence, &envelope); err != nil || envelope.FullEdition == nil {
		return scope, ErrIncomingMatchConflict
	}
	scope.fullEdition = *envelope.FullEdition
	switch input.Completion {
	case "no_query":
		if input.TerminalInventory != nil || input.SelectedStageIndex != nil || scope.fullEdition || len(input.ScoredStages) != 0 {
			return scope, ErrIncomingMatchConflict
		}
		return scope, nil
	case "full_edition":
		if input.TerminalInventory != nil || input.SelectedStageIndex == nil || !scope.fullEdition {
			return scope, ErrIncomingMatchConflict
		}
	case "exhausted":
		if input.TerminalInventory == nil || !validMatchingReleaseIDs(input.TerminalInventory.ReleaseIDs) {
			return scope, ErrIncomingMatchConflict
		}
		scope.releaseIDs = slices.Clone(input.TerminalInventory.ReleaseIDs)
	default:
		return scope, ErrIncomingMatchConflict
	}
	if input.SelectedStageIndex == nil {
		if scope.fullEdition {
			return scope, ErrIncomingMatchConflict
		}
		return scope, nil
	}
	decision, err := decodePersistedMatchingDecision(header.EvaluationEvidence)
	if err != nil {
		return scope, fmt.Errorf("decode current fallback selection: %w: %w", ErrIncomingMatchConflict, err)
	}
	if decision.GroupID != header.GroupID ||
		decision.SplitLeftovers && !scope.fullEdition {
		return scope, ErrIncomingMatchConflict
	}
	key := decision.SelectedRelease.ProviderReleaseKey
	var firstStage *int
	for i, stage := range input.ScoredStages {
		if !validMatchingReleaseIDs(stage.RankedReleaseIDs) || i > 0 && input.ScoredStages[i-1].StageIndex >= stage.StageIndex {
			return scope, ErrIncomingMatchConflict
		}
		if _, ok := slices.BinarySearch(stage.RankedReleaseIDs, key); ok && firstStage == nil {
			firstStage = &stage.StageIndex
		}
	}
	if firstStage == nil || *firstStage != *input.SelectedStageIndex {
		return scope, ErrIncomingMatchConflict
	}
	scope.decision = &decision
	if index, exists := slices.BinarySearch(scope.releaseIDs, key); !exists {
		scope.releaseIDs = slices.Insert(scope.releaseIDs, index, key)
	}
	return scope, nil
}

func validMatchingReleaseIDs(ids []string) bool {
	if ids == nil || !slices.IsSorted(ids) {
		return false
	}
	for i, id := range ids {
		if !validCanonicalID(id) || i > 0 && ids[i-1] == id {
			return false
		}
	}
	return true
}

func currentManualReleaseAllowed(header IncomingMatchEvaluationHeader, key string) (bool, error) {
	if header.ResultKind == MatchingArtistCurrentResultKind && header.CurrentArtistInput != nil {
		_, allowed := slices.BinarySearch(header.CurrentArtistInput.ReleaseIDs, key)
		return allowed, nil
	}
	scope, err := currentFallbackScope(header)
	_, allowed := slices.BinarySearch(scope.releaseIDs, key)
	return allowed, err
}

func currentFallbackSelectedDecision(header IncomingMatchEvaluationHeader) (persistedMatchingDecision, bool, error) {
	scope, err := currentFallbackScope(header)
	if err != nil {
		return persistedMatchingDecision{}, false, err
	}
	if scope.decision == nil {
		return persistedMatchingDecision{}, false, ErrIncomingMatchConflict
	}
	return *scope.decision, scope.fullEdition, nil
}

func readFallbackCurrentReviewEvidence(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader, members []domain.MediaVariantID, captures []IncomingGroupingCapture) (json.RawMessage, *IncomingMatchFallbackReviewInputs, error) {
	scope, err := currentFallbackScope(header)
	if err != nil {
		return nil, nil, err
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(header.EvaluationEvidence, &envelope); err != nil {
		return nil, nil, fmt.Errorf("read current fallback review envelope: %w", err)
	}
	// Review proposals are a response projection, not authorization. Build it
	// from current layouts even when no historical proposal was persisted.
	delete(envelope, "review_proposal")
	graph, err := readFallbackCurrentReviewLayouts(ctx, tx, header.ProviderID, scope.releaseIDs)
	if err != nil {
		return nil, nil, err
	}
	proposal := manualProposal{Version: 1, GroupID: header.GroupID}
	for _, release := range graph.Releases {
		layout := manualProposalRelease{
			ProviderReleaseID: release.ID, ReleaseID: release.ProviderKey, Title: release.Name, TracklistComplete: true,
			Positions: make([]manualProposalPosition, 0, len(release.Tracks)),
		}
		for _, track := range release.Tracks {
			layout.Positions = append(layout.Positions, manualProposalPosition{
				TrackID: track.ID, Medium: track.Medium, Position: track.Position, RecordingID: track.RecordingProviderKey,
				DisplayedNumber: track.DisplayedNumber, Title: track.TrackTitle,
			})
		}
		proposal.Releases = append(proposal.Releases, layout)
		if scope.decision != nil && fallbackDecisionFitsCurrentRelease(*scope.decision, scope.fullEdition, release) {
			selected := layout
			proposal.SelectedRelease = &selected
		}
	}
	if len(proposal.Releases) == 0 {
		evidence, err := json.Marshal(envelope)
		return evidence, nil, err
	}
	tags := make(map[domain.MediaVariantID]json.RawMessage, len(members))
	for _, capture := range captures {
		if capture.VariantID == nil {
			continue
		}
		if _, exists := tags[*capture.VariantID]; !exists {
			tags[*capture.VariantID] = capture.Tags
		}
	}
	for _, id := range members {
		proposal.Files = append(proposal.Files, manualProposalFile{FileMemberID: id, RawTags: tags[id], Diagnostics: json.RawMessage(`[]`)})
	}
	envelope["review_proposal"], err = json.Marshal(proposal)
	if err != nil {
		return nil, nil, fmt.Errorf("encode current fallback review proposal: %w", err)
	}
	evidence, err := json.Marshal(envelope)
	if err != nil || proposal.SelectedRelease == nil {
		return evidence, nil, err
	}
	scoring, err := readCurrentFallbackReviewScoring(ctx, tx, header, *proposal.SelectedRelease, graph.Source, members, captures)
	return evidence, scoring, err
}

func readCurrentFallbackReviewScoring(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader, selected manualProposalRelease, source ProviderSource, members []domain.MediaVariantID, captures []IncomingGroupingCapture) (*IncomingMatchFallbackReviewInputs, error) {
	// Scope has already validated the selection against the witness's exact
	// ranked stage. The terminal list has no confidence semantics, including
	// alternatives that also happened to occur in an earlier ranked stage.
	stage := header.CurrentFallbackInput.SelectedStageIndex
	if stage == nil {
		return nil, nil
	}
	fact, err := readMatchingFallbackStageFact(ctx, tx, header.TargetRunID, *stage)
	if err != nil {
		return nil, err
	}
	if fact == nil || fact.Stage.Query == "" || !slices.Contains(fact.Result.ReleaseIDs, selected.ReleaseID) {
		return nil, nil
	}
	projection, err := readCurrentArtistMatchingProjection(ctx, tx, source, []string{selected.ReleaseID})
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		return nil, nil // The track layout is still available for manual review.
	}
	if err != nil {
		return nil, err
	}
	if len(projection.Releases) != 1 || projection.Releases[0].ID != selected.ProviderReleaseID {
		return nil, nil
	}
	var ready []IncomingGroupingCapture
	readyMembers := make(map[domain.MediaVariantID]bool, len(members))
	for _, capture := range captures {
		if capture.VariantID != nil && capture.Ready && capture.CaptureAnalysisID != nil {
			ready = append(ready, capture)
			readyMembers[*capture.VariantID] = true
		}
	}
	for _, id := range members {
		if !readyMembers[id] {
			return nil, nil
		}
	}
	// Match calculation's handling of equivalent locations. No previous
	// target hash or threshold is used to gate confidence in live facts.
	_, scoring, err := projectCurrentArtistTarget(CurrentArtistCalculationInput{GroupID: header.GroupID, Captures: ready}, "")
	if errors.Is(err, ErrIncomingMatchConflict) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &IncomingMatchFallbackReviewInputs{
		IncomingMatchCurrentReviewInputs: IncomingMatchCurrentReviewInputs{Captures: scoring, Projection: projection},
		Fact:                             *fact,
	}, nil
}

func readFallbackCurrentReviewLayouts(ctx context.Context, tx bun.Tx, providerID uuid.UUID, keys []string) (ProviderMatchingSnapshot, error) {
	var graph ProviderMatchingSnapshot
	if len(keys) == 0 {
		return graph, nil
	}
	source, err := readCurrentArtistSource(ctx, tx, false)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return graph, nil
	}
	if err != nil {
		return graph, err
	}
	if source.ProviderID != providerID {
		return graph, nil
	}
	graph.Source = source
	if err := readMatchingReleases(ctx, tx, source.ID, source.ProviderID, keys, &graph.Releases); err != nil {
		return graph, fmt.Errorf("read current fallback review layouts: %w", err)
	}
	graph.Releases = slices.DeleteFunc(graph.Releases, func(release catalogdb.MatchingRelease) bool {
		return !release.Complete || !canonicalMatchingReleaseComplete(release)
	})
	// Terminal alternatives need the current release-owned layout, not direct
	// recording cards. These layouts are not passed to any review scorer.
	applyCanonicalMatchingTrackProjections(graph.Releases, nil)
	return graph, nil
}

func fallbackDecisionFitsCurrentRelease(decision persistedMatchingDecision, fullEdition bool, release catalogdb.MatchingRelease) bool {
	if decision.SelectedRelease == nil || release.ID != decision.SelectedRelease.ProviderReleaseID ||
		release.ProviderKey != decision.SelectedRelease.ProviderReleaseKey || !release.Complete {
		return false
	}
	if fullEdition && matchingDecisionCoversWholeSelectedTracklist(decision, release) != nil {
		return false
	}
	byTrack := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack, len(release.Tracks))
	for _, track := range release.Tracks {
		byTrack[track.ID] = track
	}
	for _, choice := range decision.Assignments {
		track, exists := byTrack[choice.ProviderTrackID]
		if !exists || track.Medium+1 != choice.Medium || track.Position+1 != choice.Position {
			return false
		}
	}
	return true
}
