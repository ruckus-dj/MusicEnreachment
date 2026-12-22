package persistence

import (
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func testValidateFallbackProviderInputUsesDirectReleaseIdentity(t *testing.T) {
	const id = "10000000-0000-4000-8000-000000000001"
	stage := policy.TypedFallbackQueryStage{Kind: "release_id", Query: id, Limit: 10}
	const input = `{"schema_version":1,"mbid":"` + id + `"}`
	for _, test := range []struct {
		name    string
		kind    string
		key     string
		input   string
		wantErr bool
	}{
		{"exact lookup", "provider_release_lookup", "release-lookup:" + id, input, false},
		{"search kind", "provider_release_search", "release-lookup:" + id, input, true},
		{"paginated key", "provider_release_lookup", "release-lookup:0:10:" + id, input, true},
		{"search request", "provider_release_lookup", "release-lookup:" + id, `{"schema_version":1,"query":"` + id + `"}`, true},
		{"lookup mode", "provider_release_lookup", "release-lookup:" + id, `{"schema_version":1,"mbid":"` + id + `","ttl_refresh":true}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			op := &Operation{Kind: test.kind, InputSnapshot: json.RawMessage(test.input), ProviderCacheKey: &test.key}
			if err := validateFallbackProviderInput(stage, op); (err != nil) != test.wantErr {
				t.Fatalf("validateFallbackProviderInput() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}

func TestValidateFallbackProviderInputUsesStageProviderKind(t *testing.T) {
	t.Run("direct release", testValidateFallbackProviderInputUsesDirectReleaseIdentity)

	stage := policy.TypedFallbackQueryStage{Kind: "track", Query: `release:"Album" AND recording:"Track"`, Limit: 10}
	input := json.RawMessage(`{"schema_version":1,"query":"release:\"Album\" AND recording:\"Track\"","offset":0,"limit":10}`)

	for _, test := range []struct {
		name        string
		stageKind   string
		kind        string
		cachePrefix string
		wantErr     bool
	}{
		{name: "recording search accepted", stageKind: "track", kind: "provider_recording_search", cachePrefix: "recording-search"},
		{name: "release search rejected", stageKind: "track", kind: "provider_release_search", cachePrefix: "recording-search", wantErr: true},
		{name: "unknown stage rejected", stageKind: "unknown", kind: "provider_recording_search", cachePrefix: "recording-search", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			requestStage := stage
			requestStage.Kind = test.stageKind
			key := test.cachePrefix + ":0:10:" + requestStage.Query
			err := validateFallbackProviderInput(requestStage, &Operation{
				Kind: test.kind, InputSnapshot: input, ProviderCacheKey: &key,
			})
			if (err != nil) != test.wantErr {
				t.Fatalf("validateFallbackProviderInput() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}
