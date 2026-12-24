package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type canonicalArtistHydrationInput struct {
	Mode         string                        `json:"canonical_mode"`
	Dependencies MatchingCanonicalDependencies `json:"canonical_dependencies"`
	RankedIDs    []string                      `json:"ranked_release_ids"`
}

// The ranking must contain unique members of the complete, validated catalog.
func validateCanonicalArtistHydrationProof(ctx context.Context, tx bun.Tx, runID uuid.UUID, revision int64, request canonicalArtistHydrationInput, source matchingAcquisitionSourceFence) error {
	var previous struct {
		Output     json.RawMessage `bun:"output"`
		Provenance json.RawMessage `bun:"response_provenance"`
	}
	if err := tx.NewRaw(`SELECT output, response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision=? AND phase='artist_release_headers'`, runID, revision).Scan(ctx, &previous); err != nil {
		return fmt.Errorf("read canonical artist header phase: %w", err)
	}
	var wave struct {
		Mode        string                          `json:"canonical_mode"`
		Artist      string                          `json:"artist_mbid"`
		ArtistRef   MatchingCanonicalEntityRef      `json:"artist_ref"`
		Discography MatchingCanonicalDiscographyRef `json:"discography_ref"`
		RequestID   uuid.UUID                       `json:"catalog_request_id"`
		CacheKey    string                          `json:"catalog_cache_key"`
		Lookups     []struct {
			ReleaseID string    `json:"release_id"`
			RequestID uuid.UUID `json:"request_id"`
			CacheKey  string    `json:"cache_key"`
		} `json:"lookups"`
	}
	var provenance []matchingAcquisitionResponseProvenance
	if json.Unmarshal(previous.Output, &wave) != nil ||
		json.Unmarshal(previous.Provenance, &provenance) != nil || len(provenance) != 1 ||
		request.Mode != "canonical_artist_v1" || wave.Mode != request.Mode ||
		wave.RequestID != provenance[0].RequestID || wave.CacheKey != provenance[0].CacheKey ||
		wave.CacheKey != "artist-discography:"+wave.Artist || wave.Lookups == nil {
		return fmt.Errorf("canonical hydration: invalid header proof")
	}
	receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance[0])
	var catalog ArtistDiscographySnapshot
	if err != nil || receipt.Kind != "provider_artist_release_browse" || json.Unmarshal(receipt.Payload, &catalog) != nil ||
		!validMatchingDiscographySnapshot(catalog) || catalog.Key.ProviderSourceID != source.SourceID ||
		catalog.Key.ConfigurationIdentity != source.Identity || catalog.Key.ArtistMBID != wave.Artist ||
		catalog.ContentRevision != wave.Discography.ContentRevision {
		return fmt.Errorf("canonical hydration: invalid owned discography receipt")
	}
	deps := request.Dependencies
	if !canonicalDependenciesValid(deps) || deps.Scope != (MatchingCanonicalScope{ProviderSourceID: source.SourceID, ConfigurationIdentity: source.Identity}) ||
		len(deps.Discographies) != 1 || deps.Discographies[0] != wave.Discography ||
		wave.Discography.ArtistMBID != wave.Artist || wave.ArtistRef.Kind != "artist" ||
		wave.ArtistRef.MBID != wave.Artist || wave.ArtistRef.Absent || len(deps.Entities) != len(catalog.ReleaseKeys)+1 {
		return fmt.Errorf("canonical hydration: invalid dependency set")
	}
	catalogIDs := make(map[string]struct{}, len(catalog.ReleaseKeys))
	for _, id := range catalog.ReleaseKeys {
		if !validCanonicalID(id) {
			return fmt.Errorf("canonical hydration: invalid catalog member")
		}
		catalogIDs[id] = struct{}{}
	}
	refs := make(map[string]MatchingCanonicalEntityRef, len(catalog.ReleaseKeys))
	foundArtist := false
	for _, ref := range deps.Entities {
		switch ref.Kind {
		case "artist":
			foundArtist = ref == wave.ArtistRef
		case "release":
			if _, ok := catalogIDs[ref.MBID]; !ok || ref.Absent || ref.ContentRevision <= 0 {
				return fmt.Errorf("canonical hydration: release outside catalog")
			}
			refs[ref.MBID] = ref
		default:
			return fmt.Errorf("canonical hydration: unexpected dependency")
		}
	}
	if !foundArtist || len(refs) != len(catalogIDs) || !validCanonicalHydrationRanking(request.RankedIDs, catalogIDs) {
		return fmt.Errorf("canonical hydration: incomplete ranking universe")
	}
	seenHeaders := make(map[string]bool, len(wave.Lookups))
	for _, lookup := range wave.Lookups {
		ref, ok := refs[lookup.ReleaseID]
		if !ok || seenHeaders[lookup.ReleaseID] || lookup.RequestID == uuid.Nil || lookup.CacheKey != "release-lookup:"+lookup.ReleaseID {
			return fmt.Errorf("canonical hydration: invalid header lookup")
		}
		seenHeaders[lookup.ReleaseID] = true
		header, err := getMatchingArtistResponse(ctx, tx, runID, lookup.RequestID, lookup.CacheKey, nil)
		if err != nil || header == nil || header.Role != "canonical_header" || header.Canonical == nil ||
			len(header.Canonical.Entities) != 1 || header.Canonical.Entities[0] != ref ||
			header.Canonical.Scope != deps.Scope {
			return fmt.Errorf("canonical hydration: invalid accepted header receipt")
		}
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, deps); err != nil {
		return fmt.Errorf("canonical hydration: stale dependencies: %w", err)
	}
	var membership []byte
	expectedMembership, err := json.Marshal(catalog.ReleaseKeys)
	if err != nil {
		return fmt.Errorf("canonical hydration: encode catalog membership: %w", err)
	}
	if err := tx.NewRaw(`SELECT release_mbids FROM provider_artist_discography WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? FOR SHARE`, source.SourceID, source.Identity, wave.Artist).Scan(ctx, &membership); err != nil || !matchingJSONEqual(membership, expectedMembership) {
		return fmt.Errorf("canonical hydration: discography membership changed")
	}
	return nil
}

func validCanonicalHydrationRanking(ranked []string, members map[string]struct{}) bool {
	if len(ranked) == 0 || len(ranked) != min(10, len(members)) {
		return false
	}
	seen := make(map[string]bool, len(ranked))
	for _, id := range ranked {
		if _, ok := members[id]; !ok || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
