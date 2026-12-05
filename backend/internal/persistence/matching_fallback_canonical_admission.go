package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// AdvanceCanonicalFallbackSearchForDelivery admits an explicitly marked
// fallback search handoff. Unmarked historical stages remain on the legacy
// path and cannot be promoted merely because their receipts are versioned.
func (repository *SetupManagerRepository) AdvanceCanonicalFallbackSearchForDelivery(
	ctx context.Context, client RiverInserter, runID uuid.UUID, attempt int, riverJobID int64,
	claim MatchingDeliveryClaim, expectedRevision int64, proof MatchingFallbackSearchProof,
	output MatchingFallbackCanonicalStageOutput, universe MatchingFallbackUniverse, children []MatchingProviderRequest,
) (bool, error) {
	snapshot, exists, err := repository.GetMatchingAcquisition(ctx, runID)
	if err != nil || !exists {
		return false, err
	}
	var current struct {
		CanonicalMode string `json:"canonical_mode"`
	}
	if snapshot.Intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion ||
		snapshot.Phase != MatchingAcquisitionFallbackSearch || snapshot.Revision != expectedRevision ||
		json.Unmarshal(snapshot.Output, &current) != nil || current.CanonicalMode != MatchingCanonicalFallbackMode {
		return false, fmt.Errorf("advance canonical fallback search: marked search phase is required")
	}
	receipt, err := repository.GetMatchingFallbackSearchReceipt(ctx, runID, proof.RequestID)
	if err != nil {
		return false, err
	}
	if receipt == nil || receipt.RunID != runID || receipt.RequestID != proof.RequestID ||
		receipt.StageIndex != proof.StageIndex || receipt.PayloadSHA256 != proof.PayloadSHA256 {
		return false, fmt.Errorf("advance canonical fallback search: owned receipt is unavailable")
	}
	registration, err := loadFallbackRequestRegistration(ctx, repository.db, runID, proof.StageIndex, "search", proof.RequestID)
	if err != nil {
		return false, fmt.Errorf("advance canonical fallback search: registered request is unavailable")
	}
	origin := expectedRevision + 1
	if len(children) == 0 {
		origin = 0
	}
	if output.CanonicalMode != MatchingCanonicalFallbackMode || output.StageIndex != proof.StageIndex ||
		output.SearchRequestID != proof.RequestID || output.OriginHydrationRevision != origin {
		return false, fmt.Errorf("advance canonical fallback search: handoff identity is invalid")
	}
	input, err := json.Marshal(map[string]any{
		"stage_index": proof.StageIndex, "search_request_id": proof.RequestID,
		"origin_hydration_revision": origin, "release_ids": universe.ReleaseIDs, "search_manifest": universe,
	})
	if err != nil {
		return false, fmt.Errorf("advance canonical fallback search: encode input: %w", err)
	}
	outputJSON, err := json.Marshal(output)
	if err != nil {
		return false, fmt.Errorf("advance canonical fallback search: encode output: %w", err)
	}
	provenance, err := json.Marshal([]matchingAcquisitionResponseProvenance{{
		RequestID: proof.RequestID, CacheKey: registration.CacheKey, PayloadSHA: proof.PayloadSHA256,
	}})
	if err != nil {
		return false, fmt.Errorf("advance canonical fallback search: encode provenance: %w", err)
	}
	next := MatchingAcquisitionFallbackHydration
	if len(children) == 0 {
		next = MatchingAcquisitionFallbackApplicability
	}
	phase := MatchingAcquisitionPhase{
		Revision: expectedRevision + 1, Phase: next, Input: input, Output: outputJSON, ResponseProvenance: provenance,
	}
	if _, err := validateCanonicalFallbackSearchProof(phase, registration.Kind, *receipt, len(children)); err != nil {
		return false, err
	}
	return repository.advanceMatchingAcquisitionForDelivery(ctx, client, runID, attempt, riverJobID, claim, expectedRevision, phase, children, &proof)
}
