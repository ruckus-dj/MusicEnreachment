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
	RequestID          uuid.UUID
	Recording          bool
	RetryWindowExpired bool
	ProbeReleases      []string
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
	if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "advance current fallback cursor",
		`UPDATE matching_acquisition SET current_phase=?,revision=revision+1
		WHERE run_id=? AND current_phase=? AND revision=?`, next, runID, route.Phase, route.Revision); err != nil {
		return err
	}
	if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,?,?,?::jsonb,?::jsonb,'[]'::jsonb)`, runID, route.Revision+1, next, string(in), string(out)).Exec(ctx); err != nil {
		return fmt.Errorf("append current fallback cursor: %w", err)
	}
	return nil
}

// An event-driven run can start with an unbound request already pending.
// It may acquire inputs within budget, but cannot extend its wait or publish over it.
type currentFallbackGeneration struct {
	Committed      int64 `bun:"committed_current_artist_order"`
	Owned          bool  `bun:"owned"`
	Superseded     bool  `bun:"superseded"`
	PendingUnbound bool  `bun:"pending_unbound"`
	CurrentRequest bool  `bun:"current_request"`
}

func lockCurrentFallbackGeneration(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID) (currentFallbackGeneration, error) {
	var generation currentFallbackGeneration
	err := tx.NewRaw(`SELECT generation.committed_current_artist_order,
		COALESCE(generation.requested_generation=target.reconciliation_generation,false) AS current_request,
		(target.reconciliation_generation IS NULL AND generation.requested_generation>generation.reconciled_generation) AS pending_unbound,
		(COALESCE(generation.requested_generation<>target.reconciliation_generation,false)
			OR target.authority_revision<>COALESCE(authority.revision,0)) AS superseded,
		COALESCE(generation.current_run_id=target.run_id AND generation.high_water=target.target_generation,false) AS owned
		FROM incoming_matching_generation generation JOIN matching_run_target target ON target.group_id=generation.group_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=target.group_id
		WHERE target.run_id=? AND target.group_id=? FOR UPDATE OF generation`, runID, groupID).Scan(ctx, &generation)
	return generation, err
}

// AdvanceCurrentFallbackSearchForDelivery completes a nonterminal stage and
// admits the next typed provider request. It cannot publish a terminal result
// or advance the committed calculation order.
func (repository *SetupManagerRepository) AdvanceCurrentFallbackSearchForDelivery(ctx context.Context, client RiverInserter, runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery, start CurrentFallbackCalculationStart, child MatchingProviderRequest,
) (bool, error) {
	if client == nil || start.Order < 1 || start.Revision != delivery.Revision || start.Exhausted || start.NextStage == nil ||
		len(start.Stages) != 1 || (child.Operation == nil) != (start.NextStage.Kind == policy.ArtistCatalogStage) {
		return false, errors.New("advance current fallback search: invalid nonterminal input")
	}
	var observation fallbackObservation
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		owner, err := observeCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route)
		if err != nil || owner == nil {
			return err
		}
		live, inputErr := readCurrentFallbackCalculationForCommitTx(ctx, tx, runID, start)
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		if !generation.Owned || generation.Superseded || generation.Committed >= start.Order {
			return ErrIncomingMatchConflict
		}
		if inputErr != nil {
			return inputErr
		}
		if !currentFallbackInputsEqual(start.CurrentFallbackCalculationInput, live) {
			return ErrCurrentFallbackCalculationInputsChanged
		}
		if fallbackWindowClosed(owner.operation) {
			return CurrentFallbackProviderFailure{RetryWindowExpired: true}
		}
		stage := live.Stages[0]
		index := stage.Index + 1
		source := live.Target.Projection.Source
		if live.NextStage == nil || *live.NextStage != *start.NextStage {
			return errors.New("next current fallback request has mismatched source or stage")
		}
		selection := currentFallbackSelection{StageIndex: &index}
		if live.NextStage.Kind == policy.ArtistCatalogStage {
			opts, err := scheduledMusicBrainzOpts(ctx, tx, runID, MusicBrainzFetchOpts(source.Endpoint, &river.InsertOpts{MaxAttempts: 3}))
			if err != nil {
				return err
			}
			inserted, err := client.InsertTx(ctx, tx.Tx, FallbackArtistCatalogArgs{RunID: runID}, opts)
			if err != nil {
				return err
			}
			if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 {
				return errors.New("missing artist catalog delivery")
			}
			selection.ArtistJobID = inserted.Job.ID
			selection.ArtistOperationAttempt = delivery.Attempt
			selection.ArtistTarget = live.Target.Witness.TargetSHA256
		} else {
			if !currentFallbackProviderMatches(child, source) {
				return errors.New("next current fallback request has mismatched source")
			}
			if err := validateFallbackProviderInput(*live.NextStage, child.Operation); err != nil {
				return err
			}
			opts, err := scheduledMusicBrainzOpts(ctx, tx, runID, nil)
			if err != nil {
				return err
			}
			if err := repository.createCurrentFallbackDependency(ctx, tx, client, runID, child, opts); err != nil {
				return err
			}
			if err := registerFallbackRequest(ctx, tx, runID, index, "search", source.ID, source.ConfigurationIdentity, child.Operation); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		next := parkCurrentFallbackDelivery(runID, now)
		next.advanceCursor = func(ctx context.Context, tx bun.Tx) error {
			// Match provider settlement order: the run CAS precedes dependency writes.
			if err := recordCurrentMatchingRecordingUse(ctx, tx, runID, source, currentMatchingRecordingUse{
				phase: MatchingAcquisitionCurrentFallbackWait, stageIndex: &stage.Index, ids: slices.Sorted(maps.Keys(stage.Target.RecordingIDs)),
			}); err != nil {
				return err
			}
			return appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackWait,
				selection, nil)
		}
		// created_at uses transaction time. Roll back even a fully registered
		// admission if waiting on locks carried it across the parent cutoff.
		observation.transition(owner.operation, next)
		err = owner.transition(ctx, tx, client, next, now)
		if err == nil && fallbackWindowClosed(owner.operation) {
			return CurrentFallbackProviderFailure{RetryWindowExpired: true}
		}
		changed = err == nil
		return err
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	if changed && err == nil {
		observation.log(ctx)
	}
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

func (repository *SetupManagerRepository) createCurrentFallbackDependency(ctx context.Context, tx bun.Tx, client RiverInserter, runID uuid.UUID, child MatchingProviderRequest, opts *river.InsertOpts) error {
	if err := repository.createOperationAndEnqueueTx(ctx, tx, child.Operation, client, child.Args, opts); err != nil {
		return err
	}
	_, err := artistSearchWrite(tx, artistSearchDependencyMutation, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
		runID, child.Operation.ID, *child.Operation.ProviderCacheKey).Exec(ctx)
	return err
}

// Keep the exact operation_id payload used by the delivery fences. This tag
// is local scheduling metadata, never evidence of ownership or readiness.
func currentFallbackWakeOpts() *river.InsertOpts {
	return &river.InsertOpts{Queue: MatchingLocalQueue, Tags: []string{MatchingAcquisitionCurrentFallbackWait}}
}

func parkCurrentFallbackDelivery(runID uuid.UUID, now time.Time) currentArtistTransition {
	return parkCurrentFallbackUntil(runID, now.Add(5*time.Second))
}

func parkCurrentFallbackUntil(runID uuid.UUID, deadline time.Time) currentArtistTransition {
	opts := currentFallbackWakeOpts()
	opts.ScheduledAt = deadline
	// Provider settlements may expedite this bounded recheck. The scheduled
	// wake also covers a missed settlement or an independent card writer.
	return currentArtistTransition{
		state: "waiting_provider", stage: "waiting_provider", job: MatchingEvaluationWakeArgs{OperationID: runID},
		opts: opts,
	}
}

// WaitForCurrentFallbackInputs arms exactly the missing lookup keys once and
// parks the delivery. Status is consulted only to settle an already-missing
// prerequisite, never to prove presence of an accepted fact/card.
func (repository *SetupManagerRepository) WaitForCurrentFallbackInputs(ctx context.Context, client RiverInserter, runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery, observed CurrentFallbackCalculationStart, missing CurrentFallbackInputMissing, children []MatchingProviderRequest,
) (bool, error) {
	var observation fallbackObservation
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
		owner, err := observeCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route)
		if err != nil || owner == nil {
			return err
		}
		target, err := readCurrentMatchingCalculationTargetTx(ctx, tx, runID, route.GroupID)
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
		if err := (currentSearchScope{plan: &plan}).validate(target.Captures); err != nil {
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
		if !generation.Owned || generation.Superseded || route.obsoleteDecision(generation) || observed.Order > 0 && generation.Committed >= observed.Order {
			return ErrIncomingMatchConflict
		}
		if fallbackWindowClosed(owner.operation) {
			return CurrentFallbackProviderFailure{Recording: len(missing.Recordings) > 0, RetryWindowExpired: true}
		}
		if missing.ReplayProbe {
			// A consumed registration still owns the one-shot probe. A bare
			// reservation cannot justify recovery. The MB executor checks the
			// exact obligation, fingerprint and tickets before acceptance.
			if route.Phase != MatchingAcquisitionCurrentFallbackWait || owner.jobQueue != MatchingLocalQueue ||
				len(children) != 0 || owner.operation.StartedAt == nil {
				return ErrCurrentFallbackScopeChanged
			}
			var saved bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM matching_delivery d
				JOIN provider_musicbrainz_delivery j ON j.job_id=d.river_job_id
				WHERE d.run_id=? AND d.operation_attempt=? AND d.recording_probe_mbid IS NOT NULL
				AND NOT d.recording_probe_accepted AND j.state='complete' AND j.status=200)`,
				runID, delivery.Attempt).Scan(ctx, &saved); err != nil {
				return err
			}
			if !saved {
				return CurrentFallbackProviderFailure{Recording: true}
			}
		} else if err := validateCurrentFallbackStillMissing(ctx, tx, runID, source, target.ScoringCaptures, missing); err != nil {
			return err
		}
		observation.observeMissing(missing)
		if len(missing.Recordings) > 0 && owner.operation.StartedAt != nil && route.Phase == MatchingAcquisitionCurrentFallbackWait {
			changed, err = owner.failRequiredRecordingOutage(ctx, tx, client, route.GroupID, source.ID,
				missing.Recordings, &missing.StageIndex, owner.operation.StartedAt.Add(matchingRecordingHydrationTimeout))
			if changed && err == nil && fallbackWindowClosed(owner.operation) {
				return CurrentFallbackProviderFailure{Recording: true, RetryWindowExpired: true}
			}
			if changed || err != nil {
				if changed && err == nil {
					observation.decide(owner.operation, "outage")
				}
				return err
			}
		}
		if missing.Browse || missing.ReplayProbe {
			if owner.jobQueue != MatchingLocalQueue || !missing.ReplayProbe && len(missing.Recordings) < 2 || len(children) != 0 {
				return errors.New("invalid fallback recording browse transition")
			}
			startedAt := owner.operation.StartedAt
			if startedAt == nil || time.Since(*startedAt) >= matchingRecordingHydrationTimeout {
				return CurrentFallbackProviderFailure{Recording: true, RetryWindowExpired: startedAt != nil}
			}
			observation.decide(owner.operation, "queued")
			err = recordingBrowseTransition(ctx, tx, client, owner, source)
			if err == nil && fallbackWindowClosed(owner.operation) {
				return CurrentFallbackProviderFailure{Recording: true, RetryWindowExpired: true}
			}
			changed = err == nil
			return err
		}
		if missing.Search && selection.ArtistJobID != 0 && selection.StageIndex != nil && *selection.StageIndex == missing.StageIndex {
			if plan.Stages[missing.StageIndex].Kind != policy.ArtistCatalogStage || selection.ArtistTarget != target.Witness.TargetSHA256 ||
				selection.ArtistOperationAttempt != delivery.Attempt {
				return ErrCurrentFallbackScopeChanged
			}
			var job artistCatalogJob
			err := tx.NewRaw(`SELECT state,attempt,attempted_at,
				CASE WHEN NOT jsonb_exists(metadata,'cancel_attempted_at') THEN metadata->'artist_catalog_outage' END AS outage
				FROM river_job WHERE id=? AND kind=? AND queue=? AND args=jsonb_build_object('run_id',?::text) FOR UPDATE`,
				selection.ArtistJobID, (FallbackArtistCatalogArgs{}).Kind(), MusicBrainzFetchQueue, runID).Scan(ctx, &job)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if job.exhaustedOutage(delivery.Attempt) {
				// Transfer the exact failed execution to run-owned evidence before
				// River can prune the job. Consume the wake and request Local atomically.
				next := currentArtistTransition{
					state: "failed", failure: "MusicBrainz is temporarily unavailable. Artist catalog retrieval failed.",
					facts: deliverydiagnostic.Facts{Reason: "provider_unavailable", Role: deliverydiagnostic.RoleProviderResponse,
						RetryCondition: deliverydiagnostic.RetryProviderAvailable, NextStep: deliverydiagnostic.NextWait},
					advanceCursor: func(ctx context.Context, tx bun.Tx) error {
						return appendCurrentFallbackPhase(ctx, tx, runID, route, route.Phase, selection, map[string]any{
							"reason": "provider_unavailable", "artist_job_id": selection.ArtistJobID,
							"attempt": job.Attempt, "attempted_at": job.AttemptedAt, "sends": MusicBrainzLookupAttemptLimit,
							"operation_attempt": delivery.Attempt, "execution_epoch": delivery.Claim.ExecutionEpoch,
						})
					},
				}
				observation.transition(owner.operation, next)
				if err := owner.transition(ctx, tx, client, next, time.Now().UTC()); err != nil {
					return err
				}
				changed = true
				if generation.CurrentRequest {
					if err := requestMatchingOutageFallback(ctx, tx, runID, route.GroupID); err != nil {
						return err
					}
				}
				if fallbackWindowClosed(owner.operation) {
					return CurrentFallbackProviderFailure{RetryWindowExpired: true}
				}
				return nil
			}
			switch job.State {
			case "available", "scheduled", "running", "retryable", "pending":
			default:
				return CurrentFallbackProviderFailure{}
			}
		}
		now := time.Now().UTC()
		out, err := repository.admitCurrentFallbackLookups(ctx, tx, client, &owner.operation, source, plan, missing, children)
		if err != nil {
			return err
		}
		next := parkCurrentFallbackDelivery(runID, now)
		if route.Phase != MatchingAcquisitionCurrentFallbackWait || len(out) != 0 {
			next.advanceCursor = func(ctx context.Context, tx bun.Tx) error {
				return appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackWait, selection,
					map[string]any{"stage_index": missing.StageIndex, "recording_lookups": out})
			}
		}
		observation.transition(owner.operation, next)
		err = owner.transition(ctx, tx, client, next, now)
		if err == nil && fallbackWindowClosed(owner.operation) {
			return CurrentFallbackProviderFailure{RetryWindowExpired: true}
		}
		changed = err == nil
		return err
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	if changed && err == nil {
		observation.log(ctx)
	}
	return changed && err == nil, err
}

// Recheck the missing observation before using any child outcome. The caller
// holds the live scope's provider-source lock, shared with the scoring read
// and incompatible with card writers.
func validateCurrentFallbackStillMissing(
	ctx context.Context,
	tx bun.Tx,
	runID uuid.UUID,
	source ProviderSource,
	captures []IncomingGroupingCapture,
	missing CurrentFallbackInputMissing,
) error {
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
	factSHA256, err := fact.Digest()
	if err != nil {
		return err
	}
	rankSHA256, err := currentFallbackRankInputsSHA256(captures, releases)
	if err != nil {
		return err
	}
	if missing.factSHA256 != factSHA256 || missing.rankSHA256 != rankSHA256 {
		return ErrCurrentFallbackCalculationInputsChanged
	}
	required, err := MatchingRequiredRecordingIDs(releases)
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
		if plan.Stages[missing.StageIndex].Kind == policy.ArtistCatalogStage {
			return nil, nil
		}
		keys = append(keys, fallbackStageCacheKey(plan.Stages[missing.StageIndex]))
	}
	var recordings []MatchingRecordingLookup
	opts, err := scheduledMusicBrainzOpts(ctx, tx, op.ID, nil)
	if err != nil {
		return nil, err
	}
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
		if fallbackWindowClosed(*op) {
			return nil, CurrentFallbackProviderFailure{Recording: recording, RetryWindowExpired: true}
		}
		if err := repository.createCurrentFallbackDependency(ctx, tx, client, op.ID, child, opts); err != nil {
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
		if fallbackWindowClosed(*op) {
			return nil, CurrentFallbackProviderFailure{Recording: len(missing.Recordings) > 0, RetryWindowExpired: true}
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
	blocked := errors.Is(cause, ErrAutomaticScoreBlocked) && validSHA256(delivery.BlockedKey) && delivery.Scored == nil && order > 0
	if blocked {
		if delivery.BlockedStart == nil || delivery.BlockedStart.Order != order || delivery.BlockedStart.Revision != delivery.Revision || delivery.RecheckKey == nil {
			return false, cause
		}
		if err := repository.recoverBlockedFallbackOwner(ctx, client, runID, delivery.BlockedKey); err != nil {
			return false, err
		}
	}
	recheck := errors.Is(cause, ErrCurrentFallbackCalculationInputsChanged) || errors.Is(cause, ErrMatchingTargetNeedsRefresh) || errors.As(cause, &missing)
	scopeChanged := errors.Is(cause, ErrCurrentFallbackScopeChanged)
	var provider CurrentFallbackProviderFailure
	expired := errors.As(cause, &provider) && provider.RetryWindowExpired
	if !blocked && !expired && !recheck && !scopeChanged && !errors.Is(cause, ErrIncomingMatchConflict) {
		return false, cause
	}
	var observation fallbackObservation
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
		owner, err := observeCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route)
		if err != nil || owner == nil {
			return err
		}
		// Follow dispatch lock order. A busy score key proves neither
		// completeness nor stability of the inputs we read before reserving.
		var live CurrentFallbackCalculationInput
		var inputErr error
		if blocked {
			live, inputErr = readCurrentFallbackCalculationForCommitTx(ctx, tx, runID, *delivery.BlockedStart)
		}
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, route.GroupID)
		if err != nil {
			return err
		}
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		next := currentArtistTransition{state: "succeeded"}
		if errors.As(cause, &missing) {
			observation.observeMissing(missing)
		}
		if err := owner.attachFallbackDecision(route, delivery, order); err != nil {
			return err
		}
		if owner.decision != nil {
			order = owner.decision.Order
		}
		owns := authority.Mode == "automatic" && generation.Owned && !generation.Superseded && (order < 1 || order > generation.Committed)
		if generation.PendingUnbound && fallbackWindowClosed(owner.operation) {
			owns = false
		}
		if owns && blocked {
			if route.Phase != MatchingAcquisitionCurrentFallbackCalculation || owner.decision != nil {
				return cause
			}
			wait, err := canWaitForFallbackReservation(ctx, tx, route, delivery.BlockedKey)
			if err != nil {
				return err
			}
			if !wait {
				return cause
			}
			switch {
			case inputErr == nil:
				if live.Exhausted && currentFallbackInputsEqual(delivery.BlockedStart.CurrentFallbackCalculationInput, live) {
					key, err := delivery.RecheckKey(ctx, live)
					if err != nil {
						return err
					}
					recheck = key != delivery.BlockedKey
				} else {
					recheck = true
				}
			case errors.Is(inputErr, ErrCurrentFallbackScopeChanged):
				scopeChanged = true
			case errors.Is(inputErr, ErrCurrentFallbackCalculationInputsChanged), errors.Is(inputErr, ErrMatchingTargetNeedsRefresh), errors.As(inputErr, &missing):
				recheck = true
			default:
				return inputErr
			}
		}
		switch {
		case owns && blocked && !recheck && !scopeChanged:
			// Collection already finished. Only the reservation failed, before
			// scoring. Keep the same cursor and re-read all inputs at claim.
			job := CurrentFallbackCalculationJobArgs{OperationID: runID}
			opts := job.InsertOpts()
			opts.ScheduledAt = now.Add(5 * time.Second)
			next = currentArtistTransition{state: "queued", stage: MatchingAcquisitionCurrentFallbackCalculation, job: job, opts: &opts}
		case owns && (expired || scopeChanged && !delivery.RetryFresh && fallbackWindowClosed(owner.operation)):
			next = expiredFallbackFailure(provider.Recording)
		case owns && recheck && !scopeChanged:
			var selection currentFallbackSelection
			if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
				return err
			}
			if fallbackWindowClosed(owner.operation) {
				next = currentArtistTransition{
					state: "failed", failure: "Matching inputs did not stabilize; retry matching or review the incoming group.",
					facts: deliverydiagnostic.Facts{Reason: "retry_window_expired", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs},
				}
				// No order was allocated if a card disappeared before scoring.
				// Re-enter the read-only wake once, even if settlement raced
				// this handoff. After scoring, a changed witness is terminal.
				if route.Phase != MatchingAcquisitionCurrentFallbackCalculation || order != 0 ||
					selection.FinalRecheck == delivery.Attempt || !errors.As(cause, &missing) || missing.Search {
					break
				}
				selection.FinalRecheck = delivery.Attempt
				next = parkCurrentFallbackUntil(runID, now)
			} else {
				next = parkCurrentFallbackDelivery(runID, now)
			}
			if route.Phase != MatchingAcquisitionCurrentFallbackWait {
				next.advanceCursor = func(ctx context.Context, tx bun.Tx) error {
					return appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackWait, selection, nil)
				}
			}
		case owns && scopeChanged:
			if err := followUpObsoleteMatchingDelivery(ctx, tx, runID); err != nil {
				return err
			}
		}
		observation.transition(owner.operation, next)
		err = owner.transition(ctx, tx, client, next, now)
		changed = err == nil
		return err
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	if changed && err == nil {
		observation.log(ctx)
	}
	return changed && err == nil, err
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
		// An explicit retry must revalidate readiness before admitting a scorer.
		var selection currentFallbackSelection
		if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
			return err
		}
		if err := appendCurrentFallbackPhase(ctx, tx, op.ID, route, MatchingAcquisitionCurrentFallbackWait, selection, nil); err != nil {
			return err
		}
		return enqueueCurrentArtistDelivery(ctx, tx, client, op, MatchingEvaluationWakeArgs{OperationID: op.ID}, currentFallbackWakeOpts(),
			"waiting_provider", "waiting_provider", now)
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
