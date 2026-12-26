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
// the full manual inventory. It carries no previously computed facts.
type currentFallbackReviewScope struct {
	decision   *persistedMatchingDecision
	releaseIDs []string
}

func currentFallbackScope(header IncomingMatchEvaluationHeader) (currentFallbackReviewScope, error) {
	var scope currentFallbackReviewScope
	input := header.CurrentFallbackInput
	if header.ResultKind != MatchingFallbackCurrentResultKind || input == nil {
		return scope, ErrIncomingMatchConflict
	}
	switch input.Completion {
	case "no_query":
		if input.TerminalInventory != nil || input.SelectedStageIndex != nil || len(input.ScoredStages) != 0 {
			return scope, ErrIncomingMatchConflict
		}
		return scope, nil
	case "exhausted":
		if input.TerminalInventory == nil || !validMatchingReleaseIDs(input.TerminalInventory.ReleaseIDs) ||
			len(input.ScoredStages) == 0 || input.TerminalInventory.StageIndex != input.ScoredStages[len(input.ScoredStages)-1].StageIndex {
			return scope, ErrIncomingMatchConflict
		}
		scope.releaseIDs = slices.Clone(input.TerminalInventory.ReleaseIDs)
		for i, stage := range input.ScoredStages {
			if !validMatchingReleaseIDs(stage.RankedReleaseIDs) || i > 0 && input.ScoredStages[i-1].StageIndex >= stage.StageIndex {
				return scope, ErrIncomingMatchConflict
			}
			scope.releaseIDs = append(scope.releaseIDs, stage.RankedReleaseIDs...)
		}
		slices.Sort(scope.releaseIDs)
		scope.releaseIDs = slices.Compact(scope.releaseIDs)
	default:
		return scope, ErrIncomingMatchConflict
	}
	if input.SelectedStageIndex == nil {
		return scope, nil
	}
	decision, err := decodePersistedMatchingDecision(header.EvaluationEvidence)
	if err != nil {
		return scope, fmt.Errorf("decode current fallback selection: %w: %w", ErrIncomingMatchConflict, err)
	}
	if decision.GroupID != header.GroupID {
		return scope, ErrIncomingMatchConflict
	}
	key := decision.SelectedRelease.ProviderReleaseKey
	var firstStage *int
	for _, stage := range input.ScoredStages {
		if _, ok := slices.BinarySearch(stage.RankedReleaseIDs, key); ok && firstStage == nil {
			firstStage = &stage.StageIndex
		}
	}
	if firstStage == nil || *firstStage != *input.SelectedStageIndex {
		return scope, ErrIncomingMatchConflict
	}
	scope.decision = &decision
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

func currentFallbackSelectedDecision(header IncomingMatchEvaluationHeader) (persistedMatchingDecision, error) {
	scope, err := currentFallbackScope(header)
	if err != nil {
		return persistedMatchingDecision{}, err
	}
	if scope.decision == nil {
		return persistedMatchingDecision{}, ErrIncomingMatchConflict
	}
	return *scope.decision, nil
}

func readFallbackCurrentReviewEvidence(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader, members []domain.MediaVariantID, captures []IncomingGroupingCapture) (json.RawMessage, *IncomingMatchCurrentReviewInputs, error) {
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
			ProviderReleaseID: release.ID, ReleaseID: release.ProviderKey, Title: release.FullTitle(), TracklistComplete: true,
			Positions: make([]manualProposalPosition, 0, len(release.Tracks)),
		}
		for _, track := range release.Tracks {
			layout.Positions = append(layout.Positions, manualProposalPosition{
				TrackID: track.ID, Medium: track.Medium, Position: track.Position, RecordingID: track.RecordingProviderKey,
				DisplayedNumber: track.DisplayedNumber, Title: track.TrackTitle,
			})
		}
		proposal.Releases = append(proposal.Releases, layout)
		if scope.decision != nil && fallbackDecisionFitsCurrentRelease(*scope.decision, release) {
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
	if err != nil {
		return nil, nil, err
	}
	scoring, err := readCurrentFallbackReviewScoring(ctx, tx, header.GroupID, graph, members, captures)
	return evidence, scoring, err
}

func readCurrentFallbackReviewScoring(ctx context.Context, tx bun.Tx, groupID uuid.UUID, projection ProviderMatchingSnapshot, members []domain.MediaVariantID, captures []IncomingGroupingCapture) (*IncomingMatchCurrentReviewInputs, error) {
	// Missing cards leave an edition visible for hydration without suppressing
	// scores for the other editions in the same detached snapshot.
	required, err := MatchingRequiredRecordingIDs(projection.Releases)
	if err != nil {
		return nil, err
	}
	cards, missing, err := readCurrentMatchingRecordingCards(ctx, tx, projection.Source, required)
	if err != nil {
		return nil, err
	}
	projection.Releases = slices.DeleteFunc(projection.Releases, func(release catalogdb.MatchingRelease) bool {
		for _, track := range release.Tracks {
			if slices.Contains(missing, track.RecordingProviderKey) {
				return true
			}
		}
		return false
	})
	if len(projection.Releases) == 0 {
		return nil, nil
	}
	for i := range projection.Releases {
		canonicalMatchingReleaseCredits(&projection.Releases[i])
	}
	applyCanonicalMatchingTrackProjections(projection.Releases, cards)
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
	_, scoring, err := projectCurrentArtistTarget(CurrentArtistCalculationInput{GroupID: groupID, Captures: ready}, "")
	if errors.Is(err, ErrIncomingMatchConflict) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &IncomingMatchCurrentReviewInputs{Captures: scoring, Projection: projection}, nil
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
	// Layouts remain available independently of direct recording cards.
	applyCanonicalMatchingTrackProjections(graph.Releases, nil)
	return graph, nil
}

func fallbackDecisionFitsCurrentRelease(decision persistedMatchingDecision, release catalogdb.MatchingRelease) bool {
	if decision.SelectedRelease == nil || release.ID != decision.SelectedRelease.ProviderReleaseID ||
		release.ProviderKey != decision.SelectedRelease.ProviderReleaseKey || !release.Complete {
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
