package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

func matchingCanonicalArtistCatalogManifest(ctx context.Context, tx bun.Tx, runID uuid.UUID) ([32]byte, map[string]struct{}, error) {
	var ledger []MatchingAcquisitionPhase
	if err := tx.NewRaw(`SELECT revision, phase, input, output, response_provenance
		FROM matching_acquisition_phase WHERE run_id=? AND revision BETWEEN 1 AND (
			SELECT min(revision) FROM matching_acquisition_phase WHERE run_id=? AND phase=?
		) ORDER BY revision`, runID, runID, MatchingAcquisitionReleaseHydration).Scan(ctx, &ledger); err != nil {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: read canonical catalog: %w", err)
	}
	if len(ledger) < 4 || ledger[0].Phase != "artist_card_lookup" || ledger[1].Phase != "artist_catalog_page" ||
		ledger[len(ledger)-1].Phase != MatchingAcquisitionReleaseHydration {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog sequence is invalid")
	}
	for i, entry := range ledger {
		if entry.Revision != int64(i+1) {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog revision is invalid")
		}
		if i >= 2 && i < len(ledger)-1 && entry.Phase != "artist_release_headers" {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical header sequence is invalid")
		}
	}
	// Explicit retry appends header revisions. The last header wave supplies
	// the active proof, while the digest continues to bind the full ledger.
	phases := []MatchingAcquisitionPhase{ledger[0], ledger[1], ledger[len(ledger)-2], ledger[len(ledger)-1]}
	receipts := make([]*MatchingArtistResponse, 3)
	provenances := make([]matchingAcquisitionResponseProvenance, 3)
	for i := range receipts {
		var provenance []matchingAcquisitionResponseProvenance
		if json.Unmarshal(phases[i].ResponseProvenance, &provenance) != nil || len(provenance) != 1 {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog provenance is invalid")
		}
		receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance[0])
		if err != nil {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog receipt changed: %w", err)
		}
		receipts[i], provenances[i] = receipt, provenance[0]
	}
	if receipts[0].Kind != "provider_artist_search" || receipts[1].Kind != "provider_artist_lookup" ||
		receipts[2].Kind != "provider_artist_release_browse" || receipts[1].Canonical == nil ||
		!responseIsTopArtist(receipts[0].Payload, phases[0].Output) ||
		!matchingJSONEqual(phases[2].Input, phases[1].Output) {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog receipt chain is invalid")
	}
	var intentBytes []byte
	var intent MatchingAcquisitionIntent
	if err := tx.NewRaw(`SELECT intent FROM matching_acquisition WHERE run_id=?`, runID).Scan(ctx, &intentBytes); err != nil ||
		json.Unmarshal(intentBytes, &intent) != nil || len(intent.InitialProviderInputs) != 1 ||
		intent.InitialProviderInputs[0].Kind != "provider_artist_search" ||
		intent.InitialProviderInputs[0].OperationID != provenances[0].RequestID ||
		intent.InitialProviderInputs[0].CacheKey != provenances[0].CacheKey {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical search is not owned by intent")
	}
	type cursor struct {
		Mode       string                          `json:"canonical_mode"`
		Artist     string                          `json:"artist_mbid"`
		ArtistRef  MatchingCanonicalEntityRef      `json:"artist_ref"`
		DiscRef    MatchingCanonicalDiscographyRef `json:"discography_ref"`
		NextID     uuid.UUID                       `json:"next_request_id"`
		NextKey    string                          `json:"next_cache_key"`
		CatalogID  uuid.UUID                       `json:"catalog_request_id"`
		CatalogKey string                          `json:"catalog_cache_key"`
	}
	var first, second, header cursor
	var snapshot ArtistDiscographySnapshot
	var proof struct {
		Mode string                         `json:"canonical_mode"`
		Deps *MatchingCanonicalDependencies `json:"canonical_dependencies"`
	}
	if json.Unmarshal(phases[0].Output, &first) != nil || json.Unmarshal(phases[1].Output, &second) != nil ||
		json.Unmarshal(phases[2].Output, &header) != nil || json.Unmarshal(receipts[2].Payload, &snapshot) != nil ||
		json.Unmarshal(phases[3].Input, &proof) != nil ||
		first.Mode != "canonical_artist_v1" || second.Mode != first.Mode || header.Mode != first.Mode || proof.Mode != first.Mode ||
		!validCanonicalID(first.Artist) || second.Artist != first.Artist || header.Artist != first.Artist ||
		musicbrainz.ValidateLookupPayload("artist", first.Artist, receipts[1].Payload) != nil ||
		first.NextID != provenances[1].RequestID || first.NextKey != provenances[1].CacheKey || first.NextKey != "artist-lookup:"+first.Artist ||
		second.NextID != provenances[2].RequestID || second.NextKey != provenances[2].CacheKey || second.NextKey != "artist-discography:"+first.Artist ||
		header.CatalogID != provenances[2].RequestID || header.CatalogKey != provenances[2].CacheKey ||
		second.ArtistRef != header.ArtistRef || len(receipts[1].Canonical.Entities) != 1 || receipts[1].Canonical.Entities[0] != header.ArtistRef ||
		!validMatchingDiscographySnapshot(snapshot) || snapshot.Key.ProviderSourceID != receipts[1].Canonical.Scope.ProviderSourceID ||
		snapshot.Key.ConfigurationIdentity != receipts[1].Canonical.Scope.ConfigurationIdentity || snapshot.Key.ArtistMBID != first.Artist ||
		header.DiscRef.ArtistMBID != first.Artist || header.DiscRef.ContentRevision != snapshot.ContentRevision ||
		proof.Deps == nil || !canonicalDependenciesValid(*proof.Deps) || proof.Deps.Scope != receipts[1].Canonical.Scope {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog proof is invalid")
	}
	ids := make(map[string]struct{}, len(snapshot.ReleaseKeys))
	for _, id := range snapshot.ReleaseKeys {
		if !validCanonicalID(id) {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog membership is invalid")
		}
		if _, exists := ids[id]; exists {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog membership is duplicated")
		}
		ids[id] = struct{}{}
	}
	if header.ArtistRef.Kind != "artist" || header.ArtistRef.MBID != first.Artist || header.ArtistRef.Absent ||
		header.ArtistRef.ContentRevision <= 0 || header.DiscRef.ContentRevision <= 0 ||
		len(proof.Deps.Discographies) != 1 || proof.Deps.Discographies[0] != header.DiscRef ||
		len(proof.Deps.Entities) != len(ids)+1 {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical catalog dependencies are incomplete")
	}
	foundArtist := false
	for _, ref := range proof.Deps.Entities {
		if ref == header.ArtistRef {
			foundArtist = true
			continue
		}
		if ref.Kind != "release" || ref.Absent {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical header dependency is invalid")
		}
		if _, ok := ids[ref.MBID]; !ok {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical header is outside catalog")
		}
	}
	if !foundArtist {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: canonical artist dependency is missing")
	}
	encoded, err := json.Marshal(ledger)
	if err != nil {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: encode canonical catalog: %w", err)
	}
	return sha256.Sum256(encoded), ids, nil
}

func matchingAcquisitionCatalogManifest(ctx context.Context, tx bun.Tx, runID uuid.UUID) ([32]byte, map[string]struct{}, error) {
	var canonical bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_acquisition_phase WHERE run_id=? AND phase='artist_release_headers' AND output->>'canonical_mode'='canonical_artist_v1')`, runID).Scan(ctx, &canonical); err != nil {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: inspect catalog mode: %w", err)
	}
	if canonical {
		return matchingCanonicalArtistCatalogManifest(ctx, tx, runID)
	}
	var phases []MatchingAcquisitionPhase
	if err := tx.NewRaw(`SELECT revision, phase, input, output, response_provenance FROM matching_acquisition_phase WHERE run_id=? AND phase IN ('artist_catalog_page', 'catalog_ready') ORDER BY revision`, runID).Scan(ctx, &phases); err != nil {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: read catalog phases: %w", err)
	}
	if len(phases) < 2 || phases[0].Revision != 1 || phases[len(phases)-1].Phase != "catalog_ready" {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: durable catalog is incomplete")
	}
	type manifestPage struct {
		Revision   int64     `json:"revision"`
		RequestID  uuid.UUID `json:"request_id"`
		CacheKey   string    `json:"cache_key"`
		PayloadSHA string    `json:"payload_sha256"`
	}
	manifest := make([]manifestPage, 0, len(phases))
	ids := make(map[string]struct{})
	var priorIDs []string
	var catalogCount *int
	var priorOutput struct {
		ArtistMBID string    `json:"artist_mbid"`
		RequestID  uuid.UUID `json:"next_request_id"`
		CacheKey   string    `json:"next_cache_key"`
	}
	for index, phase := range phases {
		if phase.Revision != int64(index+1) {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: catalog phase sequence has a gap")
		}
		var provenance []matchingAcquisitionResponseProvenance
		if err := json.Unmarshal(phase.ResponseProvenance, &provenance); err != nil || len(provenance) != 1 {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: catalog provenance is invalid")
		}
		kind, payload, err := validateMatchingAcquisitionResponse(ctx, tx, runID, provenance[0])
		if err != nil {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted catalog response changed: %w", err)
		}
		if (phase.Revision == phases[0].Revision && kind != "provider_artist_search") || (phase.Revision != phases[0].Revision && kind != "provider_artist_release_browse") {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted catalog response changed")
		}
		if index > 0 && (priorOutput.RequestID != uuid.Nil && priorOutput.RequestID != provenance[0].RequestID || priorOutput.CacheKey != "" && priorOutput.CacheKey != provenance[0].CacheKey) {
			return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: catalog response does not follow persisted request")
		}
		if phase.Revision == phases[0].Revision {
			var firstOutput struct {
				ArtistMBID string    `json:"artist_mbid"`
				NextOffset int       `json:"next_offset"`
				Complete   bool      `json:"complete"`
				ReleaseIDs []string  `json:"release_ids"`
				RequestID  uuid.UUID `json:"next_request_id"`
				CacheKey   string    `json:"next_cache_key"`
			}
			var browseInput struct {
				ArtistMBID string `json:"artist_mbid"`
				Offset     int    `json:"offset"`
				Limit      int    `json:"limit"`
			}
			if json.Unmarshal(phase.Output, &firstOutput) != nil || json.Unmarshal(phase.Input, &browseInput) != nil ||
				!responseIsTopArtist(payload, phase.Output) || !strings.EqualFold(firstOutput.ArtistMBID, browseInput.ArtistMBID) || browseInput.Offset != 0 || browseInput.Limit < 1 || browseInput.Limit > 100 ||
				firstOutput.NextOffset != 0 || firstOutput.Complete || len(firstOutput.ReleaseIDs) != 0 ||
				(firstOutput.RequestID == uuid.Nil) != (firstOutput.CacheKey == "") {
				return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: initial catalog cursor is invalid")
			}
			priorOutput.ArtistMBID, priorOutput.RequestID, priorOutput.CacheKey = firstOutput.ArtistMBID, firstOutput.RequestID, firstOutput.CacheKey
		} else {
			if strings.HasPrefix(provenance[0].CacheKey, "artist-discography:") {
				var savedIntent string
				var intent MatchingAcquisitionIntent
				var initialProvenance []matchingAcquisitionResponseProvenance
				var initialInput struct {
					ArtistMBID string `json:"artist_mbid"`
					Offset     int    `json:"offset"`
					Limit      int    `json:"limit"`
				}
				var child struct {
					SourceID uuid.UUID `bun:"provider_source_id"`
					Identity string    `bun:"provider_configuration_identity"`
					Input    string    `bun:"input_snapshot"`
				}
				var request struct {
					SchemaVersion int    `json:"schema_version"`
					MBID          string `json:"mbid"`
					Discography   bool   `json:"discography"`
					Offset        int    `json:"offset"`
					Limit         int    `json:"limit"`
				}
				if len(phases) != 2 || index != 1 || phase.Phase != "catalog_ready" {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: compound catalog phase sequence is invalid")
				}
				if err := tx.NewRaw(`SELECT intent::text FROM matching_acquisition WHERE run_id=?`, runID).Scan(ctx, &savedIntent); err != nil {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: read compound catalog intent: %w", err)
				}
				if err := tx.NewRaw(`SELECT provider_source_id, provider_configuration_identity, input_snapshot::text AS input_snapshot FROM operation WHERE id=? AND kind='provider_artist_release_browse' AND provider_cache_key=?`, provenance[0].RequestID, provenance[0].CacheKey).Scan(ctx, &child); err != nil {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: read compound catalog child: %w", err)
				}
				if json.Unmarshal([]byte(savedIntent), &intent) != nil || len(intent.InitialProviderInputs) != 1 ||
					json.Unmarshal(phases[0].ResponseProvenance, &initialProvenance) != nil || len(initialProvenance) != 1 ||
					intent.InitialProviderInputs[0].Kind != "provider_artist_search" ||
					intent.InitialProviderInputs[0].OperationID != initialProvenance[0].RequestID || intent.InitialProviderInputs[0].CacheKey != initialProvenance[0].CacheKey ||
					json.Unmarshal(phases[0].Input, &initialInput) != nil || initialInput.ArtistMBID != priorOutput.ArtistMBID || initialInput.Offset != 0 || initialInput.Limit != 100 ||
					json.Unmarshal([]byte(child.Input), &request) != nil || request.SchemaVersion != 1 || !request.Discography || request.MBID != priorOutput.ArtistMBID || request.Offset != 0 || request.Limit != 100 ||
					!matchingDiscographyReceiptMatches(payload, phase.Input, phase.Output, phases[0].Output, provenance[0], child.SourceID, child.Identity) {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: compound catalog receipt is invalid")
				}
				var snapshot ArtistDiscographySnapshot
				if err := json.Unmarshal(payload, &snapshot); err != nil {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: decode compound catalog: %w", err)
				}
				for _, id := range snapshot.ReleaseKeys {
					ids[id] = struct{}{}
				}
				manifest = append(manifest, manifestPage{phase.Revision, provenance[0].RequestID, provenance[0].CacheKey, provenance[0].PayloadSHA})
				continue
			}
			var page struct {
				Count    *int               `json:"release-count"`
				Offset   *int               `json:"release-offset"`
				Releases *[]json.RawMessage `json:"releases"`
			}
			var input struct {
				ArtistMBID string `json:"artist_mbid"`
				Offset     int    `json:"offset"`
				Limit      int    `json:"limit"`
			}
			var output struct {
				ArtistMBID   string    `json:"artist_mbid"`
				NextOffset   int       `json:"next_offset"`
				Complete     bool      `json:"complete"`
				CatalogCount *int      `json:"catalog_count"`
				Covered      int       `json:"covered_releases"`
				ReleaseIDs   []string  `json:"release_ids"`
				RequestID    uuid.UUID `json:"next_request_id"`
				CacheKey     string    `json:"next_cache_key"`
			}
			if json.Unmarshal(payload, &page) != nil || json.Unmarshal(phase.Input, &input) != nil || json.Unmarshal(phase.Output, &output) != nil ||
				page.Count == nil || page.Offset == nil || page.Releases == nil || output.CatalogCount == nil ||
				*page.Count < 0 || *page.Offset != input.Offset || input.Offset != len(priorIDs) || input.Limit < 1 || input.Limit > 100 ||
				!strings.EqualFold(input.ArtistMBID, priorOutput.ArtistMBID) || !strings.EqualFold(output.ArtistMBID, priorOutput.ArtistMBID) ||
				len(*page.Releases) > input.Limit || output.NextOffset != *page.Offset+len(*page.Releases) || output.Covered != output.NextOffset ||
				*output.CatalogCount != *page.Count || output.Complete != (output.NextOffset >= *page.Count) || output.Complete != (phase.Phase == "catalog_ready") ||
				len(*page.Releases) == 0 && *page.Offset < *page.Count || output.NextOffset > *page.Count || output.RequestID == uuid.Nil && !output.Complete || output.CacheKey == "" && !output.Complete {
				return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted catalog page count or cursor is invalid")
			}
			var request struct {
				Input json.RawMessage `bun:"input_snapshot"`
			}
			if err := tx.NewRaw(`SELECT input_snapshot FROM operation WHERE id=? AND kind='provider_artist_release_browse'`, provenance[0].RequestID).Scan(ctx, &request); err != nil {
				return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: resolve accepted browse request: %w", err)
			}
			var requestInput struct {
				MBID   string `json:"mbid"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if json.Unmarshal(request.Input, &requestInput) != nil || !strings.EqualFold(requestInput.MBID, input.ArtistMBID) || requestInput.Offset != input.Offset || requestInput.Limit != input.Limit {
				return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted browse request does not match catalog cursor")
			}
			if catalogCount != nil && *catalogCount != *page.Count {
				return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted catalog count changed")
			}
			count := *page.Count
			catalogCount = &count
			pageIDs := make([]string, 0, len(*page.Releases))
			for _, raw := range *page.Releases {
				var release struct {
					ID string `json:"id"`
				}
				parsed, parseErr := func() (uuid.UUID, error) {
					if json.Unmarshal(raw, &release) != nil {
						return uuid.Nil, fmt.Errorf("invalid")
					}
					return uuid.Parse(release.ID)
				}()
				if parseErr != nil || parsed.String() != strings.ToLower(release.ID) {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted release identity is invalid")
				}
				if _, duplicate := ids[parsed.String()]; duplicate {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: accepted catalog contains duplicate releases")
				}
				ids[parsed.String()] = struct{}{}
				pageIDs = append(pageIDs, parsed.String())
			}
			if len(output.ReleaseIDs) != output.NextOffset {
				return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: persisted catalog prefix length is invalid")
			}
			for i, id := range priorIDs {
				if output.ReleaseIDs[i] != id {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: persisted catalog prefix changed")
				}
			}
			for i, id := range pageIDs {
				if output.ReleaseIDs[len(priorIDs)+i] != id {
					return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: persisted catalog page differs from accepted response")
				}
			}
			priorIDs = append(priorIDs, pageIDs...)
			priorOutput.ArtistMBID, priorOutput.RequestID, priorOutput.CacheKey = output.ArtistMBID, output.RequestID, output.CacheKey
		}
		manifest = append(manifest, manifestPage{phase.Revision, provenance[0].RequestID, provenance[0].CacheKey, provenance[0].PayloadSHA})
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return [32]byte{}, nil, fmt.Errorf("seal matching acquisition: encode catalog manifest: %w", err)
	}
	return sha256.Sum256(encoded), ids, nil
}

// matchingDiscographyReceiptMatches validates only the owned immutable receipt;
// the shared catalog and individual browse pages may have changed since capture.
func matchingDiscographyReceiptMatches(payload, input, output, previous json.RawMessage, provenance matchingAcquisitionResponseProvenance, sourceID uuid.UUID, identity string) bool {
	var snapshot ArtistDiscographySnapshot
	var cursor struct {
		ArtistMBID string `json:"artist_mbid"`
		Offset     int    `json:"offset"`
		Limit      int    `json:"limit"`
	}
	var prior struct {
		ArtistMBID string    `json:"artist_mbid"`
		NextOffset int       `json:"next_offset"`
		RequestID  uuid.UUID `json:"next_request_id"`
		CacheKey   string    `json:"next_cache_key"`
	}
	var result struct {
		ArtistMBID string    `json:"artist_mbid"`
		Complete   bool      `json:"complete"`
		Count      *int      `json:"catalog_count"`
		Covered    *int      `json:"covered_releases"`
		NextOffset *int      `json:"next_offset"`
		ReleaseIDs []string  `json:"release_ids"`
		Revision   *int64    `json:"catalog_revision"`
		RequestID  uuid.UUID `json:"next_request_id"`
		CacheKey   string    `json:"next_cache_key"`
	}
	if json.Unmarshal(payload, &snapshot) != nil || json.Unmarshal(input, &cursor) != nil ||
		json.Unmarshal(output, &result) != nil || json.Unmarshal(previous, &prior) != nil ||
		!validMatchingDiscographySnapshot(snapshot) || snapshot.ContentRevision < 1 ||
		snapshot.Key.ProviderSourceID != sourceID || snapshot.Key.ConfigurationIdentity != identity ||
		snapshot.Key.ArtistMBID != cursor.ArtistMBID || cursor.ArtistMBID != prior.ArtistMBID ||
		result.ArtistMBID != cursor.ArtistMBID || cursor.Offset != 0 || cursor.Limit != 100 || prior.NextOffset != 0 ||
		prior.RequestID != provenance.RequestID || prior.CacheKey != provenance.CacheKey ||
		provenance.CacheKey != "artist-discography:"+cursor.ArtistMBID ||
		!result.Complete || result.Count == nil || result.Covered == nil || result.NextOffset == nil || result.Revision == nil ||
		*result.Revision != snapshot.ContentRevision || *result.Count != len(snapshot.ReleaseKeys) ||
		*result.Covered != *result.Count || *result.NextOffset != *result.Count ||
		result.RequestID != uuid.Nil || result.CacheKey != "" || result.ReleaseIDs == nil ||
		!equalStringSlices(result.ReleaseIDs, snapshot.ReleaseKeys) {
		return false
	}
	for i := 1; i < len(snapshot.ReleaseKeys); i++ {
		if snapshot.ReleaseKeys[i-1] >= snapshot.ReleaseKeys[i] {
			return false
		}
	}
	return true
}
