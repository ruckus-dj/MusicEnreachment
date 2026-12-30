package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var ErrIncomingMatchingSearchBusy = fmt.Errorf("incoming catalog search in progress: %w", persistence.ErrIncomingMatchConflict)

// A missing result or two nil fields mean the search is still pending.
// Only a terminal failure allows moving on without a decision.
type catalogSearchResult struct {
	code     string
	decision *MatchingEvaluationDecision
	finalErr error
}

// The caller supplies results from one current group revision and generation.
// The selected code points to a single intact decision, including partial matches.
func chooseMatchingCatalog(
	groupID uuid.UUID,
	policies []persistence.CatalogPolicy,
	results map[string]catalogSearchResult,
) (string, MatchingGroupDecision) {
	outcomes := make(map[string]persistence.CatalogOutcome, len(results))
	for code, result := range results {
		if result.code != code {
			continue
		}
		if result.decision == nil {
			outcomes[code] = persistence.CatalogOutcome{Failed: result.finalErr != nil}
		} else if result.finalErr == nil && result.decision.GroupID == groupID && validateMatchingEvaluationDecision(*result.decision) == nil {
			outcomes[code] = persistence.CatalogOutcome{Outcome: string(result.decision.Outcome)}
		}
	}
	code, pending := persistence.ChooseMatchingCatalog(policies, outcomes)
	if pending {
		return "", MatchingDecisionDeferred
	}
	if code != "" {
		return code, MatchingDecisionSelected
	}
	return "", MatchingDecisionReview
}

func identificationComplete(identified []domain.IdentificationResult) bool {
	for _, identification := range identified {
		switch identification.State {
		case domain.IdentificationReady, domain.IdentificationSkipped, domain.IdentificationFailed, domain.IdentificationCancelled:
		default:
			return false
		}
	}
	return true
}

// Called only after identifyMatchingGroup has resolved every available fingerprint.
func startCatalogSearches(
	ctx context.Context,
	policies []persistence.CatalogPolicy,
	search func(context.Context, string) (decision *MatchingEvaluationDecision, finalErr error),
) <-chan catalogSearchResult {
	results := make(chan catalogSearchResult, len(policies))

	var searches sync.WaitGroup
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		searches.Go(func() {
			if ctx.Err() != nil {
				return
			}
			decision, err := search(ctx, policy.Code)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				decision, err = nil, nil
			}
			if ctx.Err() == nil {
				results <- catalogSearchResult{code: policy.Code, decision: decision, finalErr: err}
			}
		})
	}
	go func() {
		searches.Wait()
		close(results)
	}()
	return results
}

// A normal generation starts both branches. A wake from a terminal MusicBrainz
// failure already has its MusicBrainz answer and must never admit a second run.
func (service *IncomingMatchingReconciliation) searchCurrentCatalogs(ctx context.Context, group persistence.IncomingMatchingReconcileGroup,
	captures []persistence.IncomingGroupingCapture, delivery IncomingMatchingReconcileDelivery, generation int64,
) error {
	groupID := group.Group.ID
	// Separate River events can observe the same pending group. Only the
	// active delivery should identify files and start work for this group.
	if _, busy := service.searching.LoadOrStore(groupID, struct{}{}); busy {
		return ErrIncomingMatchingSearchBusy
	}
	defer service.searching.Delete(groupID)

	// The initial fingerprint wait belongs to the open generation. After
	// ACK use only accepted responses for these exact fingerprint keys.
	var identified map[domain.MediaVariantID]domain.MusicBrainzIDs
	var err error
	if delivery.scheduledSearchID != uuid.Nil {
		reader, ok := service.snapshots.(interface {
			LoadMatchingIdentification(context.Context, []persistence.IncomingGroupingCapture) error
		})
		if !ok {
			return errors.New("scheduled matching identification reader unavailable")
		}
		if err := reader.LoadMatchingIdentification(ctx, captures); err != nil {
			return err
		}
		identified = make(map[domain.MediaVariantID]domain.MusicBrainzIDs, len(captures))
		for _, capture := range captures {
			if capture.VariantID != nil {
				identified[*capture.VariantID] = capture.Identification
			}
		}
	} else {
		wait := persistence.IdentificationWait{ID: groupID, Generation: generation}
		identified, err = identifyMatchingGroup(ctx, service.providers, captures, wait)
		if err != nil {
			return fmt.Errorf("identify automatic matching group: %w", err)
		}
	}
	for _, observations := range group.MemberCaptures {
		for i, capture := range observations {
			if capture.VariantID != nil {
				observations[i].Identification = identified[*capture.VariantID]
			}
		}
	}
	if delivery.scheduledSearchID != uuid.Nil {
		// The catalog publisher checks the other catalog's current evidence.
		// Do not reopen the acknowledged generation or start a Local search.
		return service.admitCurrentMusicBrainz(ctx, group, delivery, generation)
	}
	policies := []persistence.CatalogPolicy{{Code: "musicbrainz", Enabled: true}}
	var outage uuid.UUID
	if service.localFallback != nil && service.localCatalog != nil {
		policies, err = service.localFallback.ReadCatalogPolicies(ctx)
		if err != nil {
			return err
		}
		outage, err = service.localFallback.CurrentMatchingMusicBrainzOutageFallback(ctx, groupID, generation)
		if err != nil {
			return err
		}
	}

	var local persistence.LocalCatalogResult
	var localErr, admissionErr error
	answers := startCatalogSearches(ctx, policies, func(ctx context.Context, code string) (*MatchingEvaluationDecision, error) {
		switch code {
		case "musicbrainz":
			if outage != uuid.Nil {
				return nil, errors.New("terminal MusicBrainz outage")
			}
			admissionErr = service.admitCurrentMusicBrainz(ctx, group, delivery, generation)
			return nil, nil
		case "local":
			var decision *MatchingEvaluationDecision
			local, decision, localErr = service.searchLocalCatalog(ctx, groupID, generation, outage == uuid.Nil)
			return decision, nil
		}
		return nil, nil
	})
	results := make(map[string]catalogSearchResult)
	for answer := range answers {
		results[answer.code] = answer
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if localErr != nil {
		return localErr
	}
	if outage != uuid.Nil {
		if local.Failure != nil {
			return service.settleLocalSearch(ctx, groupID, generation, outage, local, MatchingDecisionReview)
		}
		code, state := chooseMatchingCatalog(groupID, policies, results)
		if _, enabled := results["local"]; !enabled {
			return service.currentRequests.AcknowledgeCurrentRequest(ctx, groupID, generation)
		}
		if results["local"].decision == nil || state == MatchingDecisionDeferred ||
			(state == MatchingDecisionSelected && code != "local") {
			return ErrIncomingMatchingReconciliationDeferred
		}
		return service.settleLocalSearch(ctx, groupID, generation, outage, local, state)
	}
	if admissionErr != nil {
		// An admission error is not proof of a terminal MB failure. It
		// cannot block a higher-priority Local match either.
		if code, _ := chooseMatchingCatalog(groupID, policies, results); code != "local" {
			return admissionErr
		}
	}
	if service.localFallback != nil && service.localCatalog != nil {
		return service.localFallback.ResolveCatalogSelection(ctx, groupID, generation)
	}
	return service.currentRequests.AcknowledgeCurrentRequest(ctx, groupID, generation)
}

func (service *IncomingMatchingReconciliation) searchLocalCatalog(ctx context.Context, groupID uuid.UUID, generation int64, persist bool) (persistence.LocalCatalogResult, *MatchingEvaluationDecision, error) {
	var result persistence.LocalCatalogResult
	target, err := service.localFallback.CaptureMatchingLayoutTarget(ctx, groupID)
	if err != nil {
		return result, nil, err
	}
	changes, err := service.localFallback.ReadLocalEditionChanges(ctx, groupID, generation, false)
	if err != nil {
		return result, nil, err
	}
	if persist && changes == nil {
		result, err = service.localFallback.ReadLocalCatalogResult(ctx, groupID, generation, target.Evidence)
		if err != nil {
			return result, nil, err
		}
		if result.Evidence != nil {
			decision, err := DecodeMatchingDecision(result.Evidence)
			if err != nil || decision.GroupID != groupID {
				return result, nil, persistence.ErrIncomingMatchConflict
			}
			return result, &decision, nil
		}
	}
	attempt := localComparison{store: service.localFallback, group: groupID, generation: generation}
	layout, err := service.changedLocalLayout(ctx, target, changes, false, &attempt)
	if err == errLocalScoreFailed {
		if !persist {
			// The outage branch cannot settle a failed calculation as a Local miss.
			attempt.selection.LayoutTarget, attempt.selection.Changes = target.Evidence, changes
			return attempt.selection, nil, nil
		}
		err = attempt.saveFailure(ctx, target, changes)
		return attempt.selection, nil, err
	}
	if err != nil {
		return result, nil, err
	}
	result, decision, err := localSearchResult(groupID, target, layout)
	if err != nil {
		return result, nil, err
	}
	result.Changes = changes
	if persist {
		err = service.localFallback.SaveLocalCatalogResult(ctx, groupID, generation, result)
	}
	return result, decision, err
}

func localSearchResult(groupID uuid.UUID, target persistence.MatchingLayoutTarget, layout MatchingLocalLayoutStage) (persistence.LocalCatalogResult, *MatchingEvaluationDecision, error) {
	var result persistence.LocalCatalogResult
	decision, err := layout.catalogDecision(groupID)
	if err != nil {
		return result, nil, err
	}
	evidence, err := json.Marshal(struct {
		Decision *MatchingEvaluationDecision `json:"evaluation_decision"`
	}{decision})
	if err != nil {
		return result, nil, err
	}
	result = persistence.LocalCatalogResult{
		LayoutTarget: target.Evidence, Evidence: evidence, HeaderDigest: layout.HeaderDigest,
		ReleaseIDs: layout.ReleaseIDs, LayoutDigest: layout.LayoutDigest,
	}
	return result, decision, nil
}

func (layout MatchingLocalLayoutStage) catalogDecision(groupID uuid.UUID) (*MatchingEvaluationDecision, error) {
	decision := &MatchingEvaluationDecision{Version: matchingDecisionVersion, GroupID: groupID}
	switch layout.Stage.Decision.Status {
	case MatchingLayoutSelectionSelected:
		if layout.Stage.ProviderReleaseID == nil || len(layout.Stage.Assignments) != len(layout.Assignments) {
			return nil, fmt.Errorf("incomplete Local selection for group %s", groupID)
		}
		decision.Outcome = MatchingDecisionOutcomeUnique
		decision.SelectedRelease = &MatchingDecisionSelectedRelease{
			ProviderReleaseID: *layout.Stage.ProviderReleaseID, ProviderReleaseKey: layout.Stage.Decision.ReleaseID,
		}
		decision.Assignments = layout.Assignments
	case MatchingLayoutSelectionNone:
		decision.Outcome = MatchingDecisionOutcomeInfeasible
	case MatchingLayoutSelectionIndeterminate:
		decision.Outcome = MatchingDecisionOutcomeReview
	default:
		return nil, fmt.Errorf("unknown Local selection for group %s", groupID)
	}
	return decision, validateMatchingEvaluationDecision(*decision)
}

// ScoreSecondaryEdition scores the accepted edition against CURRENT without another search.
func ScoreSecondaryEdition(ctx context.Context, code string, album persistence.PublishedAlbum) (persistence.PublishedSearchResult, error) {
	return scorePublishedChanges(ctx, code, album)
}
