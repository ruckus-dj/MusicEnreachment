package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
)

// canonicalFallbackCalculationShortlist binds a service ranking to the complete
// persisted universe and its exact versioned canonical release dependencies.
func canonicalFallbackCalculationShortlist(snapshot MatchingFallbackCalculationContext, ranked []string) (MatchingAcceptedShortlist, error) {
	universe, data := snapshot.CanonicalUniverse, snapshot.CanonicalData
	if universe == nil || data == nil || universe.Kind != snapshot.SearchKind {
		return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical authority is missing")
	}
	if err := ValidateMatchingFallbackUniverse(*universe, snapshot.SearchReceipt); err != nil {
		return MatchingAcceptedShortlist{}, err
	}
	marked, err := validateCanonicalFallbackSearchProof(
		MatchingAcquisitionPhase{Input: snapshot.PhaseInput, Output: snapshot.PhaseOutput},
		snapshot.SearchKind, snapshot.SearchReceipt, len(snapshot.Lookups),
	)
	if err != nil || !marked {
		return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical phase proof is invalid")
	}
	var input struct {
		Manifest json.RawMessage `json:"search_manifest"`
	}
	var output MatchingFallbackCanonicalStageOutput
	encoded, err := json.Marshal(universe)
	if err != nil || json.Unmarshal(snapshot.PhaseInput, &input) != nil || !matchingJSONEqual(input.Manifest, encoded) ||
		json.Unmarshal(snapshot.PhaseOutput, &output) != nil || output.StageIndex != snapshot.StageIndex ||
		output.SearchRequestID != snapshot.SearchReceipt.RequestID || len(output.Lookups) != len(snapshot.Lookups) {
		return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical universe differs from phase")
	}
	registered := make(map[string]MatchingFallbackCalculationLookupAuthority, len(snapshot.Lookups))
	for _, lookup := range snapshot.Lookups {
		if _, exists := registered[lookup.ReleaseID]; exists {
			return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical lookup is repeated")
		}
		registered[lookup.ReleaseID] = lookup
	}
	for i, entry := range output.Lookups {
		lookup, ok := registered[entry.ReleaseID]
		if !ok || entry.ReleaseID != universe.ReleaseIDs[i] || lookup.RequestID != entry.RequestID || lookup.CacheKey != entry.CacheKey {
			return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical lookup differs from phase")
		}
	}
	deps := data.Dependencies
	if !canonicalDependenciesValid(deps) ||
		deps.Scope != (MatchingCanonicalScope{ProviderSourceID: snapshot.RunSourceID, ConfigurationIdentity: snapshot.RunConfiguration}) ||
		len(deps.Entities) != len(universe.ReleaseIDs) || len(data.Entities) != len(universe.ReleaseIDs) ||
		len(deps.Discographies) != 0 || len(data.Discographies) != 0 || len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 {
		return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical dependencies differ from universe")
	}
	for i, id := range universe.ReleaseIDs {
		ref := deps.Entities[i]
		if ref.Kind != "release" || ref.MBID != id || ref.Absent || data.Entities[i].Ref != ref {
			return MatchingAcceptedShortlist{}, errors.New("fallback calculation canonical release differs from dependencies")
		}
	}
	shortlist := MatchingAcceptedShortlist{
		ReleaseIDs: append([]string{}, universe.ReleaseIDs...), RankedReleaseIDs: append([]string{}, ranked...),
		SearchReceiptDigest: snapshot.SearchReceipt.PayloadSHA256,
	}
	if err := shortlist.ValidateFallbackSearch(snapshot.SearchKind, snapshot.SearchReceipt); err != nil {
		return MatchingAcceptedShortlist{}, fmt.Errorf("fallback calculation canonical shortlist: %w", err)
	}
	return shortlist, nil
}
