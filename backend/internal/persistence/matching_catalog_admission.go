package persistence

import (
	"cmp"
	"slices"

	"github.com/google/uuid"
)

// CatalogOutcome is the validated outcome of one search for the current
// target. A retry or a missing answer leaves the zero value pending.
type CatalogOutcome struct {
	Outcome string
	Failed  bool
}

// ChooseMatchingCatalog returns the only edition source eligible for automatic
// admission. An empty code without a pending search requires manual review.
func ChooseMatchingCatalog(policies []CatalogPolicy, results map[string]CatalogOutcome) (code string, pending bool) {
	ordered := slices.Clone(policies)
	slices.SortStableFunc(ordered, func(a, b CatalogPolicy) int {
		if a.Priority != b.Priority {
			return cmp.Compare(a.Priority, b.Priority)
		}
		if a.Code == "musicbrainz" && b.Code != "musicbrainz" {
			return -1
		}
		if b.Code == "musicbrainz" && a.Code != "musicbrainz" {
			return 1
		}
		return 0
	})
	for _, policy := range ordered {
		if !policy.Enabled {
			continue
		}
		answer := results[policy.Code]
		if answer.Failed && answer.Outcome == "" {
			continue
		}
		if answer.Failed || answer.Outcome == "" {
			return "", true
		}
		switch answer.Outcome {
		case "infeasible":
			continue
		case "unique":
			return policy.Code, false
		default:
			return "", false
		}
	}
	return "", false
}

// Both MusicBrainz routes enter here after validating the result against
// the locked live inputs. Review-only refreshes may never trigger a fallback.
func (publication currentMatchingPublication) catalogChoice(policies []CatalogPolicy, local CatalogOutcome) (string, bool) {
	if publication.reviewOnly {
		return "", false
	}
	return ChooseMatchingCatalog(policies, map[string]CatalogOutcome{
		"musicbrainz": {Outcome: publication.outcome},
		"local":       local,
	})
}

// Prepare the exact Local pairs from the same v2 decision used for selection.
// The caller supplies the write authority separately.
func (result LocalCatalogResult) LocalIntent(groupID uuid.UUID) (MatchingLocalIntent, error) {
	decision, err := decodePersistedMatchingDecision(result.Evidence)
	if err != nil || decision.GroupID != groupID || !slices.Contains(result.ReleaseIDs, decision.SelectedRelease.ProviderReleaseID) {
		return MatchingLocalIntent{}, ErrIncomingMatchConflict
	}
	intent := MatchingLocalIntent{ProviderReleaseID: decision.SelectedRelease.ProviderReleaseID}
	for _, pair := range decision.Assignments {
		intent.Assignments = append(intent.Assignments, MatchingLocalAssignment{
			FileMemberID: pair.FileMemberID, ProviderTrackID: pair.ProviderTrackID,
		})
	}
	return intent, nil
}

// LocalFallbackCommit leaves change tracking and outage authority to the caller.
func (result LocalCatalogResult) LocalFallbackCommit(groupID uuid.UUID, requestedGeneration int64) (AutomaticLocalFallbackCommit, error) {
	intent, err := result.LocalIntent(groupID)
	if err != nil {
		return AutomaticLocalFallbackCommit{}, err
	}
	return AutomaticLocalFallbackCommit{
		GroupID:                   groupID,
		ObservedRequestGeneration: requestedGeneration,
		ProviderReleaseID:         intent.ProviderReleaseID,
		Assignments:               intent.Assignments,
		LayoutTarget:              result.LayoutTarget,
		HeaderDigest:              result.HeaderDigest,
		ReleaseIDs:                result.ReleaseIDs,
		LayoutDigest:              result.LayoutDigest,
	}, nil
}
