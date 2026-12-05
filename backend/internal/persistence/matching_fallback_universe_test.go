package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestMatchingFallbackUniverseFromReceipt(t *testing.T) {
	payload := json.RawMessage(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000001","title":"search title must not be authority","score":93,"releases":[{"id":"00000000-0000-4000-8000-000000000002","title":"wrong"},{"id":"00000000-0000-4000-8000-000000000003"}]}]}`)
	canonical, err := canonicalMatchingJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	receipt := MatchingFallbackSearchReceipt{
		RequestID: uuid.New(), Payload: payload, PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(digest[:]),
	}
	manifest, err := MatchingFallbackUniverseFromReceipt("provider_recording_search", receipt)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "title") || len(manifest.ReleaseIDs) != 2 || len(manifest.Hits) != 1 ||
		len(manifest.Hits[0].ReleaseIDs) != 2 || manifest.Hits[0].Score == nil || *manifest.Hits[0].Score != 93 {
		t.Fatalf("unexpected universe: %s", raw)
	}
	if err := ValidateMatchingFallbackUniverse(manifest, receipt); err != nil {
		t.Fatal(err)
	}
	manifest.Hits[0].ReleaseIDs = manifest.Hits[0].ReleaseIDs[:1]
	if err := ValidateMatchingFallbackUniverse(manifest, receipt); err == nil {
		t.Fatal("changed association accepted")
	}
	receipt.PayloadDigestVersion = 1
	if _, err := MatchingFallbackUniverseFromReceipt("provider_recording_search", receipt); err == nil {
		t.Fatal("legacy receipt promoted")
	}
}

func TestMatchingFallbackUniverseRecordingHitCanExpandPastTen(t *testing.T) {
	var releases []string
	for i := 1; i <= 12; i++ {
		releases = append(releases, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d"}`, i))
	}
	payload := json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000100","releases":[%s]}]}`, strings.Join(releases, ",")))
	canonical, err := canonicalMatchingJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	receipt := MatchingFallbackSearchReceipt{
		RequestID: uuid.New(), Payload: payload, PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(digest[:]),
	}
	manifest, err := MatchingFallbackUniverseFromReceipt("provider_recording_search", receipt)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.ReleaseIDs) != 12 || len(manifest.Hits[0].ReleaseIDs) != 12 || manifest.Hits[0].Score != nil {
		t.Fatalf("unexpected expanded universe: %+v", manifest)
	}
}

func TestCanonicalFallbackSearchProof(t *testing.T) {
	payload := json.RawMessage(`{"count":1,"offset":0,"releases":[{"id":"00000000-0000-4000-8000-000000000001","score":83}]}`)
	canonical, err := canonicalMatchingJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	receipt := MatchingFallbackSearchReceipt{
		RequestID: uuid.New(), Payload: payload, PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(digest[:]),
	}
	universe, err := MatchingFallbackUniverseFromReceipt("provider_release_search", receipt)
	if err != nil {
		t.Fatal(err)
	}
	makePhase := func(manifest MatchingFallbackUniverse, ids []string) MatchingAcquisitionPhase {
		input, err := json.Marshal(map[string]any{"release_ids": ids, "search_manifest": manifest})
		if err != nil {
			t.Fatal(err)
		}
		return MatchingAcquisitionPhase{Input: input, Output: json.RawMessage(`{"canonical_mode":"canonical_fallback_v1","lookups":[]}`)}
	}
	phase := makePhase(universe, universe.ReleaseIDs)
	canonicalMode, err := validateCanonicalFallbackSearchProof(phase, universe.Kind, receipt, 1)
	if err != nil || !canonicalMode {
		t.Fatalf("canonical proof: marked=%v error=%v", canonicalMode, err)
	}
	for _, tc := range []struct {
		name  string
		phase MatchingAcquisitionPhase
		count int
	}{
		{name: "missing child", phase: phase, count: 0},
		{name: "different lookup key", phase: makePhase(universe, []string{"00000000-0000-4000-8000-000000000002"}), count: 1},
		{name: "unknown mode", phase: MatchingAcquisitionPhase{Input: phase.Input, Output: json.RawMessage(`{"canonical_mode":"other"}`)}, count: 1},
		{name: "null mode", phase: MatchingAcquisitionPhase{Input: phase.Input, Output: json.RawMessage(`{"canonical_mode":null}`)}, count: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if marked, err := validateCanonicalFallbackSearchProof(tc.phase, universe.Kind, receipt, tc.count); !marked || err == nil {
				t.Fatalf("marked=%v error=%v; want rejection", marked, err)
			}
		})
	}
	for _, field := range []string{"id", "score"} {
		t.Run("changed "+field, func(t *testing.T) {
			altered := universe
			altered.Hits = append([]MatchingFallbackUniverseHit(nil), universe.Hits...)
			if field == "id" {
				altered.Hits[0].ID = "00000000-0000-4000-8000-000000000002"
			} else {
				score := 84.0
				altered.Hits[0].Score = &score
			}
			if _, err := validateCanonicalFallbackSearchProof(makePhase(altered, universe.ReleaseIDs), universe.Kind, receipt, 1); err == nil {
				t.Fatal("altered owned search accepted")
			}
		})
	}
	var injected map[string]any
	if err := json.Unmarshal(phase.Input, &injected); err != nil {
		t.Fatal(err)
	}
	injected["search_manifest"].(map[string]any)["title"] = "untrusted search header"
	extra, err := json.Marshal(injected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateCanonicalFallbackSearchProof(MatchingAcquisitionPhase{Input: extra, Output: phase.Output}, universe.Kind, receipt, 1); err == nil {
		t.Fatal("search header accepted in compact manifest")
	}
	legacy := phase
	legacy.Output = json.RawMessage(`{"lookups":[]}`)
	if marked, err := validateCanonicalFallbackSearchProof(legacy, universe.Kind, receipt, 1); err == nil || marked {
		t.Fatalf("legacy output: marked=%v error=%v", marked, err)
	}
}
