package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrMatchingArtistHeaderInputsChanged means the proposed lookup wave includes
// a card that is now usable. The caller must rebuild the wave on the same delivery.
var ErrMatchingArtistHeaderInputsChanged = errors.New("matching artist header inputs changed")

// validateCanonicalArtistHeadersAdvance validates the header-registration wave
// only. Ranking, lookup settlement and sealing belong to later transitions.
func validateCanonicalArtistHeadersAdvance(ctx context.Context, tx bun.Tx, runID uuid.UUID, previous, phase MatchingAcquisitionPhase, provenance matchingAcquisitionResponseProvenance, source matchingAcquisitionSourceFence, children []MatchingProviderRequest) error {
	var cursor struct {
		Mode       string                     `json:"canonical_mode"`
		Artist     string                     `json:"artist_mbid"`
		ArtistRef  MatchingCanonicalEntityRef `json:"artist_ref"`
		Offset     int                        `json:"next_offset"`
		RequestID  uuid.UUID                  `json:"next_request_id"`
		CacheKey   string                     `json:"next_cache_key"`
		Count      *int                       `json:"catalog_count"`
		ReleaseIDs []string                   `json:"release_ids"`
	}
	var priorInput struct {
		Artist string `json:"artist_mbid"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	var output struct {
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
	if json.Unmarshal(previous.Output, &cursor) != nil || json.Unmarshal(previous.Input, &priorInput) != nil || json.Unmarshal(phase.Output, &output) != nil ||
		!matchingJSONEqual(phase.Input, previous.Output) || cursor.Mode != "canonical_artist_v1" ||
		!validCanonicalID(cursor.Artist) || cursor.Offset != 0 || cursor.Count != nil || len(cursor.ReleaseIDs) != 0 ||
		priorInput.Artist != cursor.Artist || priorInput.Offset != 0 || priorInput.Limit != 100 ||
		cursor.RequestID != provenance.RequestID || cursor.CacheKey != provenance.CacheKey ||
		cursor.CacheKey != "artist-discography:"+cursor.Artist ||
		output.Mode != cursor.Mode || output.Artist != cursor.Artist || output.ArtistRef != cursor.ArtistRef ||
		output.ArtistRef.Kind != "artist" || output.ArtistRef.MBID != cursor.Artist || output.ArtistRef.Absent || output.ArtistRef.ContentRevision <= 0 ||
		output.RequestID != provenance.RequestID || output.CacheKey != provenance.CacheKey ||
		output.Discography.ArtistMBID != cursor.Artist || output.Discography.ContentRevision <= 0 ||
		output.Lookups == nil || len(output.Lookups) != len(children) {
		return fmt.Errorf("advance matching acquisition: release headers cursor is invalid")
	}
	receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance)
	var snapshot ArtistDiscographySnapshot
	if err != nil || receipt.Kind != "provider_artist_release_browse" || json.Unmarshal(receipt.Payload, &snapshot) != nil ||
		!validMatchingDiscographySnapshot(snapshot) || snapshot.Key.ProviderSourceID != source.SourceID ||
		snapshot.Key.ConfigurationIdentity != source.Identity || snapshot.Key.ArtistMBID != cursor.Artist ||
		snapshot.ContentRevision != output.Discography.ContentRevision {
		return fmt.Errorf("advance matching acquisition: owned discography receipt is invalid")
	}
	deps := MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:    MatchingCanonicalScope{ProviderSourceID: source.SourceID, ConfigurationIdentity: source.Identity},
		Entities: []MatchingCanonicalEntityRef{output.ArtistRef}, Discographies: []MatchingCanonicalDiscographyRef{output.Discography}}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, deps); err != nil {
		return fmt.Errorf("advance matching acquisition: canonical artist or discography changed: %w", err)
	}
	var membership []byte
	expectedMembership, err := json.Marshal(snapshot.ReleaseKeys)
	if err != nil {
		return fmt.Errorf("advance matching acquisition: encode discography membership: %w", err)
	}
	// Dependency validation already fenced this discography row.
	if err := tx.NewRaw(`SELECT release_mbids FROM provider_artist_discography WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`, source.SourceID, source.Identity, cursor.Artist).Scan(ctx, &membership); err != nil || !matchingJSONEqual(membership, expectedMembership) {
		return fmt.Errorf("advance matching acquisition: discography membership changed")
	}
	lookups := make(map[string]struct{}, len(children))
	seenRequests := make(map[uuid.UUID]bool, len(children))
	for i, lookup := range output.Lookups {
		if !validCanonicalID(lookup.ReleaseID) || lookup.RequestID == uuid.Nil || lookup.CacheKey != "release-lookup:"+lookup.ReleaseID || seenRequests[lookup.RequestID] {
			return fmt.Errorf("advance matching acquisition: invalid release lookup descriptor")
		}
		if _, exists := lookups[lookup.ReleaseID]; exists {
			return fmt.Errorf("advance matching acquisition: duplicate release lookup")
		}
		lookups[lookup.ReleaseID], seenRequests[lookup.RequestID] = struct{}{}, true
		child := children[i]
		op := child.Operation
		if op == nil || op.ID != lookup.RequestID || op.Kind != "provider_release_lookup" || op.State != "queued" || op.ProviderSourceID == nil || *op.ProviderSourceID != source.SourceID ||
			op.ProviderConfigurationIdentity == nil || *op.ProviderConfigurationIdentity != source.Identity || op.ProviderID == nil || *op.ProviderID != source.ProviderID ||
			op.ProviderEndpoint != source.Endpoint || op.ProviderCacheKey == nil || *op.ProviderCacheKey != lookup.CacheKey || op.ProviderExplicitRefresh ||
			child.Args == nil || child.Args.Kind() != "provider_fetch_v1" {
			return fmt.Errorf("advance matching acquisition: invalid release lookup child")
		}
		var input struct {
			SchemaVersion int    `json:"schema_version"`
			MBID          string `json:"mbid"`
			Discography   bool   `json:"discography"`
			Query         string `json:"query"`
			Offset        int    `json:"offset"`
			Limit         int    `json:"limit"`
		}
		var args struct {
			OperationID uuid.UUID `json:"operation_id"`
			Discography bool      `json:"discography"`
		}
		encoded, encodeErr := json.Marshal(child.Args)
		if json.Unmarshal(op.InputSnapshot, &input) != nil || input.SchemaVersion != 1 || input.MBID != lookup.ReleaseID || input.Discography ||
			input.Query != "" || input.Offset != 0 || input.Limit != 0 || encodeErr != nil ||
			json.Unmarshal(encoded, &args) != nil || args.OperationID != op.ID || args.Discography {
			return fmt.Errorf("advance matching acquisition: invalid release lookup identity")
		}
	}
	for _, id := range snapshot.ReleaseKeys {
		if !validCanonicalID(id) {
			return fmt.Errorf("advance matching acquisition: invalid catalog release")
		}
	}
	usable := make(map[string]bool, len(snapshot.ReleaseKeys))
	if len(snapshot.ReleaseKeys) != 0 {
		var rows []struct {
			ID       string `bun:"provider_key"`
			Name     string `bun:"name"`
			Fields   []byte `bun:"fields"`
			Evidence []byte `bun:"field_evidence"`
			Complete bool   `bun:"complete"`
		}
		// Header admission only observes release availability. Don't lock rows
		// that sibling provider operations are writing.
		if err := tx.NewRaw(`SELECT provider_key,name,fields,field_evidence,complete FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key IN (?) AND content_revision>0`, source.SourceID, bun.List(snapshot.ReleaseKeys)).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("advance matching acquisition: read release cards: %w", err)
		}
		for _, row := range rows {
			_, ready, err := canonicalMatchingDirectFields("release", row.Name, row.Fields, row.Evidence, row.Complete)
			if err != nil {
				return fmt.Errorf("advance matching acquisition: read release card: %w", err)
			}
			usable[row.ID] = ready
		}
	}
	return validateArtistHeaderLookupPartition(snapshot.ReleaseKeys, lookups, usable)
}

func validateArtistHeaderLookupPartition(releaseIDs []string, lookups map[string]struct{}, usable map[string]bool) error {
	inputsChanged, requestedInCatalog := false, 0
	for _, id := range releaseIDs {
		_, requested := lookups[id]
		if !usable[id] && !requested {
			return fmt.Errorf("advance matching acquisition: release cards and lookups do not partition catalog")
		}
		if requested {
			requestedInCatalog++
			inputsChanged = inputsChanged || usable[id]
		}
	}
	if requestedInCatalog != len(lookups) {
		return fmt.Errorf("advance matching acquisition: lookup is outside catalog")
	}
	if inputsChanged {
		return ErrMatchingArtistHeaderInputsChanged
	}
	return nil
}
