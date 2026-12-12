package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

type acoustIDLookupIntent struct {
	SchemaVersion int       `json:"schema_version"`
	WorkID        uuid.UUID `json:"work_id"`
}

func decodeAcoustIDLookupIntent(raw []byte) (acoustIDLookupIntent, error) {
	var intent acoustIDLookupIntent
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil || intent.SchemaVersion != 1 || intent.WorkID == uuid.Nil ||
		decoder.Decode(new(any)) != io.EOF {
		return acoustIDLookupIntent{}, errors.New("invalid AcoustID lookup command")
	}
	return intent, nil
}

type acoustIDCachedResponse struct {
	Available bool             `json:"available"`
	Results   []acoustid.Match `json:"results"`
	Raw       json.RawMessage  `json:"raw"`
}

// CachedAcoustIDEvidence reads only the accepted response for this captured
// file cache key. It does not query the provider or join entity-global data.
func (service *ProviderFetchService) CachedAcoustIDEvidence(ctx context.Context, sourceID uuid.UUID, cacheKey, recordingID string) (*float64, bool, error) {
	response, err := service.cache.GetCachedResponse(ctx, sourceID, cacheKey)
	if err != nil || response == nil || len(response.Payload) == 0 {
		return nil, false, err
	}
	var cached acoustIDCachedResponse
	if err := json.Unmarshal(response.Payload, &cached); err != nil {
		return nil, false, fmt.Errorf("decode cached AcoustID response: %w", err)
	}
	if !cached.Available {
		return nil, false, nil
	}
	return acoustid.MaxScoreForRecording(acoustid.LookupResult{Available: true, Matches: cached.Results}, recordingID), true, nil
}

// StartAcoustIDLookup admits a durable, ID-only provider delivery. Cache
// identity is a versioned digest of captured input, never the application key.
func (service *ProviderFetchService) StartAcoustIDLookup(ctx context.Context, workID uuid.UUID, explicitRefresh bool) (*persistence.Operation, error) {
	if service.operations == nil || service.river == nil {
		return nil, fmt.Errorf("durable provider operations are unavailable")
	}
	var operation *persistence.Operation
	operationID := uuid.New()
	args := ProviderFetchOperationArgs{OperationID: operationID}
	if err := service.operations.CreateAcoustIDLookupOperationAndEnqueue(ctx, workID, explicitRefresh, service.river, args, acoustIDFetchInsertOpts(), func(capture persistence.AcoustIDLookupCapture) (*persistence.Operation, error) {
		if _, valid := acoustid.LookupDuration(capture.SavedReportedDuration); !valid {
			return nil, fmt.Errorf("AcoustID lookup input is invalid")
		}
		intent := acoustIDLookupIntent{SchemaVersion: 1, WorkID: capture.WorkID}
		snapshot, err := json.Marshal(intent)
		if err != nil {
			return nil, fmt.Errorf("encode AcoustID lookup intent: %w", err)
		}
		cacheKey, err := persistence.AcoustIDRequestCacheKey(capture.AcoustIDLookupRequestIdentity)
		if err != nil {
			return nil, fmt.Errorf("encode AcoustID cache identity: %w", err)
		}
		sourceID, identity := capture.ProviderSourceID, capture.ConfigurationIdentity
		operation = &persistence.Operation{
			ID: operationID, Kind: acoustIDLookupOperationKind, State: "queued", Stage: "queued", InputSnapshot: snapshot,
			ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity,
			ProviderCacheKey: &cacheKey, ProviderExplicitRefresh: explicitRefresh,
		}
		return operation, nil
	}); err != nil {
		return nil, err
	}
	return operation, nil
}

func (service *ProviderFetchService) executeAcoustIDOperation(ctx context.Context, operations *Operations, operation *persistence.Operation, epoch, jobID int64) error {
	started := time.Now()
	fail := func(code, safe string, status int, cause error) error {
		observedStage := providerObservedStage(ctx)
		outcome := providerOutcomeAtStage(providerOutcomeWithCause(code, status, cause), observedStage)
		attrs := []any{"operation_id", operation.ID, "job_id", jobID, "execution_epoch", epoch,
			"reason", outcome.Reason, "elapsed_ms", time.Since(started).Milliseconds()}
		if delivery, ok := provideractivity.DeliveryFromContext(ctx); ok {
			attrs = append(attrs, "attempt", delivery.Attempt)
		}
		if observedStage != "" {
			attrs = append(attrs, "stage", string(observedStage))
		}
		if outcome.HTTPStatus != 0 {
			attrs = append(attrs, "http_status", outcome.HTTPStatus)
		}
		slog.WarnContext(ctx, "AcoustID lookup failed", attrs...)
		if err := operations.FailForProviderDelivery(ctx, operation, epoch, "provider_fetch_failed", safe+" Cached data was retained."); err != nil {
			return err
		}
		deliverydiagnostic.ReportFailure(ctx, outcome)
		return nil
	}
	readFailure := func(cause error, safe string) error {
		if providerDatabaseFailure(cause) {
			return fail("database_error", safe, 0, cause)
		}
		return fail("reason_unknown", safe, 0, cause)
	}
	if operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil {
		return fail("invalid_command", "The AcoustID command does not have a provider identity.", 0, nil)
	}
	intent, err := decodeAcoustIDLookupIntent(operation.InputSnapshot)
	if err != nil {
		return fail("invalid_command", "The AcoustID command has an invalid source identity.", 0, nil)
	}
	if err := operations.RunningForProviderDelivery(ctx, operation, epoch, "fetching_acoustid"); err != nil {
		return err
	}
	fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch}
	input, err := service.cache.ReadCurrentAcoustIDLookup(ctx, intent.WorkID, *operation.ProviderSourceID, fence)
	if errors.Is(err, persistence.ErrSourceAnalysisStale) {
		return fail("source_changed", "The source or its usable fingerprint is no longer current.", 0, err)
	}
	if err != nil {
		return readFailure(err, "The current AcoustID inputs could not be read.")
	}
	if input.Cached && !operation.ProviderExplicitRefresh {
		return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_cache_reused")
	}
	_, present, currentRevision, err := service.registry.ReadAcoustIDCredential(ctx)
	if err != nil {
		return readFailure(err, "The AcoustID configuration could not be read.")
	}
	if !present || currentRevision != input.Revision {
		return fail("configuration_changed", "The AcoustID configuration changed before the request.", 0, nil)
	}
	duration, validDuration := acoustid.LookupDuration(input.ReportedDuration)
	if !validDuration {
		return fail("invalid_input", "The saved fingerprint duration is invalid.", 0, nil)
	}
	ticket, err := service.cache.BeginAcoustIDRefresh(ctx, *operation.ProviderSourceID, input.CacheKey, input.Revision)
	if err != nil {
		return fail("refresh_reservation_failed", "The AcoustID result could not be reserved.", 0, err)
	}
	started = time.Now()
	result, err := service.factory.LookupAcoustIDUnderRevision(ctx, input.Revision, input.Fingerprint, duration)
	if err != nil {
		code, status, safe := acoustid.FailureDiagnostic(err)
		return fail(code, safe, status, err)
	}
	if !result.Available {
		return fail("configuration_unavailable", "The current AcoustID configuration is unavailable.", 0, nil)
	}
	provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
	started = time.Now()
	payload, err := json.Marshal(acoustIDCachedResponse{Available: result.Available, Results: result.Matches, Raw: result.Raw})
	if err != nil {
		return fail("encode_failed", "The AcoustID result could not be encoded.", 0, err)
	}
	provideractivity.MarkStage(ctx, provideractivity.StageSavingResult)
	if err := service.cache.ApplyAcoustIDResponse(ctx, ticket, input.Revision, service.now().UTC(), payload, fence); err != nil {
		return fail("save_failed", "The AcoustID result could not be saved.", 0, err)
	}
	return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_response_saved")
}
