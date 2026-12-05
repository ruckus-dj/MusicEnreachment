package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestFrozenCanonicalFallbackInventoryUsesFullOwnedUniverse(t *testing.T) {
	runID, sourceID, providerID := uuid.New(), uuid.New(), uuid.New()
	source := persistence.ProviderSource{ID: sourceID, ProviderID: providerID, Namespace: "musicbrainz", Endpoint: "endpoint", ConfigurationIdentity: "config"}
	snapshot := persistence.MatchingFallbackCalculationContext{
		RunID: runID, StageIndex: 2, RunSourceID: sourceID, RunProviderID: providerID,
		RunEndpoint: source.Endpoint, RunConfiguration: source.ConfigurationIdentity,
		CanonicalUniverse: &persistence.MatchingFallbackUniverse{}, CanonicalData: &persistence.MatchingCanonicalData{},
	}
	digest := func(raw json.RawMessage) string {
		t.Helper()
		canonical, err := canonicalFallbackJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(canonical)
		return hex.EncodeToString(hash[:])
	}
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		requestID := uuid.New()
		key := "release-lookup:" + id
		input := json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q}`, id))
		payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Direct"}`, id))
		projection := persistence.ProviderMatchingSnapshot{
			Source: source, Releases: []persistence.MatchingRelease{{ID: uuid.New(), ProviderKey: id, Name: "Direct"}},
			Responses: map[string]*persistence.ProviderCachedResponse{
				key: {ProviderSourceID: sourceID, ProviderID: providerID, CacheKey: key, Payload: payload},
			}, AcceptedProjectionRevision: strings.Repeat("a", 64),
		}
		raw, err := json.Marshal(projection)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.CanonicalUniverse.ReleaseIDs = append(snapshot.CanonicalUniverse.ReleaseIDs, id)
		snapshot.Lookups = append(snapshot.Lookups, persistence.MatchingFallbackCalculationLookupAuthority{
			RequestID: requestID, StageIndex: 2, ReleaseID: id, Kind: "provider_release_lookup",
			ProviderSourceID: sourceID, ProviderID: providerID, Endpoint: source.Endpoint,
			Configuration: source.ConfigurationIdentity, CacheKey: key, Input: input,
		})
		snapshot.LookupReceipts = append(snapshot.LookupReceipts, persistence.MatchingFallbackLookupReceipt{
			RunID: runID, RequestID: requestID, StageIndex: 2, ProviderSourceID: sourceID, ConfigurationIdentity: source.ConfigurationIdentity,
			CacheKey: key, RequestInput: input, Payload: payload, PayloadSHA256: digest(payload), AcceptedProjection: raw, ProjectionSHA256: digest(raw),
		})
	}
	inventory, err := frozenCanonicalFallbackInventory(snapshot)
	if err != nil || len(inventory) != 12 {
		t.Fatalf("inventory has %d releases, err = %v", len(inventory), err)
	}
	for i, release := range inventory {
		if release.ProviderKey != snapshot.CanonicalUniverse.ReleaseIDs[i] {
			t.Fatalf("release %d = %q", i, release.ProviderKey)
		}
	}
	missing := snapshot
	missing.LookupReceipts = snapshot.LookupReceipts[:11]
	if _, err := frozenCanonicalFallbackInventory(missing); err == nil {
		t.Fatal("missing lookup receipt accepted")
	}
	tampered := snapshot
	tampered.LookupReceipts = append([]persistence.MatchingFallbackLookupReceipt(nil), snapshot.LookupReceipts...)
	tampered.LookupReceipts[11].ProjectionSHA256 = strings.Repeat("0", 64)
	if _, err := frozenCanonicalFallbackInventory(tampered); err == nil {
		t.Fatal("altered projection digest accepted")
	}
	duplicate := snapshot
	duplicate.LookupReceipts = append([]persistence.MatchingFallbackLookupReceipt(nil), snapshot.LookupReceipts...)
	duplicate.LookupReceipts[11] = duplicate.LookupReceipts[0]
	if _, err := frozenCanonicalFallbackInventory(duplicate); err == nil {
		t.Fatal("duplicate receipt accepted")
	}
}
