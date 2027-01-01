package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

// StartAcoustIDLookup admits a durable, ID-only provider delivery. Cache
// identity is a versioned digest of captured input, never the application key.
func (service *ProviderFetchService) StartAcoustIDLookup(ctx context.Context, workID uuid.UUID, explicitRefresh bool) (*persistence.Operation, error) {
	if service.operations == nil || service.river == nil {
		return nil, fmt.Errorf("durable provider operations are unavailable")
	}
	return service.operations.StartOrReuseAcoustIDLookup(ctx, workID, explicitRefresh, service.river, acoustIDFetchInsertOpts(), acoustIDOperationBuilder(explicitRefresh))
}

func acoustIDOperationBuilder(explicitRefresh bool) persistence.AcoustIDOperationBuilder {
	return func(capture persistence.AcoustIDLookupCapture) (*persistence.Operation, river.JobArgs, error) {
		id := uuid.New()
		op, err := newAcoustIDOperation(id, capture, explicitRefresh)
		return op, ProviderFetchOperationArgs{OperationID: id}, err
	}
}

func newAcoustIDOperation(operationID uuid.UUID, capture persistence.AcoustIDLookupCapture, explicitRefresh bool) (*persistence.Operation, error) {
	if _, valid := acoustid.LookupDuration(capture.SavedReportedDuration); !valid {
		return nil, fmt.Errorf("AcoustID lookup input is invalid")
	}
	intent := persistence.AcoustIDLookupIntent{SchemaVersion: 1, WorkID: capture.WorkID}
	snapshot, err := json.Marshal(intent)
	if err != nil {
		return nil, fmt.Errorf("encode AcoustID lookup intent: %w", err)
	}
	cacheKey, err := persistence.AcoustIDRequestCacheKey(capture.AcoustIDLookupRequestIdentity)
	if err != nil {
		return nil, fmt.Errorf("encode AcoustID cache identity: %w", err)
	}
	sourceID, identity := capture.ProviderSourceID, capture.ConfigurationIdentity
	return &persistence.Operation{
		ID: operationID, Kind: acoustIDLookupOperationKind, State: "queued", Stage: "queued", InputSnapshot: snapshot,
		ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity,
		ProviderCacheKey: &cacheKey, ProviderExplicitRefresh: explicitRefresh,
	}, nil
}

func (service *ProviderFetchService) executeAcoustIDOperation(ctx context.Context, operations *Operations, operation *persistence.Operation, epoch, jobID int64) error {
	started := time.Now()
	fail := func(code, safe string, status int, cause error, details ...any) error {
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
		slog.WarnContext(ctx, "AcoustID lookup failed", append(attrs, details...)...)
		stage := "provider_fetch_failed"
		if code == "source_changed" {
			stage = code
		}
		return operations.FailForProviderDelivery(ctx, operation, epoch, stage, safe+" Cached data was retained.", outcome)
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
	intent, err := persistence.DecodeAcoustIDLookupIntent(operation.InputSnapshot)
	if err != nil {
		return fail("invalid_command", "The AcoustID command has an invalid source identity.", 0, nil)
	}
	if err := operations.RunningForProviderDelivery(ctx, operation, epoch, "fetching_acoustid"); err != nil {
		return err
	}
	fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch}
	input, err := service.cache.ReadCurrentAcoustIDLookup(ctx, intent.WorkID, *operation.ProviderSourceID, *operation.ProviderCacheKey, fence)
	if errors.Is(err, persistence.ErrSourceAnalysisStale) {
		return fail("source_changed", "The source or its usable fingerprint is no longer current.", 0, err)
	}
	if err != nil {
		return readFailure(err, "The current AcoustID inputs could not be read.")
	}
	if input.Cached && !operation.ProviderExplicitRefresh {
		return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_cache_reused")
	}
	pair, err := service.registry.ReadAcoustIDCredentials(ctx)
	if err != nil {
		return readFailure(err, "The AcoustID configuration could not be read.")
	}
	if !pair.Ready() || pair.Revision != input.Revision {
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
	lookupCtx, failureAttrs := acoustid.WithFailureDiagnostics(ctx)
	result, err := service.factory.LookupAcoustIDUnderRevision(lookupCtx, input.Revision, input.Fingerprint, duration)
	if errors.Is(err, acoustid.ErrCredentialsChanged) {
		return fail("configuration_changed", "The AcoustID configuration changed before the request.", 0, nil)
	}
	if err != nil {
		code, status, safe := acoustid.FailureDiagnostic(err)
		attrs := failureAttrs()
		if responseCode := acoustid.ResponseCode(err); responseCode != 0 {
			attrs = append(attrs, "acoustid_error_code", responseCode)
		}
		return fail(code, safe, status, err, attrs...)
	}
	if !result.Available {
		return fail("configuration_unavailable", "The current AcoustID configuration is unavailable.", 0, nil)
	}
	provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
	started = time.Now()
	payload, err := json.Marshal(result)
	if err != nil {
		return fail("encode_failed", "The AcoustID result could not be encoded.", 0, err)
	}
	provideractivity.MarkStage(ctx, provideractivity.StageSavingResult)
	if err := service.cache.ApplyAcoustIDResponse(ctx, ticket, input.Revision, service.now().UTC(), payload, fence); err != nil {
		return fail("save_failed", "The AcoustID result could not be saved.", 0, err)
	}
	return operations.SucceedForProviderDelivery(ctx, operation, epoch, "provider_response_saved")
}
