package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

type CurrentFallbackProviderFailure struct {
	RequestID uuid.UUID
	Recording bool
}

func (failure CurrentFallbackProviderFailure) Error() string {
	return "a required current fallback provider request failed"
}

func appendCurrentFallbackPhase(ctx context.Context, tx bun.Tx, runID uuid.UUID, route currentFallbackCalculationRoute, next string, selection currentFallbackSelection, output any) error {
	in, err := json.Marshal(selection)
	if err != nil {
		return err
	}
	if output == nil {
		output = struct{}{}
	}
	out, err := json.Marshal(output)
	if err != nil {
		return err
	}
	res, err := tx.NewRaw(`UPDATE matching_acquisition SET current_phase=?,revision=revision+1
		WHERE run_id=? AND revision=? AND current_phase=?`, next, runID, route.Revision, route.Phase).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance current fallback cursor: %w", err)
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return errors.New("current fallback acquisition cursor changed")
	}
	if _, err := tx.NewRaw(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,?,?,?::jsonb,?::jsonb,'[]'::jsonb)`, runID, route.Revision+1, next, string(in), string(out)).Exec(ctx); err != nil {
		return fmt.Errorf("append current fallback cursor: %w", err)
	}
	return nil
}

type currentFallbackGeneration struct {
	Committed int64 `bun:"committed_current_artist_order"`
	Owned     bool  `bun:"owned"`
}

func lockCurrentFallbackGeneration(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID) (currentFallbackGeneration, error) {
	var generation currentFallbackGeneration
	err := tx.NewRaw(`SELECT generation.committed_current_artist_order,
		COALESCE(generation.current_run_id=target.run_id AND generation.high_water=target.target_generation,false) AS owned
		FROM incoming_matching_generation generation JOIN matching_run_target target ON target.group_id=generation.group_id
		WHERE target.run_id=? AND target.group_id=? FOR UPDATE OF generation`, runID, groupID).Scan(ctx, &generation)
	return generation, err
}

func (repository *SetupManagerRepository) lockCurrentFallbackDeliveryOwner(ctx context.Context, tx bun.Tx, runID uuid.UUID, delivery CurrentFallbackCalculationDelivery, phase string) (*Operation, error) {
	kind := (MatchingEvaluationWakeArgs{}).Kind()
	if phase == MatchingAcquisitionCurrentFallbackCalculation {
		kind = (CurrentFallbackCalculationJobArgs{}).Kind()
	}
	op, run, err := repository.lockCurrentArtistRoute(ctx, tx, runID, delivery.JobID, kind, delivery.Claim.RiverAttempt, false, false)
	if err != nil || op == nil {
		return op, err
	}
	if op.Attempt != delivery.Attempt || !currentArtistClaimMatches(run, delivery.JobID, delivery.Claim) {
		return nil, nil
	}
	return op, nil
}

// AdvanceCurrentFallbackSearchForDelivery commits only a negative nonterminal
// stage disposition and the next typed provider request. It cannot publish a
// terminal result or advance the committed calculation order.
func (repository *SetupManagerRepository) AdvanceCurrentFallbackSearchForDelivery(ctx context.Context, client RiverInserter, runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery, start CurrentFallbackCalculationStart, child MatchingProviderRequest,
) (bool, error) {
	if client == nil || start.Order < 1 || start.Revision != delivery.Revision || start.Exhausted || start.NextStage == nil ||
		len(start.Stages) != 1 || child.Operation == nil {
		return false, errors.New("advance current fallback search: invalid nonterminal input")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (route.Revision != start.Revision || route.Phase != MatchingAcquisitionCurrentFallbackCalculation) {
			return nil
		}
		if err != nil {
			return err
		}
		live, inputErr := readCurrentFallbackCalculationForCommitTx(ctx, tx, runID, start)
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		op, err := repository.lockCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route.Phase)
		if op == nil || err != nil {
			return err
		}
		if !generation.Owned || generation.Committed >= start.Order {
			return ErrIncomingMatchConflict
		}
		if inputErr != nil {
			return inputErr
		}
		if !currentFallbackInputsEqual(start.CurrentFallbackCalculationInput, live) {
			return ErrCurrentFallbackCalculationInputsChanged
		}
		stage := live.Stages[0]
		index := stage.Index + 1
		source := live.Target.Projection.Source
		if live.NextStage == nil || *live.NextStage != *start.NextStage || !currentFallbackProviderMatches(child, source) {
			return errors.New("next current fallback request has mismatched source or stage")
		}
		if err := validateFallbackProviderInput(*live.NextStage, child.Operation); err != nil {
			return err
		}
		if err := repository.createCurrentFallbackDependency(ctx, tx, client, runID, child); err != nil {
			return err
		}
		if err := registerFallbackRequest(ctx, tx, runID, index, "search", source.ID, source.ConfigurationIdentity, child.Operation); err != nil {
			return err
		}
		if err := recordCurrentMatchingRecordingUse(ctx, tx, runID, source, currentMatchingRecordingUse{
			phase: MatchingAcquisitionCurrentFallbackWait, stageIndex: &stage.Index, ids: slices.Sorted(maps.Keys(stage.Target.RecordingIDs)),
		}); err != nil {
			return err
		}
		if err := appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackWait, currentFallbackSelection{StageIndex: &index}, nil); err != nil {
			return err
		}
		changed = true
		return parkCurrentFallbackDelivery(ctx, tx, client, op, delivery.JobID, time.Now().UTC())
	})
	return changed && err == nil, err
}

func currentFallbackProviderMatches(child MatchingProviderRequest, source ProviderSource) bool {
	op := child.Operation
	return op != nil && op.ID != uuid.Nil && op.State == "queued" && !op.ProviderExplicitRefresh &&
		op.ProviderSourceID != nil && *op.ProviderSourceID == source.ID && op.ProviderID != nil && *op.ProviderID == source.ProviderID &&
		op.ProviderEndpoint == source.Endpoint && op.ProviderConfigurationIdentity != nil &&
		*op.ProviderConfigurationIdentity == source.ConfigurationIdentity && op.ProviderCacheKey != nil &&
		validateFallbackSearchRiverArgs(child.Args, op.ID) == nil
}

func (repository *SetupManagerRepository) createCurrentFallbackDependency(ctx context.Context, tx bun.Tx, client RiverInserter, runID uuid.UUID, child MatchingProviderRequest) error {
	if err := repository.createOperationAndEnqueueTx(ctx, tx, child.Operation, client, child.Args, nil); err != nil {
		return err
	}
	_, err := tx.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
		runID, child.Operation.ID, *child.Operation.ProviderCacheKey).Exec(ctx)
	return err
}

func parkCurrentFallbackDelivery(ctx context.Context, tx bun.Tx, client RiverInserter, op *Operation, jobID int64, now time.Time) error {
	// Provider settlements may expedite this bounded recheck. The scheduled
	// wake also covers a missed settlement or an independent card writer.
	opts := &river.InsertOpts{Queue: MatchingLocalQueue, ScheduledAt: now.Add(5 * time.Second)}
	return replaceCurrentArtistDelivery(ctx, tx, client, op, jobID, MatchingEvaluationWakeArgs{OperationID: op.ID}, opts,
		"waiting_provider", "waiting_provider", now)
}

// WaitForCurrentFallbackInputs arms exactly the missing lookup keys once and
// parks the delivery. Status is consulted only to settle an already-missing
// prerequisite, never to prove presence of an accepted fact/card.
func (repository *SetupManagerRepository) WaitForCurrentFallbackInputs(ctx context.Context, client RiverInserter, runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery, observed CurrentFallbackCalculationStart, missing CurrentFallbackInputMissing, children []MatchingProviderRequest,
) (bool, error) {
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && route.Revision != delivery.Revision {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := readCurrentMatchingCalculationTargetTx(ctx, tx, route.GroupID)
		if err != nil {
			return err
		}
		if observed.Target.GroupID != uuid.Nil && target.Witness.TargetSHA256 != observed.Target.Witness.TargetSHA256 {
			return ErrCurrentFallbackCalculationInputsChanged
		}
		source, err := readCurrentArtistSource(ctx, tx, true)
		if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
			return ErrCurrentFallbackScopeChanged
		}
		if err != nil {
			return err
		}
		var intent MatchingAcquisitionIntent
		var plan policy.TypedFallbackQueryPlan
		if json.Unmarshal(route.Intent, &intent) != nil || intent.FallbackProviderSource == nil || json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil {
			return errors.New("invalid current fallback wait intent")
		}
		if intent.FallbackProviderSource.ID != source.ID || intent.FallbackProviderSource.ConfigurationIdentity != source.ConfigurationIdentity ||
			intent.FallbackProviderSource.ProviderID != source.ProviderID || intent.FallbackProviderSource.Endpoint != source.Endpoint {
			return ErrCurrentFallbackScopeChanged
		}
		if err := validateCurrentFallbackPlan(ctx, tx, target, plan); err != nil {
			return err
		}
		selection, err := route.selection(plan)
		if err != nil {
			return err
		}
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		op, err := repository.lockCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route.Phase)
		if op == nil || err != nil {
			return err
		}
		if !generation.Owned || observed.Order > 0 && generation.Committed >= observed.Order {
			return ErrIncomingMatchConflict
		}
		if err := validateCurrentFallbackStillMissing(ctx, tx, runID, source, missing); err != nil {
			return err
		}
		now := time.Now().UTC()
		out, err := repository.admitCurrentFallbackLookups(ctx, tx, client, op, source, plan, missing, children)
		if err != nil {
			return err
		}
		if route.Phase != MatchingAcquisitionCurrentFallbackWait || len(out) != 0 {
			if err := appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackWait, selection,
				map[string]any{"stage_index": missing.StageIndex, "recording_lookups": out}); err != nil {
				return err
			}
		}
		changed = true
		return parkCurrentFallbackDelivery(ctx, tx, client, op, delivery.JobID, now)
	})
	return changed && err == nil, err
}

// Recheck the missing observation before using any child outcome. The caller
// holds the live scope's provider-source lock, shared with the scoring read
// and incompatible with card writers.
func validateCurrentFallbackStillMissing(ctx context.Context, tx bun.Tx, runID uuid.UUID, source ProviderSource, missing CurrentFallbackInputMissing) error {
	fact, err := readMatchingFallbackStageFact(ctx, tx, runID, missing.StageIndex)
	if err != nil {
		return err
	}
	if missing.Search {
		if fact == nil {
			return nil
		}
		return ErrCurrentFallbackCalculationInputsChanged
	}
	if fact == nil {
		return ErrCurrentFallbackCalculationInputsChanged
	}
	releases, absentReleases, err := readCurrentFallbackReleaseUniverse(ctx, tx, source, fact.Result.ReleaseIDs)
	if err != nil {
		return err
	}
	if len(missing.Releases) != 0 {
		if slices.Equal(missing.Releases, absentReleases) {
			return nil
		}
		return ErrCurrentFallbackCalculationInputsChanged
	}
	if len(absentReleases) != 0 {
		return ErrCurrentFallbackCalculationInputsChanged
	}
	factSHA256, err := digestCurrentArtistValues("melo:matching:fallback:stage-fact:v1", fact)
	if err != nil {
		return err
	}
	rankSHA256, err := currentFallbackRankInputsSHA256(releases)
	if err != nil {
		return err
	}
	if missing.factSHA256 != factSHA256 || missing.rankSHA256 != rankSHA256 {
		return ErrCurrentFallbackCalculationInputsChanged
	}
	selected := make([]MatchingRelease, 0, len(missing.shortlist))
	for _, release := range releases {
		if slices.Contains(missing.shortlist, release.ProviderKey) {
			selected = append(selected, release)
		}
	}
	required, err := MatchingRequiredRecordingIDs(selected)
	if err != nil {
		return err
	}
	if !slices.Equal(required, missing.required) {
		return ErrCurrentFallbackCalculationInputsChanged
	}
	_, absentRecordings, err := readCurrentMatchingRecordingCards(ctx, tx, source, required)
	if err != nil {
		return err
	}
	if !slices.Equal(missing.Recordings, absentRecordings) {
		return ErrCurrentFallbackCalculationInputsChanged
	}
	return nil
}

func (repository *SetupManagerRepository) admitCurrentFallbackLookups(ctx context.Context, tx bun.Tx, client RiverInserter, op *Operation,
	source ProviderSource, plan policy.TypedFallbackQueryPlan, missing CurrentFallbackInputMissing, children []MatchingProviderRequest,
) ([]MatchingRecordingLookup, error) {
	keys := make([]string, 0, len(children)+1)
	if missing.Search {
		if missing.StageIndex < 0 || missing.StageIndex >= len(plan.Stages) {
			return nil, errors.New("missing search is outside the current fallback plan")
		}
		next := plan.Stages[missing.StageIndex]
		_, prefix, _ := policy.ProviderKindForFallbackStage(next.Kind)
		keys = append(keys, fmt.Sprintf("%s:%d:%d:%s", prefix, next.Offset, next.Limit, next.Query))
	}
	var recordings []MatchingRecordingLookup
	for _, child := range children {
		if !currentFallbackProviderMatches(child, source) {
			return nil, errors.New("invalid current fallback lookup provider")
		}
		var input struct {
			MBID          string `json:"mbid"`
			SchemaVersion int    `json:"schema_version"`
		}
		request := child.Operation
		if json.Unmarshal(request.InputSnapshot, &input) != nil || !validCanonicalID(input.MBID) || input.SchemaVersion != 1 {
			return nil, errors.New("invalid current fallback lookup identity")
		}
		key := *request.ProviderCacheKey
		recording := request.Kind == "provider_recording_lookup" && key == "recording-lookup:"+input.MBID && slices.Contains(missing.Recordings, input.MBID)
		release := request.Kind == "provider_release_lookup" && key == "release-lookup:"+input.MBID && slices.Contains(missing.Releases, input.MBID)
		if !recording && !release {
			return nil, errors.New("unexpected current fallback lookup")
		}
		keys = append(keys, key)
		var exists bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_provider_dependency WHERE parent_run_id=? AND cache_key=?
		)`, op.ID, key).Scan(ctx, &exists); err != nil {
			return nil, err
		}
		if exists {
			continue
		}
		if err := repository.createCurrentFallbackDependency(ctx, tx, client, op.ID, child); err != nil {
			return nil, err
		}
		if recording {
			recordings = append(recordings, MatchingRecordingLookup{RecordingID: input.MBID, RequestID: request.ID})
		}
	}
	if len(keys) != 0 {
		var failed struct {
			ID        uuid.UUID
			Recording bool
		}
		err := tx.NewRaw(`SELECT child.id,child.kind='provider_recording_lookup' AS recording
			FROM matching_provider_dependency dependency JOIN operation child ON child.id=dependency.request_id
			WHERE dependency.parent_run_id=? AND dependency.cache_key IN (?) AND dependency.terminal_outcome='failed'
			ORDER BY (child.kind='provider_recording_lookup') DESC,child.id LIMIT 1`, op.ID, bun.List(keys)).Scan(ctx, &failed)
		if err == nil {
			return nil, CurrentFallbackProviderFailure{RequestID: failed.ID, Recording: failed.Recording}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if op.StartedAt != nil && time.Since(*op.StartedAt) > matchingRecordingHydrationTimeout {
			return nil, CurrentFallbackProviderFailure{Recording: len(missing.Recordings) > 0}
		}
	}
	return recordings, nil
}

// ReconsiderCurrentFallbackDelivery parks displaced inputs for a fresh read
// or retires a stale owner. A superseding commit or manual authority must
// never issue a refresh on behalf of the retired calculation.
func (repository *SetupManagerRepository) ReconsiderCurrentFallbackDelivery(ctx context.Context, client RiverInserter, runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery, order int64, cause error,
) (bool, error) {
	var missing CurrentFallbackInputMissing
	recheck := errors.Is(cause, ErrCurrentFallbackCalculationInputsChanged) || errors.Is(cause, ErrMatchingTargetNeedsRefresh) || errors.As(cause, &missing)
	scopeChanged := errors.Is(cause, ErrCurrentFallbackScopeChanged)
	if !recheck && !scopeChanged && !errors.Is(cause, ErrIncomingMatchConflict) {
		return false, cause
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingRunSources(ctx, tx, runID); err != nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && route.Revision != delivery.Revision {
			return nil
		}
		if err != nil {
			return err
		}
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, route.GroupID)
		if err != nil {
			return err
		}
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		op, err := repository.lockCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route.Phase)
		if op == nil || err != nil {
			return err
		}
		changed = true
		owns := authority.Mode == "automatic" && generation.Owned && (order < 1 || order > generation.Committed)
		if owns && recheck && !scopeChanged {
			if op.StartedAt != nil && time.Since(*op.StartedAt) > matchingRecordingHydrationTimeout {
				return failLiveCurrentMatchingDelivery(ctx, tx, op, delivery.JobID,
					"Matching inputs did not stabilize; retry matching or review the incoming group.",
					deliverydiagnostic.Facts{Reason: "retry_window_expired", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs})
			}
			var selection currentFallbackSelection
			if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
				return err
			}
			if route.Phase != MatchingAcquisitionCurrentFallbackWait {
				if err := appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackWait, selection, nil); err != nil {
					return err
				}
			}
			return parkCurrentFallbackDelivery(ctx, tx, client, op, delivery.JobID, time.Now().UTC())
		}
		if owns && scopeChanged {
			if err := followUpObsoleteMatchingDelivery(ctx, tx, runID); err != nil {
				return err
			}
		}
		return settleMatchingEvaluationDelivery(ctx, tx, op, delivery.JobID, delivery.Claim.ExecutionEpoch, "stale")
	})
	return changed && err == nil, err
}

func (repository *SetupManagerRepository) recoverCurrentFallbackDelivery(ctx context.Context, client RiverInserter, candidate matchingRuntimeRecoveryCandidate) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		jobID := *candidate.CurrentJob
		kind := (MatchingEvaluationWakeArgs{}).Kind()
		if candidate.Phase == MatchingAcquisitionCurrentFallbackCalculation {
			kind = (CurrentFallbackCalculationJobArgs{}).Kind()
		}
		op, _, err := repository.lockCurrentArtistRoute(ctx, tx, candidate.RunID, jobID, kind, 0, true, false)
		if err != nil || op == nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, candidate.RunID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (route.Revision != candidate.Revision || route.Phase != candidate.Phase || op.Attempt != candidate.Attempt) {
			return nil
		}
		if err != nil {
			return err
		}
		var state string
		if err := tx.NewRaw(`SELECT COALESCE((SELECT state::text FROM river_job WHERE id=?),'missing')`, jobID).Scan(ctx, &state); err != nil {
			return err
		}
		if state != "missing" {
			return failCurrentArtistDelivery(ctx, tx, op, jobID, "Automatic MusicBrainz matching did not complete; retry matching or review the incoming group.")
		}
		var selection currentFallbackSelection
		if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
			return err
		}
		if route.Phase == MatchingAcquisitionCurrentFallbackCalculation {
			if err := appendCurrentFallbackPhase(ctx, tx, candidate.RunID, route, MatchingAcquisitionCurrentFallbackWait, selection, nil); err != nil {
				return err
			}
		}
		return parkCurrentFallbackDelivery(ctx, tx, client, op, jobID, time.Now().UTC())
	})
}

func retryCurrentFallbackDelivery(ctx context.Context, tx bun.Tx, client RiverInserter, op *Operation, route currentFallbackCalculationRoute) error {
	if err := preserveScanPipelineOperationEnd(ctx, tx, op); err != nil {
		return err
	}
	op.Attempt++
	op.SafeError, op.StartedAt, op.FinishedAt = nil, nil, nil
	op.BytesCompleted, op.BytesTotal = 0, nil
	now := time.Now().UTC()
	if route.Phase == MatchingAcquisitionCurrentFallbackCalculation {
		return enqueueCurrentArtistDelivery(ctx, tx, client, op, CurrentFallbackCalculationJobArgs{OperationID: op.ID}, nil,
			"queued", MatchingAcquisitionCurrentFallbackCalculation, now)
	}
	// Failed prerequisites are immutable history in this run. A retry from
	// acquisition requests a fresh logical run rather than reusing a failure.
	return enqueueCurrentArtistDelivery(ctx, tx, client, op, MatchingEvaluationWakeArgs{OperationID: op.ID}, nil,
		"queued", currentFallbackRetryFreshStage, now)
}

func validateFallbackSearchRiverArgs(args river.JobArgs, operationID uuid.UUID) error {
	if args == nil || args.Kind() != "provider_fetch_v1" || operationID == uuid.Nil {
		return fmt.Errorf("provider fetch arguments and operation identity are required")
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("encode arguments: %w", err)
	}
	var decoded struct {
		OperationID uuid.UUID `json:"operation_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("decode ID-only arguments: %w", err)
	}
	if decoded.OperationID != operationID {
		return fmt.Errorf("arguments operation ID differs from prepared operation")
	}
	return nil
}
