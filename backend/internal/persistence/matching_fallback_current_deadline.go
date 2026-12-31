package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// Only scalar observations cross the commit boundary. A failed read does not
// imply any particular missing input.
type fallbackObservation struct {
	decision string
	fields   []slog.Attr
}

func (o *fallbackObservation) observeMissing(missing CurrentFallbackInputMissing) {
	kind, searches := "", 0
	switch {
	case missing.Search:
		kind, searches = "search", 1
	case len(missing.Releases) > 0:
		kind = "release"
	case len(missing.Recordings) > 0:
		kind = "recording"
	default:
		return
	}
	o.fields = append(o.fields, slog.Int("missing_stage", missing.StageIndex), slog.String("missing_kind", kind),
		slog.Int("missing_search_count", searches), slog.Int("missing_release_count", len(missing.Releases)),
		slog.Int("missing_recording_count", len(missing.Recordings)))
}

func (o *fallbackObservation) decide(op Operation, decision string) {
	o.decision = decision
	if op.StartedAt != nil {
		remaining := time.Until(op.StartedAt.Add(matchingRecordingHydrationTimeout))
		o.fields = append(o.fields, slog.Int64("cutoff_remaining_ms", remaining.Milliseconds()))
	}
}

func (o *fallbackObservation) transition(op Operation, next currentArtistTransition) {
	switch next.state {
	case "waiting_provider":
		o.decide(op, "park")
	case "failed":
		switch next.facts.Reason {
		case "retry_window_expired":
			o.decide(op, "expired")
		case "provider_unavailable":
			o.decide(op, "outage")
		}
	case "queued":
		o.decide(op, "ready")
	case "succeeded":
		o.decide(op, "superseded")
	}
}

func (o fallbackObservation) log(ctx context.Context) {
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok || o.decision == "" {
		return
	}
	slog.LogAttrs(ctx, slog.LevelInfo, "matching fallback decision", append(o.fields,
		slog.String("diagnostic_ref", stamp.Reference()), slog.String("decision", o.decision))...)
}

func fallbackWindowClosed(op Operation) bool {
	return op.StartedAt != nil && time.Since(*op.StartedAt) >= matchingRecordingHydrationTimeout
}

// FinishCurrentFallbackWake never admits provider work. Settlement increments
// the run's wake generation even if its own wake races an active claim. Repeat
// the observation on that CAS miss, rolling back the whole proposed transition.
func (repository *SetupManagerRepository) FinishCurrentFallbackWake(ctx context.Context, client RiverInserter, runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery, rank CurrentFallbackRanker,
) (bool, error) {
	for {
		var observation fallbackObservation
		changed := false
		err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (route.Phase != MatchingAcquisitionCurrentFallbackWait || route.Revision != delivery.Revision) {
				return nil
			}
			if err != nil {
				return err
			}
			owner, err := observeCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route)
			if err != nil || owner == nil {
				return err
			}
			if !fallbackWindowClosed(owner.operation) {
				return errors.New("current fallback acquisition window is still open")
			}
			owner.retryWake = true
			next, err := expiredFallbackTransition(ctx, tx, owner, route, rank, delivery.RecheckKey, &observation)
			if err != nil {
				return err
			}
			observation.transition(owner.operation, next)
			err = owner.transition(ctx, tx, client, next, time.Now().UTC())
			changed = err == nil
			return err
		})
		if errors.Is(err, errArtistWakeAdvanced) && ctx.Err() == nil {
			continue
		}
		if errors.Is(err, errMatchingClaimLost) {
			return false, nil
		}
		if changed && err == nil {
			observation.log(ctx)
		}
		return changed && err == nil, err
	}
}

func expiredFallbackTransition(ctx context.Context, tx bun.Tx, owner *currentArtistRoute, route currentFallbackCalculationRoute,
	rank CurrentFallbackRanker, recheck FallbackScoreKey, observation *fallbackObservation,
) (currentArtistTransition, error) {
	runID := owner.operation.ID
	// If a timer expires during the read, schedule the already-due wake.
	// Only a snapshot begun at or after the cutoff can prove a timeout.
	observedAt := time.Now().UTC()
	live, inputErr := readCurrentFallbackCalculationInputTx(ctx, tx, runID, route, currentFallbackRanker(rank))
	var missing CurrentFallbackInputMissing
	var failure CurrentFallbackProviderFailure
	if inputErr != nil && !errors.As(inputErr, &missing) && !errors.As(inputErr, &failure) {
		return currentArtistTransition{}, inputErr
	}
	if errors.As(inputErr, &missing) {
		observation.observeMissing(missing)
	}
	generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
	if err != nil {
		return currentArtistTransition{}, err
	}
	if !generation.Owned || generation.Superseded || generation.PendingUnbound || route.obsoleteDecision(generation) {
		return currentArtistTransition{state: "succeeded"}, nil
	}
	if inputErr == nil && live.Exhausted {
		cutoff := owner.operation.StartedAt.Add(matchingRecordingHydrationTimeout)
		if err := validateFallbackReadyAtDeadline(ctx, tx, runID, cutoff, live); err != nil {
			if errors.As(err, &failure) {
				// Ready now, but timely availability was not established.
				observation.fields = append(observation.fields, slog.String("expiry_basis", "ready_not_verified_by_cutoff"))
				return expiredFallbackFailure(failure.Recording), nil
			}
			return currentArtistTransition{}, err
		}
		return currentFallbackScoringTransition(ctx, runID, route, live, recheck)
	}
	if errors.As(inputErr, &missing) {
		deadline, err := pendingFallbackDeadline(ctx, tx, owner.operation, route, live.Target.Projection.Source, missing)
		if err != nil {
			return currentArtistTransition{}, err
		}
		if !deadline.IsZero() {
			observation.fields = append(observation.fields, slog.Int64("lookup_remaining_ms", deadline.Sub(observedAt).Milliseconds()))
		}
		if observedAt.Before(deadline) {
			return parkCurrentFallbackUntil(runID, deadline), nil
		}
	}
	// The parent exhausted its own budget. Do not attribute a late child
	// failure to it or issue a Local outage request.
	return expiredFallbackFailure(len(missing.Recordings) != 0 || failure.Recording), nil
}

func expiredFallbackFailure(recording bool) currentArtistTransition {
	message := "Required MusicBrainz data did not become available in time; retry matching or review the incoming group."
	if recording {
		message = "Required MusicBrainz recording cards did not become available in time; retry matching or review the incoming group."
	}
	return currentArtistTransition{
		state: "failed", failure: message,
		facts: deliverydiagnostic.Facts{Reason: "retry_window_expired", Role: deliverydiagnostic.RoleProviderResponse,
			RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextCheckInputs},
	}
}

// Only the parent's own direct dependencies can justify a longer wait.
// Creation precedes the first start and survives a paused delivery.
// Cards and receipts can commit before settlement. A failed dependency
// cannot authorize a late result, even if another consumer filled the gap.
const fallbackLookupsSQL = `WITH lookups AS (
		SELECT dep.parent_run_id,dep.cache_key,dep.terminal_outcome,child.id,child.kind,child.state,
			child.input_snapshot->>'mbid' AS mbid,child.created_at + ? * interval '1 second' AS deadline
		FROM matching_provider_dependency dep JOIN operation child ON child.id=dep.request_id
		WHERE dep.parent_run_id=? AND child.created_at<? AND child.attempt=1 AND child.river_job_id IS NOT NULL
			AND dep.terminal_outcome IS DISTINCT FROM 'failed' AND child.state<>'failed'
			AND child.provider_source_id=? AND child.provider_configuration_identity=?
			AND child.kind IN ('provider_release_lookup','provider_recording_lookup')
			AND NOT child.provider_explicit_refresh AND child.provider_cache_key=dep.cache_key
			AND child.input_snapshot=jsonb_build_object('schema_version',1,'mbid',child.input_snapshot->>'mbid')
			AND dep.cache_key=CASE child.kind WHEN 'provider_release_lookup' THEN 'release-lookup:'
				ELSE 'recording-lookup:' END || (child.input_snapshot->>'mbid')
	)`

// A direct release stage also needs its own registered fact. Search and
// artist-catalog jobs, unrelated card writers and new attempts cannot extend
// the wait. Every missing key must have one live request in this run.
func pendingFallbackDeadline(ctx context.Context, tx bun.Tx, parent Operation, route currentFallbackCalculationRoute,
	source ProviderSource, missing CurrentFallbackInputMissing,
) (time.Time, error) {
	entity, ids := "release", missing.Releases
	if missing.Search {
		var intent MatchingAcquisitionIntent
		var plan policy.TypedFallbackQueryPlan
		if json.Unmarshal(route.Intent, &intent) != nil || json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil ||
			missing.StageIndex < 0 || missing.StageIndex >= len(plan.Stages) {
			return time.Time{}, errors.New("invalid current fallback lookup stage")
		}
		stage := plan.Stages[missing.StageIndex]
		if stage.Kind != "release_id" {
			return time.Time{}, nil
		}
		ids = []string{stage.Query}
	} else if len(missing.Recordings) != 0 {
		entity, ids = "recording", missing.Recordings
	}
	if len(ids) == 0 {
		return time.Time{}, nil
	}
	var deadline time.Time
	err := tx.NewRaw(fallbackLookupsSQL+`
		SELECT min(l.deadline) FROM lookups l
		WHERE l.terminal_outcome IS NULL AND l.state IN ('queued','running')
			AND l.kind=? AND l.mbid IN (?)
			AND (NOT ? OR EXISTS (SELECT 1 FROM matching_fallback_request_registration reg
				WHERE reg.run_id=l.parent_run_id AND reg.request_id=l.id AND reg.stage_index=?
					AND reg.role='search' AND reg.cache_key=l.cache_key AND reg.kind=l.kind))
		HAVING count(*)=? AND count(DISTINCT l.cache_key)=?`,
		int(MusicBrainzLookupRetryWindow.Seconds()), parent.ID, parent.StartedAt.Add(matchingRecordingHydrationTimeout),
		source.ID, source.ConfigurationIdentity, "provider_"+entity+"_lookup", bun.List(ids),
		missing.Search, missing.StageIndex, len(ids), len(ids)).Scan(ctx, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return deadline, nil
}

// A delayed wake may find the entire snapshot ready. A canonical card already
// present at cutoff needs no child. Use the content change, not the last TTL
// check. A later version needs a matching pre-cutoff dependency, but its writer
// may be another consumer (including a recording browse).
func validateFallbackReadyAtDeadline(ctx context.Context, tx bun.Tx, runID uuid.UUID, cutoff time.Time, live CurrentFallbackCalculationInput) error {
	var releases, recordings []string
	var stages []int
	for _, stage := range live.Stages {
		if stage.Fact.Artist == nil {
			stages = append(stages, stage.Index)
		}
		releases = append(releases, stage.Witness.RankedReleaseIDs...)
		for id := range stage.Target.RecordingIDs {
			recordings = append(recordings, id)
		}
	}
	if len(stages) == 0 && len(releases) == 0 && len(recordings) == 0 {
		return nil
	}
	source := live.Target.Projection.Source
	var valid bool
	err := tx.NewRaw(fallbackLookupsSQL+`, required(entity_kind,provider_key) AS (
		SELECT 'release',unnest(?::text[]) UNION SELECT 'recording',unnest(?::text[])
	)
	SELECT NOT EXISTS (
		SELECT 1 FROM required r
		LEFT JOIN provider_source_entity e ON e.provider_source_id=? AND e.entity_kind=r.entity_kind AND e.provider_key=r.provider_key
		LEFT JOIN provider_source_entity_change c ON c.provider_source_id=e.provider_source_id
			AND c.entity_kind=e.entity_kind AND c.provider_key=e.provider_key AND c.content_revision=e.content_revision
		WHERE c.changed_at IS NULL OR (c.changed_at>? AND NOT EXISTS (
			SELECT 1 FROM lookups l WHERE l.cache_key=r.entity_kind || '-lookup:' || r.provider_key AND c.changed_at<=l.deadline))
	) AND NOT EXISTS (
		SELECT 1 FROM unnest(?::int[]) AS stage(idx) WHERE NOT EXISTS (
			SELECT 1 FROM matching_fallback_search_receipt receipt
			WHERE receipt.run_id=? AND receipt.stage_index=stage.idx AND (receipt.accepted_at<=? OR EXISTS (
				SELECT 1 FROM lookups l WHERE l.id=receipt.request_id AND l.cache_key=receipt.cache_key
					AND receipt.accepted_at<=l.deadline)))
	)`, int(MusicBrainzLookupRetryWindow.Seconds()), runID, cutoff, source.ID, source.ConfigurationIdentity,
		pgdialect.Array(releases), pgdialect.Array(recordings), source.ID, cutoff, pgdialect.Array(stages), runID, cutoff).Scan(ctx, &valid)
	if err != nil {
		return err
	}
	if !valid {
		return CurrentFallbackProviderFailure{RetryWindowExpired: true}
	}
	return nil
}
