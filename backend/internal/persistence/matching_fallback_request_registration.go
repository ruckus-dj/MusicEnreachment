package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

type fallbackRequestRegistration struct {
	RunID                 uuid.UUID
	StageIndex            int
	Role                  string
	RequestID             uuid.UUID
	ProviderSourceID      uuid.UUID
	ConfigurationIdentity string
	Kind                  string
	CacheKey              string
	CanonicalInput        json.RawMessage
	InputSHA256           []byte
}

// registerFallbackRequest records admission authority alongside the dependency,
// never by inferring identity from a cache row or an existing receipt.
func registerFallbackRequest(ctx context.Context, tx bun.Tx, runID uuid.UUID, stageIndex int, role string, sourceID uuid.UUID, configurationIdentity string, operation *Operation) error {
	if runID == uuid.Nil || stageIndex < 0 || sourceID == uuid.Nil || configurationIdentity == "" || operation == nil || operation.ID == uuid.Nil ||
		operation.ProviderCacheKey == nil || operation.ProviderSourceID == nil || *operation.ProviderSourceID != sourceID ||
		operation.ProviderConfigurationIdentity == nil || *operation.ProviderConfigurationIdentity != configurationIdentity {
		return fmt.Errorf("register fallback request: request scope is incomplete or unsupported")
	}
	canonical, err := canonicalMatchingJSON(operation.InputSnapshot)
	if err != nil {
		return fmt.Errorf("register fallback request: canonicalize input: %w", err)
	}
	var input fallbackProviderInput
	if err := json.Unmarshal(canonical, &input); err != nil {
		return fmt.Errorf("register fallback request: decode input: %w", err)
	}
	var stage policy.TypedFallbackQueryStage
	switch operation.Kind {
	case "provider_release_lookup":
		stage = policy.TypedFallbackQueryStage{Kind: "release_id", Query: input.MBID, Limit: 10}
	case "provider_release_search":
		stage = policy.TypedFallbackQueryStage{Kind: "album", Query: input.Query, Limit: 10}
	case "provider_recording_search":
		stage = policy.TypedFallbackQueryStage{Kind: "track", Query: input.Query, Limit: 10}
	}
	if role != "search" || !fallbackProviderInputMatches(stage, operation.Kind, *operation.ProviderCacheKey, canonical) {
		return fmt.Errorf("register fallback request: role, provider kind, and canonical input do not match")
	}
	digest := sha256.Sum256(canonical)
	_, err = tx.NewRaw(`INSERT INTO matching_fallback_request_registration
		(run_id,stage_index,role,request_id,provider_source_id,configuration_identity,kind,cache_key,canonical_input,input_sha256)
		VALUES (?,?,?,?,?,?,?, ?,?::jsonb,?)`, runID, stageIndex, role, operation.ID, sourceID, configurationIdentity,
		operation.Kind, *operation.ProviderCacheKey, string(canonical), digest[:]).Exec(ctx)
	return err
}

func validateFallbackRequestRegistration(registration fallbackRequestRegistration, expectedRole string, intent MatchingAcquisitionIntent, runID, requestID, sourceID uuid.UUID, configurationIdentity, operationKind, cacheKey string, operationInput json.RawMessage) error {
	if registration.Role != expectedRole || registration.StageIndex < 0 || registration.RunID != runID || registration.RequestID != requestID ||
		registration.ProviderSourceID != sourceID || registration.ConfigurationIdentity != configurationIdentity ||
		registration.Kind != operationKind || registration.CacheKey != cacheKey || len(registration.InputSHA256) != sha256.Size {
		return fmt.Errorf("registered fallback request scope is invalid")
	}
	canonical, err := canonicalMatchingJSON(registration.CanonicalInput)
	registeredIntent := intentRequestInput(intent, expectedRole, requestID)
	if err != nil || !matchingJSONEqual(canonical, operationInput) || expectedRole == "search" && registeredIntent != nil && !matchingJSONEqual(canonical, registeredIntent) ||
		!fallbackStageMatchesRequest(intent, expectedRole, operationKind, canonical, registration.StageIndex) {
		return fmt.Errorf("registered fallback request input differs from immutable request")
	}
	if expectedRole == "search" {
		var plan policy.TypedFallbackQueryPlan
		if json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil || len(plan.Stages) == 0 {
			return fmt.Errorf("registered fallback request descriptor is invalid")
		}
		if registration.StageIndex >= len(plan.Stages) {
			return fmt.Errorf("registered fallback request descriptor is invalid")
		}
		if cacheKey != fallbackStageCacheKey(plan.Stages[registration.StageIndex]) {
			return fmt.Errorf("registered fallback request cache key differs from descriptor")
		}
	}
	digest := sha256.Sum256(canonical)
	if !equalDigest(registration.InputSHA256, digest[:]) {
		return fmt.Errorf("registered fallback request input digest is invalid")
	}
	return nil
}

func intentRequestInput(intent MatchingAcquisitionIntent, role string, requestID uuid.UUID) json.RawMessage {
	if role == "search" {
		if len(intent.InitialProviderInputs) == 1 && intent.InitialProviderInputs[0].OperationID == requestID {
			return intent.InitialProviderInputs[0].Input
		}
	}
	return nil
}

func loadFallbackRequestRegistration(ctx context.Context, database bun.IDB, runID uuid.UUID, stageIndex int, role string, requestID uuid.UUID) (fallbackRequestRegistration, error) {
	var registration fallbackRequestRegistration
	err := database.NewRaw(`SELECT run_id,stage_index,role,request_id,provider_source_id,configuration_identity,kind,cache_key,canonical_input,input_sha256
		FROM matching_fallback_request_registration WHERE run_id=? AND stage_index=? AND role=? AND request_id=?`, runID, stageIndex, role, requestID).Scan(ctx, &registration.RunID, &registration.StageIndex, &registration.Role, &registration.RequestID, &registration.ProviderSourceID, &registration.ConfigurationIdentity, &registration.Kind, &registration.CacheKey, &registration.CanonicalInput, &registration.InputSHA256)
	return registration, err
}

func fallbackStageMatchesRequest(intent MatchingAcquisitionIntent, role, kind string, input json.RawMessage, stageIndexes ...int) bool {
	var plan policy.TypedFallbackQueryPlan
	if json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil || len(plan.Stages) == 0 || intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion {
		return false
	}
	if role == "search" {
		stageIndex := 0
		if len(stageIndexes) > 0 {
			stageIndex = stageIndexes[0]
		}
		if stageIndex < 0 || stageIndex >= len(plan.Stages) {
			return false
		}
		return queryStageIdentity(intent, stageIndex, kind, fallbackStageCacheKey(plan.Stages[stageIndex]), input)
	}
	return false
}

// queryStageIdentity validates a provider request against one exact
// immutable stage. Only stage zero is represented in InitialProviderInputs;
// later stages are authorized by their durable registration instead.
func queryStageIdentity(intent MatchingAcquisitionIntent, stageIndex int, kind, cacheKey string, input json.RawMessage) bool {
	var plan policy.TypedFallbackQueryPlan
	if intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion || json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil ||
		stageIndex < 0 || stageIndex >= len(plan.Stages) {
		return false
	}
	if !fallbackProviderInputMatches(plan.Stages[stageIndex], kind, cacheKey, input) {
		return false
	}
	if stageIndex == 0 {
		return len(intent.InitialProviderInputs) == 1 && intent.InitialProviderInputs[0].Kind == kind &&
			matchingJSONEqual(intent.InitialProviderInputs[0].Input, input) && intent.InitialProviderInputs[0].CacheKey == cacheKey
	}
	return true
}

type fallbackProviderInput struct {
	SchemaVersion int    `json:"schema_version"`
	Query         string `json:"query,omitempty"`
	MBID          string `json:"mbid,omitempty"`
	Offset        int    `json:"offset,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

func fallbackStageCacheKey(stage policy.TypedFallbackQueryStage) string {
	kind, prefix, ok := policy.ProviderKindForFallbackStage(stage.Kind)
	if !ok {
		return ""
	}
	if kind == "provider_release_lookup" {
		return prefix + ":" + stage.Query
	}
	return fmt.Sprintf("%s:%d:%d:%s", prefix, stage.Offset, stage.Limit, stage.Query)
}

func fallbackProviderInputMatches(stage policy.TypedFallbackQueryStage, kind, cacheKey string, input json.RawMessage) bool {
	providerKind, _, ok := policy.ProviderKindForFallbackStage(stage.Kind)
	var request fallbackProviderInput
	if !ok || providerKind != kind || stage.Query == "" || stage.Offset != 0 || stage.Limit != 10 ||
		cacheKey != fallbackStageCacheKey(stage) || json.Unmarshal(input, &request) != nil || request.SchemaVersion != 1 {
		return false
	}
	if kind == "provider_release_lookup" {
		expected, err := json.Marshal(fallbackProviderInput{SchemaVersion: 1, MBID: stage.Query})
		// Lookup input has no pagination or search flags. Require the exact
		// operation descriptor, without accepting unrelated lookup modes.
		return err == nil && validCanonicalID(stage.Query) && matchingJSONEqual(input, expected)
	}
	return request.Query == stage.Query && request.Offset == stage.Offset && request.Limit == stage.Limit
}
