package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

// MatchingFallbackSearchReceipt is the accepted authority for a run's first
// fallback provider request. Cache refreshes do not alter this snapshot.
type MatchingFallbackSearchReceipt struct {
	RunID                 uuid.UUID       `json:"run_id"`
	RequestID             uuid.UUID       `json:"request_id"`
	StageIndex            int             `json:"stage_index"`
	ProviderSourceID      uuid.UUID       `json:"provider_source_id"`
	ConfigurationIdentity string          `json:"configuration_identity"`
	CacheKey              string          `json:"cache_key"`
	RequestInput          json.RawMessage `json:"request_input"`
	Payload               json.RawMessage `json:"payload"`
	PayloadSHA256         string          `json:"payload_sha256"`
	PayloadDigestVersion  int             `json:"payload_digest_version"`
	CacheRevision         *string         `json:"cache_revision,omitempty"`
	CacheGeneration       int64           `json:"cache_generation"`
	FetchOrder            int64           `json:"fetch_order"`
	ExecutionEpoch        int64           `json:"execution_epoch"`
	ProviderAttempt       int             `json:"provider_attempt"`
	RiverJobID            int64           `json:"river_job_id"`
	AcceptedAt            string          `json:"accepted_at"`
}

// GetMatchingFallbackSearchReceipt reads only the immutable receipt and its
// immutable request/run scope; it never consults the mutable provider cache.
func (repository *SetupManagerRepository) GetMatchingFallbackSearchReceipt(ctx context.Context, runID, requestID uuid.UUID) (*MatchingFallbackSearchReceipt, error) {
	return getMatchingFallbackSearchReceipt(ctx, repository.db, runID, requestID)
}

func getMatchingFallbackSearchReceipt(ctx context.Context, database bun.IDB, runID, requestID uuid.UUID) (*MatchingFallbackSearchReceipt, error) {
	if runID == uuid.Nil || requestID == uuid.Nil {
		return nil, fmt.Errorf("matching fallback search receipt identity is required")
	}
	receipt := new(MatchingFallbackSearchReceipt)
	var digest []byte
	var payloadDigestVersion int
	var payloadText string
	var intentBytes []byte
	var runSourceID uuid.UUID
	var runConfigurationIdentity string
	var registration fallbackRequestRegistration
	err := database.NewRaw(`SELECT receipt.run_id,receipt.request_id,receipt.stage_index,
		receipt.provider_source_id,receipt.configuration_identity,receipt.cache_key,
		receipt.request_input,receipt.payload::text,receipt.payload_sha256,receipt.payload_digest_version,receipt.cache_revision,
		receipt.cache_generation,receipt.fetch_order,receipt.execution_epoch,
		receipt.provider_attempt,receipt.river_job_id,receipt.accepted_at::text,acquisition.intent,
		run.provider_source_id,run.provider_configuration_identity
		FROM matching_fallback_search_receipt receipt
		JOIN matching_run run ON run.id=receipt.run_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id AND acquisition.intent_version=3
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id AND dependency.request_id=receipt.request_id
		WHERE receipt.run_id=? AND receipt.request_id=?`, runID, requestID).Scan(ctx,
		&receipt.RunID, &receipt.RequestID, &receipt.StageIndex, &receipt.ProviderSourceID,
		&receipt.ConfigurationIdentity, &receipt.CacheKey, &receipt.RequestInput, &payloadText,
		&digest, &payloadDigestVersion, &receipt.CacheRevision, &receipt.CacheGeneration, &receipt.FetchOrder,
		&receipt.ExecutionEpoch, &receipt.ProviderAttempt, &receipt.RiverJobID, &receipt.AcceptedAt, &intentBytes,
		&runSourceID, &runConfigurationIdentity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read matching fallback search receipt: %w", err)
	}
	if len(digest) != sha256.Size || receipt.StageIndex < 0 || receipt.CacheGeneration < 1 || receipt.FetchOrder < 1 ||
		receipt.ExecutionEpoch < 1 || receipt.ProviderAttempt < 1 || receipt.RiverJobID < 1 {
		return nil, fmt.Errorf("read matching fallback search receipt: saved receipt is invalid")
	}
	if payloadDigestVersion != 2 {
		return nil, fmt.Errorf("read matching fallback search receipt: payload digest version is invalid")
	}
	receipt.PayloadDigestVersion = payloadDigestVersion
	receipt.Payload, err = canonicalMatchingJSON(json.RawMessage(payloadText))
	if err != nil {
		return nil, fmt.Errorf("read matching fallback search receipt: saved payload is invalid")
	}
	actualDigest := sha256.Sum256(receipt.Payload)
	if !equalDigest(digest, actualDigest[:]) {
		return nil, fmt.Errorf("read matching fallback search receipt: payload digest changed")
	}
	var intent MatchingAcquisitionIntent
	var plan policy.TypedFallbackQueryPlan
	if json.Unmarshal(intentBytes, &intent) != nil || intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion ||
		json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil || receipt.StageIndex >= len(plan.Stages) ||
		runSourceID != receipt.ProviderSourceID || runConfigurationIdentity != receipt.ConfigurationIdentity {
		return nil, fmt.Errorf("read matching fallback search receipt: saved request scope is invalid")
	}
	registration, err = loadFallbackRequestRegistration(ctx, database, runID, receipt.StageIndex, "search", requestID)
	if err != nil || registration.ProviderSourceID != receipt.ProviderSourceID || registration.ConfigurationIdentity != receipt.ConfigurationIdentity ||
		validateFallbackRequestRegistration(registration, "search", intent, runID, requestID, receipt.ProviderSourceID, receipt.ConfigurationIdentity, registration.Kind, receipt.CacheKey, receipt.RequestInput) != nil ||
		!fallbackStageMatchesRequest(intent, "search", registration.Kind, receipt.RequestInput, receipt.StageIndex) {
		return nil, fmt.Errorf("read matching fallback search receipt: immutable request registration is unavailable or invalid")
	}
	if registration.Kind == "provider_release_lookup" {
		if _, err := MatchingFallbackReleaseLookupIDs(plan.Stages[receipt.StageIndex].Query, receipt.Payload); err != nil {
			return nil, fmt.Errorf("read matching fallback release lookup receipt: %w", err)
		}
	} else if _, err := FallbackSearchReleaseIDs(registration.Kind, receipt.Payload); err != nil {
		return nil, fmt.Errorf("read matching fallback search receipt: %w", err)
	}
	receipt.PayloadSHA256 = hex.EncodeToString(digest)
	return receipt, nil
}

// ReplayAutomaticFallbackSearchReceipt returns only a receipt owned by this
// currently claimed fallback query delivery. The bool identifies a registered
// direct release stage, which must not settle from ordinary cache reuse.
// The receipt's accepted fence intentionally need not equal the replay epoch.
func (repository *ProviderCacheRepository) ReplayAutomaticFallbackSearchReceipt(ctx context.Context, fence ProviderDeliveryFence) (*MatchingFallbackSearchReceipt, bool, error) {
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return nil, false, fmt.Errorf("replay automatic fallback search receipt: delivery fence is required")
	}
	var runID uuid.UUID
	var kind, state, configurationIdentity, cacheKey string
	var attempt int
	var jobID sql.NullInt64
	var epoch int64
	var sourceID uuid.UUID
	var planBytes json.RawMessage
	var registered bool
	err := repository.db.NewRaw(`SELECT operation.kind,operation.state,operation.attempt,operation.river_job_id,
		operation.provider_execution_epoch,operation.provider_source_id,operation.provider_configuration_identity,
		operation.provider_cache_key,run.id,acquisition.intent->'fallback_query_plan',
		EXISTS(SELECT 1 FROM matching_fallback_request_registration registration
			WHERE registration.run_id=run.id AND registration.request_id=operation.id AND registration.role='search')
		FROM operation JOIN matching_provider_dependency dependency ON dependency.request_id=operation.id
		JOIN matching_run run ON run.id=dependency.parent_run_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id AND acquisition.intent_version=3
		WHERE operation.id=?`, fence.OperationID).Scan(ctx, &kind, &state, &attempt, &jobID, &epoch, &sourceID,
		&configurationIdentity, &cacheKey, &runID, &planBytes, &registered)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("replay automatic fallback search receipt: read delivery: %w", err)
	}
	direct := kind == "provider_release_lookup" && registered
	if !direct && kind != "provider_release_search" && kind != "provider_recording_search" {
		return nil, false, nil
	}
	if state != "running" || attempt != fence.Attempt || !jobID.Valid || jobID.Int64 != fence.RiverJobID || epoch != fence.ExecutionEpoch {
		return nil, false, fmt.Errorf("replay automatic fallback search receipt: delivery is stale")
	}
	receipt, err := getMatchingFallbackSearchReceipt(ctx, repository.db, runID, fence.OperationID)
	if err != nil || receipt == nil {
		return receipt, direct, err
	}
	if receipt.ProviderSourceID != sourceID || receipt.ConfigurationIdentity != configurationIdentity || receipt.CacheKey != cacheKey {
		return nil, false, fmt.Errorf("replay automatic fallback search receipt: provider scope changed")
	}
	var plan policy.TypedFallbackQueryPlan
	if err := json.Unmarshal(planBytes, &plan); err != nil || receipt.StageIndex >= len(plan.Stages) {
		return nil, false, errors.New("replay automatic fallback search receipt: logical stage is invalid")
	}
	expected, err := matchingFallbackStageFact(plan.Stages[receipt.StageIndex], receipt.Payload)
	if err != nil {
		return nil, false, fmt.Errorf("replay automatic fallback search receipt: %w", err)
	}
	saved, err := repository.GetMatchingFallbackStageFact(ctx, runID, receipt.StageIndex)
	if err != nil {
		return nil, false, err
	}
	if saved == nil || !matchingFallbackStageFactEqual(*saved, expected) {
		return nil, false, errors.New("replay automatic fallback search receipt: accepted stage fact is missing or changed")
	}
	return receipt, direct, nil
}

// captureAutomaticFallbackSearchReceipt is called inside the provider
// acceptance transaction, after the child delivery has been fenced and before
// it can settle. The request registration, admission intent and binding used
// here don't change when the parent advances. The receipt's foreign keys
// protect the run and dependency from deletion, not from progress updates.
func (repository *ProviderCacheRepository) captureAutomaticFallbackSearchReceipt(
	ctx context.Context,
	tx bun.Tx,
	fence ProviderDeliveryFence,
	ticket ProviderRefreshTicket,
	payload []byte,
	revision string,
) error {
	var runID uuid.UUID
	var intentBytes []byte
	var sourceID uuid.UUID
	var configurationIdentity, cacheKey string
	var inputBytes []byte
	var operationKind string
	var stage sql.NullInt64
	err := tx.NewRaw(`SELECT run.id,acquisition.intent,run.provider_source_id,run.provider_configuration_identity,
		dependency.cache_key,operation.input_snapshot,operation.kind,registration.stage_index
		FROM operation
		JOIN matching_provider_dependency dependency ON dependency.request_id=operation.id
		JOIN matching_run run ON run.id=dependency.parent_run_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id AND acquisition.intent_version=3
		LEFT JOIN matching_fallback_request_registration registration
			ON registration.request_id=operation.id AND registration.run_id=run.id AND registration.role='search'
		WHERE operation.id=? AND (operation.kind IN ('provider_release_search','provider_recording_search')
			OR registration.request_id IS NOT NULL)`, fence.OperationID).
		Scan(ctx, &runID, &intentBytes, &sourceID, &configurationIdentity, &cacheKey, &inputBytes, &operationKind, &stage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Not a fallback retrieval stage (e.g. a hydration lookup).
	}
	if err != nil {
		return err
	}
	if !stage.Valid || operationKind != "provider_release_search" && operationKind != "provider_recording_search" &&
		operationKind != "provider_release_lookup" {
		return errors.New("accepted fallback response has no immutable request registration")
	}
	stageIndex := int(stage.Int64)
	var intent MatchingAcquisitionIntent
	if json.Unmarshal(intentBytes, &intent) != nil || intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion ||
		sourceID != ticket.ProviderSourceID || configurationIdentity != ticket.ConfigurationIdentity || cacheKey != ticket.CacheKey {
		return errors.New("accepted fallback response differs from its registered request")
	}
	var plan policy.TypedFallbackQueryPlan
	if json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil || stageIndex < 0 || stageIndex >= len(plan.Stages) {
		return errors.New("accepted fallback response has no registered plan stage")
	}
	registration, err := loadFallbackRequestRegistration(ctx, tx, runID, stageIndex, "search", fence.OperationID)
	if err != nil {
		return fmt.Errorf("read immutable fallback response registration: %w", err)
	}
	if err := validateFallbackRequestRegistration(registration, "search", intent, runID, fence.OperationID, sourceID, configurationIdentity, operationKind, cacheKey, inputBytes); err != nil {
		return fmt.Errorf("accepted fallback response immutable request registration is invalid: %w", err)
	}
	var canonicalPayload string
	if err := tx.NewRaw(`SELECT ?::jsonb::text`, string(payload)).Scan(ctx, &canonicalPayload); err != nil {
		return err
	}
	apiPayload, err := json.Marshal(json.RawMessage(canonicalPayload))
	if err != nil {
		return err
	}
	canonicalReceiptPayload, err := canonicalMatchingJSON(apiPayload)
	if err != nil {
		return err
	}
	fact, err := matchingFallbackStageFact(plan.Stages[stageIndex], canonicalReceiptPayload)
	if err != nil {
		return fmt.Errorf("accept fallback search: %w", err)
	}
	if err := insertMatchingFallbackStageFact(ctx, tx, runID, stageIndex, fact); err != nil {
		return err
	}
	digest := sha256.Sum256(canonicalReceiptPayload)
	receipt := MatchingFallbackSearchReceipt{
		RunID: runID, RequestID: fence.OperationID, StageIndex: stageIndex, ProviderSourceID: ticket.ProviderSourceID,
		ConfigurationIdentity: ticket.ConfigurationIdentity, CacheKey: cacheKey, RequestInput: registration.CanonicalInput,
		Payload: canonicalReceiptPayload, PayloadSHA256: hex.EncodeToString(digest[:]), PayloadDigestVersion: 2, CacheRevision: nullablePointer(revision),
		CacheGeneration: ticket.Generation, FetchOrder: ticket.FetchOrder, ExecutionEpoch: fence.ExecutionEpoch,
		ProviderAttempt: fence.Attempt, RiverJobID: fence.RiverJobID,
	}
	return insertOrVerifyFallbackReceipt(ctx, tx, receipt, digest[:])
}

func insertOrVerifyFallbackReceipt(ctx context.Context, tx bun.Tx, receipt MatchingFallbackSearchReceipt, digest []byte) error {
	// The fenced child result write serializes capture for this request.
	// A receipt is insert-only, so comparing a replay needs no row lock.
	var prior MatchingFallbackSearchReceipt
	var priorDigest []byte
	var priorPayloadText string
	var priorDigestVersion int
	err := tx.NewRaw(`SELECT run_id,request_id,stage_index,provider_source_id,configuration_identity,cache_key,
		request_input,payload::text,payload_sha256,payload_digest_version,cache_revision,cache_generation,fetch_order,execution_epoch,
		provider_attempt,river_job_id FROM matching_fallback_search_receipt WHERE request_id=?`, receipt.RequestID).
		Scan(ctx, &prior.RunID, &prior.RequestID, &prior.StageIndex, &prior.ProviderSourceID,
			&prior.ConfigurationIdentity, &prior.CacheKey, &prior.RequestInput, &priorPayloadText, &priorDigest, &priorDigestVersion,
			&prior.CacheRevision, &prior.CacheGeneration, &prior.FetchOrder, &prior.ExecutionEpoch,
			&prior.ProviderAttempt, &prior.RiverJobID)
	if err == nil {
		prior.Payload, err = canonicalMatchingJSON(json.RawMessage(priorPayloadText))
		if err != nil {
			return err
		}
		if priorDigestVersion != 2 {
			return errors.New("saved automatic fallback search receipt has invalid digest version")
		}
		priorDigestInput := prior.Payload
		priorHash := sha256.Sum256(priorDigestInput)
		if prior.RunID != receipt.RunID || prior.StageIndex != receipt.StageIndex || prior.ProviderSourceID != receipt.ProviderSourceID ||
			prior.ConfigurationIdentity != receipt.ConfigurationIdentity || prior.CacheKey != receipt.CacheKey ||
			!matchingJSONEqual(prior.RequestInput, receipt.RequestInput) || !matchingJSONEqual(prior.Payload, receipt.Payload) ||
			!equalDigest(priorDigest, priorHash[:]) || nullableString(prior.CacheRevision) != nullableString(receipt.CacheRevision) ||
			prior.CacheGeneration != receipt.CacheGeneration || prior.FetchOrder != receipt.FetchOrder ||
			prior.ExecutionEpoch != receipt.ExecutionEpoch || prior.ProviderAttempt != receipt.ProviderAttempt || prior.RiverJobID != receipt.RiverJobID {
			return errors.New("conflicting automatic fallback search receipt recapture")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.NewRaw(`INSERT INTO matching_fallback_search_receipt
		(run_id,request_id,stage_index,provider_source_id,configuration_identity,cache_key,request_input,payload,
		payload_sha256,payload_digest_version,cache_revision,cache_generation,fetch_order,execution_epoch,provider_attempt,river_job_id)
		VALUES (?,?,?,?,?,?,?::jsonb,?::jsonb,?,?,NULLIF(?,''),?,?,?,?,?)`, receipt.RunID, receipt.RequestID,
		receipt.StageIndex, receipt.ProviderSourceID, receipt.ConfigurationIdentity, receipt.CacheKey,
		string(receipt.RequestInput), string(receipt.Payload), digest, 2, nullableString(receipt.CacheRevision),
		receipt.CacheGeneration, receipt.FetchOrder, receipt.ExecutionEpoch, receipt.ProviderAttempt, receipt.RiverJobID).Exec(ctx)
	return err
}

func nullablePointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func matchingJSONEqual(left, right json.RawMessage) bool {
	canonicalLeft, err := canonicalMatchingJSON(left)
	if err != nil {
		return false
	}
	canonicalRight, err := canonicalMatchingJSON(right)
	return err == nil && equalDigest(canonicalLeft, canonicalRight)
}

func mustJSON(value any) []byte { data, _ := json.Marshal(value); return data }
