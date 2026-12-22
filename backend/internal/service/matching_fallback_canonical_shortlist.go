package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// matchingFallbackCanonicalShortlist ranks the entire search universe only after
// every direct release card has been read. The caller must retain the returned
// snapshot dependencies with the eventual publication.
func matchingFallbackCanonicalShortlist(
	kind string, payload json.RawMessage, captures []persistence.IncomingGroupingCapture,
	data persistence.MatchingCanonicalData,
) (persistence.MatchingAcceptedShortlist, error) {
	ids, err := persistence.FallbackSearchReleaseIDs(kind, payload)
	if err != nil {
		return persistence.MatchingAcceptedShortlist{}, err
	}
	return rankMatchingFallbackCanonicalShortlist(ids, payload, captures, data)
}

func rankMatchingFallbackCanonicalShortlist(
	ids []string, payload json.RawMessage, captures []persistence.IncomingGroupingCapture,
	data persistence.MatchingCanonicalData,
) (persistence.MatchingAcceptedShortlist, error) {
	if len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 {
		return persistence.MatchingAcceptedShortlist{}, fmt.Errorf("fallback canonical release snapshot is incomplete")
	}
	headers, err := matchingCanonicalReleaseHeaders(data.Entities)
	if err != nil {
		return persistence.MatchingAcceptedShortlist{}, err
	}
	if err := validateMatchingSearchHeaderKeys(ids, headers); err != nil {
		return persistence.MatchingAcceptedShortlist{}, err
	}
	if len(data.Dependencies.Entities) != len(data.Entities) {
		return persistence.MatchingAcceptedShortlist{}, fmt.Errorf("fallback canonical release references are incomplete")
	}
	refs := make(map[persistence.MatchingCanonicalEntityRef]bool, len(data.Dependencies.Entities))
	for _, ref := range data.Dependencies.Entities {
		if refs[ref] {
			return persistence.MatchingAcceptedShortlist{}, fmt.Errorf("fallback canonical release reference is repeated")
		}
		refs[ref] = true
	}
	for _, entity := range data.Entities {
		if !refs[entity.Ref] {
			return persistence.MatchingAcceptedShortlist{}, fmt.Errorf("fallback canonical release reference is missing")
		}
		delete(refs, entity.Ref)
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return persistence.MatchingAcceptedShortlist{}, err
	}
	ranked, err := RankMatchingReleaseShortlist(members, headers)
	if err != nil {
		return persistence.MatchingAcceptedShortlist{}, err
	}
	canonical, err := canonicalFallbackJSON(payload)
	if err != nil {
		return persistence.MatchingAcceptedShortlist{}, err
	}
	digest := sha256.Sum256(canonical)
	return persistence.MatchingAcceptedShortlist{
		ReleaseIDs: ids, RankedReleaseIDs: ranked, SearchReceiptDigest: hex.EncodeToString(digest[:]),
	}, nil
}

func betterFallbackPartial(a, b MatchingLayoutSelection) bool {
	if b.Status != MatchingLayoutSelectionSelected {
		return true
	}
	order := a.exactScore.Cmp(b.exactScore) // Every partial covers the same current source members.
	return order > 0 || order == 0 && a.ReleaseID < b.ReleaseID
}
