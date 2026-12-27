//go:build integration

package persistence_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestExplicitMatchingRetryReopensMandatoryArtistSearchPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, tt := range []struct {
		name          string
		attemptTagged bool
	}{
		{name: "legacy receipt"},
		{name: "attempt-tagged receipt", attemptTagged: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertMatchingRetryRetainsMandatoryArtistReceipt(t, next(t), tt.attemptTagged)
		})
	}
}

func assertMatchingRetryRetainsMandatoryArtistReceipt(t *testing.T, run pendingAutomaticArtistDelivery, attemptTaggedReceipt bool) {
	t.Helper()
	if attemptTaggedReceipt {
		markScheduledArtistRun(t, run.automaticArtistReviewDelivery)
	}
	oldFence := failMandatoryArtistSearchForRetry(t, run, attemptTaggedReceipt)
	parentID := run.admission.OriginalRunID
	childID := run.operation.ID
	oldReceipt := readArtistSearchRetryReceipt(t, run, childID)
	before := readArtistSearchRetryState(t, run)
	if _, err := service.NewOperationsWithRiver(run.repository, run.client).Retry(run.ctx, childID); !errors.Is(err, persistence.ErrMandatoryArtistSearchParentRetry) {
		t.Fatalf("generic child service retry: %v", err)
	}
	if _, err := run.repository.RetryOperationAndEnqueue(run.ctx, childID, run.client,
		service.ProviderFetchOperationArgs{OperationID: childID}, nil); !errors.Is(err, persistence.ErrMandatoryArtistSearchParentRetry) {
		t.Fatalf("generic child repository retry: %v", err)
	}
	if got := readArtistSearchRetryState(t, run); got != before {
		t.Fatal("generic child retry modified the retained failure")
	}

	parent, err := retryFailedMandatoryArtistSearch(run)
	if err != nil {
		t.Fatal(err)
	}
	if parent.ID != parentID || parent.Attempt != 2 || parent.State != "queued" || parent.RiverJobID != nil {
		t.Fatalf("parent did not park for the new exact child: %+v", parent)
	}
	child, err := run.repository.GetOperation(run.ctx, childID)
	if err != nil {
		t.Fatal(err)
	}
	if child.ID != childID || child.Attempt != 2 || child.State != "queued" || child.RiverJobID == nil ||
		*child.RiverJobID == oldFence.RiverJobID || child.MandatoryArtistSearchAttempts != 0 ||
		child.MandatoryArtistSearchRetryAt != nil || child.MandatoryArtistSearchLastChargedEpoch != nil ||
		child.ProviderDeliveryClaimedAt != nil || !sameJSON(child.InputSnapshot, run.operation.InputSnapshot) {
		t.Fatalf("retry did not replace only the child's application attempt: %+v", child)
	}
	var priority int
	if err := run.db.NewRaw(`SELECT priority FROM river_job WHERE id=?`, *child.RiverJobID).Scan(run.ctx, &priority); err != nil || (priority == 4) != attemptTaggedReceipt {
		t.Fatalf("same-run retry priority=%d scheduled=%v err=%v", priority, attemptTaggedReceipt, err)
	}
	assertMandatoryArtistRetryOwnership(t, run, childID, 0)
	if got := readArtistSearchRetryReceipt(t, run, childID); got != oldReceipt {
		t.Fatal("reopening the search changed its old receipt")
	}
	if owned, err := run.repository.IsMatchingRuntimeScannerOwnedOperation(run.ctx, parentID); err != nil || !owned {
		t.Fatalf("parked retry must survive interrupted-operation recovery: owned=%v err=%v", owned, err)
	}
	retried := readArtistSearchRetryState(t, run)
	if _, err := retryFailedMandatoryArtistSearch(run); err == nil {
		t.Fatal("duplicate parent retry was accepted")
	}
	if _, claimed, err := run.repository.ClaimProviderOperationDelivery(run.ctx, childID, 2, oldFence.RiverJobID); err != nil || claimed {
		t.Fatalf("stale River job claimed the new attempt: claimed=%v err=%v", claimed, err)
	}
	if changed, err := run.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
		run.ctx, childID, oldFence.Attempt, oldFence.RiverJobID, oldFence.ExecutionEpoch, run.client,
		func(_ *persistence.Operation) error { return errors.New("stale delivery ran") },
	); err != nil || changed {
		t.Fatalf("stale child delivery changed the reopened dependency: changed=%v err=%v", changed, err)
	}
	if got := readArtistSearchRetryState(t, run); got != retried {
		t.Fatal("duplicate retry or stale delivery modified current ownership")
	}

	run.exec(t, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *child.RiverJobID)
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(run.ctx, childID, child.Attempt, *child.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim exact new provider job: claimed=%v err=%v", claimed, err)
	}
	fence := persistence.ProviderDeliveryFence{
		OperationID: childID, Attempt: child.Attempt, RiverJobID: *child.RiverJobID, ExecutionEpoch: epoch,
	}
	if settled, err := run.cache.SettleAcceptedMandatoryArtistSearch(run.ctx, fence, run.client, "complete"); err != nil || settled {
		t.Fatalf("retry reused older receipt: settled=%v err=%v", settled, err)
	}
	assertMandatoryArtistSearchBudget(t, run, fence, 0, nil)
	if count, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, fence); err != nil || count != 1 {
		t.Fatalf("replacement's first charge: count=%d err=%v", count, err)
	}
	for range 2 {
		_, err := run.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
			run.ctx, childID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, run.client,
			func(operation *persistence.Operation) error {
				finished := time.Now().UTC()
				message := "The required artist search failed."
				operation.State, operation.Stage, operation.FinishedAt, operation.SafeError =
					"failed", "provider_fetch_failed", &finished, &message
				return nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	assertMandatoryArtistRetryOwnership(t, run, childID, 1)
	if got := readArtistSearchRetryReceipt(t, run, childID); got != oldReceipt {
		t.Fatal("subsequent failure changed the old receipt")
	}
	var wakeID int64
	if err := run.db.NewRaw(`SELECT delivery.river_job_id FROM matching_delivery delivery
		JOIN matching_run run ON run.id=delivery.run_id AND run.current_river_job_id=delivery.river_job_id
		JOIN operation parent ON parent.id=run.operation_id AND parent.river_job_id=delivery.river_job_id
		WHERE run.id=? AND delivery.operation_attempt=2 AND delivery.consumed_at IS NULL`,
		parentID).Scan(run.ctx, &wakeID); err != nil {
		t.Fatalf("find sole recoverable wake: %v", err)
	}
	run.exec(t, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, wakeID)
	if _, outcome, err := run.repository.ClaimMatchingDelivery(run.ctx, parentID, 2, wakeID, 1); err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim replacement parent wake: outcome=%v err=%v", outcome, err)
	}
}

func TestExplicitMatchingRetryRefusesChangedMandatoryArtistSearchAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	failMandatoryArtistSearchForRetry(t, run, false)
	failed := readArtistSearchRetryState(t, run)
	for _, tt := range []struct {
		name   string
		change func(*testing.T, pendingAutomaticArtistDelivery)
	}{
		{name: "configuration", change: func(t *testing.T, run pendingAutomaticArtistDelivery) {
			run.exec(t, `UPDATE app_setting SET setting_value='changed' WHERE setting_name='musicbrainz_config_identity'`)
			t.Cleanup(func() {
				run.exec(t, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`,
					*run.operation.ProviderConfigurationIdentity)
			})
		}},
		{name: "failed edge witness", change: func(t *testing.T, run pendingAutomaticArtistDelivery) {
			run.exec(t, `UPDATE matching_provider_dependency SET parent_failure_at=NULL WHERE parent_run_id=?`, run.admission.OriginalRunID)
			t.Cleanup(func() {
				run.exec(t, `UPDATE matching_provider_dependency d SET parent_failure_at=o.finished_at
					FROM operation o WHERE d.parent_run_id=o.id AND o.id=?`, run.admission.OriginalRunID)
			})
		}},
		{name: "frozen child input", change: func(t *testing.T, run pendingAutomaticArtistDelivery) {
			run.exec(t, `UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{query}','"Changed"'::jsonb) WHERE id=?`,
				run.operation.ID)
			t.Cleanup(func() {
				run.exec(t, `UPDATE operation SET input_snapshot=?::jsonb WHERE id=?`, string(run.operation.InputSnapshot), run.operation.ID)
			})
		}},
		{name: "requested generation", change: func(t *testing.T, run pendingAutomaticArtistDelivery) {
			run.exec(t, `UPDATE incoming_matching_generation SET requested_generation=requested_generation+1 WHERE group_id=?`, run.source.group.ID)
			t.Cleanup(func() {
				run.exec(t, `UPDATE incoming_matching_generation SET requested_generation=requested_generation-1 WHERE group_id=?`, run.source.group.ID)
			})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if readArtistSearchRetryState(t, run) != failed {
				t.Fatal("previous refusal changed the failed search")
			}
			tt.change(t, run)
			before := readArtistSearchRetryState(t, run)
			if _, err := retryFailedMandatoryArtistSearch(run); !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
				t.Fatalf("retry with changed authority: %v", err)
			}
			if got := readArtistSearchRetryState(t, run); got != before {
				t.Fatal("refused retry modified parent, child, edge, generation or jobs")
			}
		})
	}
	if _, err := retryFailedMandatoryArtistSearch(run); err != nil {
		t.Fatalf("restored authority must allow retry: %v", err)
	}
}

func TestExplicitMatchingRetryAcceptsFreshReceiptAndWakesParentPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, tt := range []struct {
		name          string
		attemptTagged bool
	}{
		{name: "replace legacy receipt"},
		{name: "replace attempt-tagged receipt", attemptTagged: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertMatchingRetryReplacesOlderReceipt(t, next(t), tt.attemptTagged)
		})
	}
}

func assertMatchingRetryReplacesOlderReceipt(t *testing.T, run pendingAutomaticArtistDelivery, attemptTaggedReceipt bool) {
	t.Helper()
	oldFence := failMandatoryArtistSearchForRetry(t, run, attemptTaggedReceipt)
	oldReceipt := readArtistSearchRetryReceipt(t, run, oldFence.OperationID)
	parent, err := retryFailedMandatoryArtistSearch(run)
	if err != nil {
		t.Fatal(err)
	}
	if got := readArtistSearchRetryReceipt(t, run, oldFence.OperationID); got != oldReceipt {
		t.Fatal("reopening the search changed its older receipt")
	}
	child, err := run.repository.GetOperation(run.ctx, oldFence.OperationID)
	if err != nil || child.RiverJobID == nil {
		t.Fatalf("read retry child: child=%+v err=%v", child, err)
	}
	jobID := *child.RiverJobID
	run.exec(t, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID)
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(run.ctx, child.ID, child.Attempt, jobID)
	if err != nil || !claimed {
		t.Fatalf("claim retry child: claimed=%v err=%v", claimed, err)
	}
	fence := persistence.ProviderDeliveryFence{
		OperationID: child.ID, Attempt: child.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch,
	}
	if changed, err := run.repository.TransitionProviderOperationForDelivery(
		run.ctx, child.ID, child.Attempt, jobID, epoch,
		func(operation *persistence.Operation) error {
			operation.State, operation.Stage = "running", "fetching"
			return nil
		},
	); err != nil || !changed {
		t.Fatalf("start retry child: changed=%v err=%v", changed, err)
	}
	if settled, err := run.cache.SettleAcceptedMandatoryArtistSearch(run.ctx, fence, run.client, "complete"); err != nil || settled {
		t.Fatalf("retry reused old receipt: settled=%v err=%v", settled, err)
	}
	if count, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, fence); err != nil || count != 1 {
		t.Fatalf("charge retry child: count=%d err=%v", count, err)
	}
	payload := []byte(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
	if err := run.cache.ApplySuccessfulDiscovery(run.ctx, persistence.ProviderSuccessfulResponse{
		Ticket: persistence.ProviderRefreshTicket{
			ProviderSourceID: *run.operation.ProviderSourceID, ProviderID: *run.operation.ProviderID,
			CacheKey: *run.operation.ProviderCacheKey, ConfigurationIdentity: *run.operation.ProviderConfigurationIdentity,
		},
		FetchedAt: time.Now().UTC(), Revision: "new-attempt", Payload: payload, Delivery: &fence,
	}); err != nil {
		t.Fatal(err)
	}
	if settled, err := run.cache.SettleAcceptedMandatoryArtistSearch(run.ctx, fence, run.client, "complete"); err != nil || !settled {
		t.Fatalf("settle retry receipt: settled=%v err=%v", settled, err)
	}
	receipt, err := run.repository.GetMatchingArtistResponse(run.ctx, parent.ID, child.ID)
	if err != nil || receipt == nil || receipt.Revision == nil || *receipt.Revision != "new-attempt" ||
		receipt.SearchDelivery == nil || receipt.SearchDelivery.OperationID != child.ID ||
		receipt.SearchDelivery.Attempt != child.Attempt {
		t.Fatalf("read retry receipt: receipt=%+v err=%v", receipt, err)
	}
	if got := readArtistSearchRetryReceipt(t, run, child.ID); got == oldReceipt {
		t.Fatal("fresh accepted search did not replace the old receipt")
	}
	var wakes int
	var recoverable bool
	if err := run.db.NewRaw(`SELECT count(*), bool_and(delivery.river_job_id=run.current_river_job_id
		AND delivery.river_job_id=parent.river_job_id) IS TRUE
		FROM matching_delivery delivery JOIN matching_run run ON run.id=delivery.run_id
		JOIN operation parent ON parent.id=run.operation_id
		WHERE delivery.run_id=? AND delivery.operation_attempt=? AND delivery.consumed_at IS NULL`,
		parent.ID, parent.Attempt).Scan(run.ctx, &wakes, &recoverable); err != nil || wakes != 1 || !recoverable {
		t.Fatalf("receipt did not produce exactly one recoverable parent wake: wakes=%d recoverable=%v err=%v", wakes, recoverable, err)
	}
}

func retryFailedMandatoryArtistSearch(run pendingAutomaticArtistDelivery) (*persistence.Operation, error) {
	parentID := run.admission.OriginalRunID
	return run.repository.RetryMatchingEvaluationOperationAndEnqueue(run.ctx, parentID, run.client,
		persistence.MatchingEvaluationWakeArgs{OperationID: parentID}, nil)
}

func failMandatoryArtistSearchForRetry(t *testing.T, run pendingAutomaticArtistDelivery, attemptTaggedReceipt bool) persistence.ProviderDeliveryFence {
	t.Helper()
	fence := run.fence
	for count := 1; count <= persistence.MandatoryArtistSearchMaxAttempts; count++ {
		if used, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, fence); err != nil || used != count {
			t.Fatalf("charge search dispatch %d: used=%d err=%v", count, used, err)
		}
		if count < persistence.MandatoryArtistSearchMaxAttempts {
			retryAt := time.Now().Add(-time.Minute)
			if released, err := run.cache.DeferMandatoryArtistSearch(run.ctx, fence, count, retryAt); err != nil || !released {
				t.Fatalf("defer search dispatch %d: released=%v err=%v", count, released, err)
			}
			fence = run.claim(t, fence.RiverJobID)
		}
	}
	run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, fence.OperationID)
	fence = run.claim(t, fence.RiverJobID)
	if used, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, fence); used != 0 || !errors.Is(err, persistence.ErrMandatoryArtistSearchExhausted) {
		t.Fatalf("fourth search dispatch: used=%d err=%v", used, err)
	}
	// A receipt may predate a terminal failure. Seed both historical shapes
	// with valid content so only attempt provenance prevents replay.
	run.exec(t, `UPDATE matching_provider_dependency SET accepted_artist_response=jsonb_build_object(
		'kind','provider_artist_search','cache_key',cache_key,'revision','old-attempt',
		'payload','{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}'::jsonb) ||
		CASE WHEN ? THEN jsonb_build_object('search_delivery',jsonb_build_object(
			'operation_id',request_id,'attempt',?::integer)) ELSE '{}'::jsonb END
		WHERE parent_run_id=? AND request_id=?`, attemptTaggedReceipt, fence.Attempt, run.admission.OriginalRunID, fence.OperationID)
	if changed, err := run.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
		run.ctx, fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, run.client,
		func(operation *persistence.Operation) error {
			finished := time.Now().UTC()
			message := "The required artist search failed."
			operation.State, operation.Stage, operation.FinishedAt, operation.SafeError =
				"failed", "provider_fetch_failed", &finished, &message
			return nil
		},
	); err != nil || !changed {
		t.Fatalf("settle exhausted search: changed=%v err=%v", changed, err)
	}
	run.exec(t, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, fence.RiverJobID)
	parentID := run.admission.OriginalRunID
	run.exec(t, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, run.jobID)
	claim, outcome, err := run.repository.ClaimMatchingDelivery(run.ctx, parentID, 1, run.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim parent failure: outcome=%v err=%v", outcome, err)
	}
	if changed, err := run.repository.FailMatchingDeliveryForProviderDependency(
		run.ctx, parentID, 1, run.jobID, claim, fence.OperationID, false,
	); err != nil || !changed {
		t.Fatalf("attribute exact dependency failure to parent: changed=%v err=%v", changed, err)
	}
	run.exec(t, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, run.jobID)
	return fence
}

func assertMandatoryArtistRetryOwnership(t *testing.T, run pendingAutomaticArtistDelivery, childID uuid.UUID, wakes int) {
	t.Helper()
	var matchingJobs, childJobs int
	var pending, cleared bool
	if err := run.db.NewRaw(`SELECT
		(SELECT count(*) FROM matching_delivery WHERE run_id=edge.parent_run_id AND operation_attempt=2),
		(SELECT count(*) FROM river_job WHERE kind='provider_fetch_v1' AND queue=?
			AND args=jsonb_build_object('operation_id',edge.request_id::text)),
		edge.terminal_outcome IS NULL AND edge.settled_at IS NULL,
		edge.parent_failure_at IS NULL
		FROM matching_provider_dependency edge WHERE edge.parent_run_id=? AND edge.request_id=?`,
		persistence.MusicBrainzFetchQueue, run.admission.OriginalRunID, childID).
		Scan(run.ctx, &matchingJobs, &childJobs, &pending, &cleared); err != nil {
		t.Fatal(err)
	}
	if matchingJobs != wakes || childJobs != 2 || pending != (wakes == 0) || !cleared {
		t.Fatalf("retry ownership: matching wakes=%d want %d, child jobs=%d pending=%v cleared=%v",
			matchingJobs, wakes, childJobs, pending, cleared)
	}
}

func readArtistSearchRetryReceipt(t *testing.T, run pendingAutomaticArtistDelivery, childID uuid.UUID) string {
	t.Helper()
	var receipt string
	if err := run.db.NewRaw(`SELECT accepted_artist_response::text FROM matching_provider_dependency
		WHERE parent_run_id=? AND request_id=?`, run.admission.OriginalRunID, childID).Scan(run.ctx, &receipt); err != nil {
		t.Fatalf("read retained receipt: %v", err)
	}
	if receipt == "" {
		t.Fatal("expected a retained receipt")
	}
	return receipt
}

func readArtistSearchRetryState(t *testing.T, run pendingAutomaticArtistDelivery) string {
	t.Helper()
	parentID, childID := run.admission.OriginalRunID, run.operation.ID
	var state string
	err := run.db.NewRaw(`SELECT jsonb_build_array(
		(SELECT jsonb_agg(to_jsonb(o) ORDER BY o.id) FROM operation o WHERE id IN (?,?)),
		(SELECT to_jsonb(r) FROM matching_run r WHERE id=?),
		(SELECT to_jsonb(e) FROM matching_provider_dependency e WHERE parent_run_id=? AND request_id=?),
		(SELECT to_jsonb(g) FROM incoming_matching_generation g WHERE group_id=?),
		(SELECT jsonb_agg(to_jsonb(j) ORDER BY j.id) FROM river_job j WHERE args->>'operation_id' IN (?,?))
	)::text`, parentID, childID, parentID, parentID, childID, run.source.group.ID, parentID.String(), childID.String()).
		Scan(run.ctx, &state)
	if err != nil {
		t.Fatal(err)
	}
	return state
}
