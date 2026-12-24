//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingDeliveryClaimAndFailureDoNotLockOtherSourcesPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	root := createInventoryRoot(t, f.ctx, persistence.NewSourceInventoryRepository(f.db), "/srv/unrelated-matching-root")
	if _, err := f.db.ExecContext(f.ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	holder, err := f.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	// This is the compatibility fence of a scoped source writer, not the
	// exclusive fence still used by legacy association writers.
	if _, err := holder.ExecContext(f.ctx, `SELECT pg_advisory_xact_lock_shared(?,?)`, int32(0x4d545256), int32(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(f.ctx, `SELECT id FROM source_root WHERE id=? FOR UPDATE`, root.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	claim, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, 1, f.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim blocked by unrelated source: outcome=%v err=%v", outcome, err)
	}
	if changed, err := f.repository.FailMatchingDelivery(ctx, f.runID, 1, f.jobID, claim, "test failure", deliverydiagnostic.Facts{}); err != nil || !changed {
		t.Fatalf("failure settlement blocked by unrelated source: changed=%v err=%v", changed, err)
	}
}

func TestMatchingDeliveryFailurePersistsExactRegisteredWakePostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	var stamp deliverydiagnostic.ExecutionStamp
	stamp.Attempt = 1
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
		VALUES ('matching_evaluation_v1',?,jsonb_build_object('operation_id',?::text),'running',?,clock_timestamp())
		RETURNING id,attempted_at`, persistence.MatchingLocalQueue, f.runID, stamp.Attempt).
		Scan(f.ctx, &stamp.JobID, &stamp.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(f.ctx, `INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, f.runID, stamp.JobID); err != nil {
		t.Fatal(err)
	}
	store := persistence.NewOperationDiagnosticStore(f.db.DB)
	if _, owned, err := store.FindOwner(f.ctx, stamp, f.runID); err != nil || owned {
		t.Fatalf("direct middleware ownership = %t, %v", owned, err)
	}
	ctx := deliverydiagnostic.WithExecutionStamp(f.ctx, stamp)
	claim, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, 1, stamp.JobID, stamp.Attempt)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim registered wake: outcome=%v err=%v", outcome, err)
	}
	staleStamp := stamp
	staleStamp.AttemptedAt = stamp.AttemptedAt.Add(-time.Second)
	staleCtx := deliverydiagnostic.WithExecutionStamp(f.ctx, staleStamp)
	testFacts := deliverydiagnostic.Facts{Reason: "invalid_input", NextStep: deliverydiagnostic.NextCheckInputs}
	if changed, err := f.repository.FailMatchingDelivery(staleCtx, f.runID, 1, stamp.JobID, claim, "invalid saved plan", testFacts); err == nil || changed {
		t.Fatalf("stale execution changed matching failure: changed=%t err=%v", changed, err)
	}
	var persisted bool
	if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`, f.runID).
		Scan(ctx, &persisted); err != nil || persisted {
		t.Fatalf("stale execution persisted diagnostics: persisted=%t err=%v", persisted, err)
	}
	if changed, err := f.repository.FailMatchingDelivery(ctx, f.runID, 1, stamp.JobID, claim, "invalid saved plan", testFacts); err != nil || !changed {
		t.Fatalf("settle registered wake: changed=%t err=%v", changed, err)
	}
	assertMatchingTerminalDiagnostic(t, ctx, f.db, f.runID, stamp.JobID, stamp.AttemptedAt, "invalid_input")
	assertProjectedReason := func(phase string) {
		t.Helper()
		rows, total, _, err := f.repository.ListCurrentOperationsWithIssueCount(ctx, persistence.CurrentOperationsFilter{Kind: "matching", Status: "failed"})
		if err != nil || total != 1 || len(rows) != 1 || rows[0].ID != f.runID ||
			rows[0].DeliveryReason == nil || *rows[0].DeliveryReason != "invalid_input" {
			t.Fatalf("%s: failed matching projection = %+v, total=%d err=%v", phase, rows, total, err)
		}
	}
	assertProjectedReason("before acknowledgment")
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, stamp.JobID); err != nil {
		t.Fatal(err)
	}
	assertProjectedReason("after acknowledgment")
	if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, stamp.JobID); err != nil {
		t.Fatal(err)
	}
	assertProjectedReason("after pruning")
}

func assertMatchingTerminalDiagnostic(t *testing.T, ctx context.Context, db *bun.DB, runID uuid.UUID, jobID int64, attemptedAt time.Time, reason string) {
	t.Helper()
	var exact bool
	if err := db.NewRaw(`SELECT op.state='failed' AND run.state='failed' AND registration.consumed_at=op.finished_at
			AND op.river_job_id=d.river_job_id AND run.current_river_job_id=d.river_job_id
			AND d.operation_attempt=op.attempt AND d.river_attempt=1 AND d.river_attempted_at=?
			AND d.business_failed AND d.terminal_failure AND d.provider_execution_epoch IS NULL
			AND d.facts->>'delivery_reason'=? AND d.facts->>'delivery_stage'='matching'
			AND d.facts->>'delivery_impact'='failed'
		FROM operation_delivery_diagnostic d JOIN operation op ON op.id=d.operation_id
		JOIN matching_run run ON run.operation_id=op.id
		JOIN matching_delivery registration ON registration.run_id=run.id
			AND registration.river_job_id=d.river_job_id AND registration.operation_attempt=d.operation_attempt
		WHERE d.operation_id=? AND d.river_job_id=?`, attemptedAt, reason, runID, jobID).Scan(ctx, &exact); err != nil || !exact {
		t.Fatalf("exact matching terminal diagnostic persisted=%t err=%v", exact, err)
	}
}

func TestMatchingDeliveryClaimLocksSelectedEvidenceBeforeGroupingPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	if _, err := f.db.ExecContext(f.ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	holder, err := f.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var pid int
	if err := holder.NewRaw(`SELECT pg_backend_pid()`).Scan(f.ctx, &pid); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(f.ctx, `UPDATE media_metadata_result SET observed_tags='{"ALBUM":["Changed"]}'
		WHERE id=(SELECT step.success_metadata_result_id
			FROM matching_run_target target JOIN incoming_group_location_execution location ON location.group_id=target.group_id
			JOIN source_analysis_step step ON step.work_id=location.work_id AND step.step='metadata'
			WHERE target.run_id=? ORDER BY location.location_id LIMIT 1)`, f.runID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	type result struct {
		outcome persistence.MatchingDeliveryClaimOutcome
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, 1, f.jobID, 1)
		done <- result{outcome, err}
	}()
	assertPostgresLockWait(t, ctx, f.db, pid)
	if _, err := holder.ExecContext(ctx, `SELECT revision FROM incoming_grouping_state WHERE singleton FOR UPDATE NOWAIT`); err != nil {
		t.Fatalf("claim locked grouping state before locking selected evidence: %v", err)
	}
	if _, err := holder.ExecContext(ctx, `SELECT groups.id FROM incoming_group groups JOIN matching_run_target target ON target.group_id=groups.id
		WHERE target.run_id=? FOR UPDATE OF groups NOWAIT`, f.runID); err != nil {
		t.Fatalf("claim locked target group before locking selected evidence: %v", err)
	}
	if _, err := holder.ExecContext(ctx, `SELECT generation.group_id FROM incoming_matching_generation generation
		JOIN matching_run_target target ON target.group_id=generation.group_id
		WHERE target.run_id=? FOR UPDATE OF generation NOWAIT`, f.runID); err != nil {
		t.Fatalf("claim locked target generation before locking selected evidence: %v", err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.outcome != persistence.MatchingDeliveryObsolete {
			t.Fatalf("claim accepted evidence changed by lock holder: outcome=%v err=%v", got.outcome, got.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestMatchingTargetFenceDeliveryRejectsChangedCapturedSourcePostgreSQL(t *testing.T) {
	t.Parallel()
	fixture := newAutomaticMatchingTargetFenceFixture(t)
	original, originalDigest, exists, err := fixture.repository.GetMatchingAcquisitionMetadataCapture(fixture.ctx, fixture.runID, "admitted")
	if err != nil || !exists || len(original) == 0 {
		t.Fatalf("read original metadata capture: exists=%v err=%v", exists, err)
	}
	var groupID uuid.UUID
	var consistent bool
	if err := fixture.db.NewRaw(`SELECT t.group_id, bool_and(
   r.immutable_plan->>'target_capture_digest'=encode(t.target_capture_digest,'hex')
   AND (c->>'VariantID')::uuid=(m->>'variant_id')::uuid
   AND (c->>'SourceSHA256') IS NOT DISTINCT FROM encode(v.source_sha256,'hex'))
   FROM matching_run_target t JOIN matching_run r ON r.id=t.run_id
   CROSS JOIN LATERAL jsonb_array_elements(t.target_capture->'members') m
   CROSS JOIN LATERAL jsonb_array_elements(m->'captures') c
   LEFT JOIN media_variant v ON v.id=(m->>'variant_id')::uuid
   WHERE t.run_id=? GROUP BY t.group_id`, fixture.runID).Scan(fixture.ctx, &groupID, &consistent); err != nil || !consistent {
		t.Fatalf("target capture, source and immutable plan disagree: %v", err)
	}
	admitted, exists, err := fixture.repository.GetMatchingAcquisition(fixture.ctx, fixture.runID)
	if err != nil || !exists {
		t.Fatalf("read artist layout admission: exists=%v err=%v", exists, err)
	}
	// Freeze and recheck the layout target before the readiness mutation: a
	// threshold or tag-encoding-only change must each break the captured digest,
	// and restoring the value must restore the exact baseline.
	assertMatchingLayoutTargetEvidenceFences(t, fixture, groupID, admitted.Intent.LayoutTarget)
	result, err := fixture.db.NewRaw(`UPDATE incoming_group_member SET ready=NOT ready
		WHERE group_id=? AND variant_id=(SELECT variant_id FROM incoming_group_member WHERE group_id=? ORDER BY variant_id LIMIT 1)`, groupID, groupID).Exec(fixture.ctx)
	if err != nil {
		t.Fatalf("change a captured target member: %v", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		t.Fatalf("change captured target member: rows=%d err=%v", changed, err)
	}
	if _, err := fixture.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, fixture.jobID).Exec(fixture.ctx); err != nil {
		t.Fatalf("start stale matching delivery job: %v", err)
	}
	_, outcome, err := fixture.repository.ClaimMatchingDelivery(fixture.ctx, fixture.runID, 1, fixture.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryObsolete {
		t.Fatalf("claim did not retire changed captured target: outcome=%v err=%v", outcome, err)
	}
	op, err := fixture.repository.GetOperation(fixture.ctx, fixture.runID)
	if err != nil || op.State != "succeeded" || op.Stage != "stale" {
		t.Fatalf("stale operation should settle without failure: operation=%+v err=%v", op, err)
	}
	// Reads still return the saved values so callers can diagnose the stale run.
	readBack, digest, exists, err := fixture.repository.GetMatchingAcquisitionMetadataCapture(fixture.ctx, fixture.runID, "admitted")
	if err != nil || !exists || digest != originalDigest || !equalJSONForTest(t, readBack, original) {
		t.Fatalf("changed source replaced immutable capture: exists=%v digest=%q err=%v", exists, digest, err)
	}
	// A valid observation UUID from another source must never supply audio evidence.
	grouping := persistence.NewIncomingGroupingRepository(fixture.db)
	captures, err := grouping.CurrentCaptures(fixture.ctx)
	if err != nil || len(captures) != 2 || captures[0].ProbeWinner == nil || captures[1].ProbeWinner == nil || captures[0].SourceSHA256.Equal(captures[1].SourceSHA256) {
		t.Fatalf("expected two distinct sources with probe results: %v", err)
	}
	if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE source_analysis_step SET success_probe_result_id=? WHERE work_id=? AND step='probe'`, *captures[1].ProbeWinner, captures[0].WorkID); err != nil {
		t.Fatal(err)
	}
	changed, err := grouping.CurrentCaptures(fixture.ctx)
	if err != nil || len(changed) != 2 || changed[0].WorkID != captures[0].WorkID || changed[0].ProbeWinner != nil || changed[0].Ready || !changed[1].Ready {
		t.Fatalf("foreign probe was not isolated: %v", err)
	}

}

func TestMatchingDeliveryReleaseAllowsSameAttemptReclaimPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	claim, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("initial claim: %+v outcome=%v err=%v", claim, outcome, err)
	}
	stale := claim
	stale.ExecutionEpoch++
	if released, err := f.repository.ReleaseMatchingDeliveryClaim(f.ctx, f.runID, 1, f.jobID, stale); err != nil || released {
		t.Fatalf("stale release: released=%v err=%v", released, err)
	}
	if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1); err != nil || outcome != persistence.MatchingDeliveryBusy {
		t.Fatalf("owner should remain busy: outcome=%v err=%v", outcome, err)
	}
	if released, err := f.repository.ReleaseMatchingDeliveryClaim(f.ctx, f.runID, 1, f.jobID, claim); err != nil || !released {
		t.Fatalf("release: released=%v err=%v", released, err)
	}
	op, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || op.Attempt != 1 || op.RiverJobID == nil || *op.RiverJobID != f.jobID || op.State != "running" {
		t.Fatalf("release changed operation: %+v err=%v", op, err)
	}
	next, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed || next.ExecutionEpoch <= claim.ExecutionEpoch {
		t.Fatalf("same delivery reclaim: claim=%+v outcome=%v err=%v", next, outcome, err)
	}
	if released, err := f.repository.ReleaseMatchingDeliveryClaim(f.ctx, f.runID, 1, f.jobID, claim); err != nil || released {
		t.Fatalf("old owner release after reclaim: released=%v err=%v", released, err)
	}
}

func TestMatchingDeliveryDefersDirtyGroupingWithoutLosingRegistrationPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	for _, query := range []struct {
		sql string
		id  any
	}{
		{`UPDATE matching_run SET fence_version=1 WHERE id=?`, f.runID},
		{`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID},
	} {
		if _, err := f.db.ExecContext(f.ctx, query.sql, query.id); err != nil {
			t.Fatal(err)
		}
	}
	claim, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("initial claim: %+v outcome=%v err=%v", claim, outcome, err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE incoming_grouping_state SET needs_refresh=true WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if released, err := f.repository.ReleaseMatchingDeliveryClaim(f.ctx, f.runID, 1, f.jobID, claim); err != nil || !released {
		t.Fatalf("release: released=%v err=%v", released, err)
	}
	for range 2 {
		if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1); err != nil || outcome != persistence.MatchingDeliveryGroupingDirty {
			t.Fatalf("dirty grouping should defer the current delivery: outcome=%v err=%v", outcome, err)
		}
	}
	if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 2, f.jobID, 1); err != nil || outcome != persistence.MatchingDeliveryNotClaimed {
		t.Fatalf("unregistered attempt should not defer: outcome=%v err=%v", outcome, err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if next, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1); err != nil || outcome != persistence.MatchingDeliveryClaimed || next.ExecutionEpoch != claim.ExecutionEpoch+1 {
		t.Fatalf("same delivery after refresh: %+v outcome=%v err=%v", next, outcome, err)
	}
}

type automaticTargetFenceFixture struct {
	ctx        context.Context
	db         *bun.DB
	repository *persistence.SetupManagerRepository
	runID      uuid.UUID
	jobID      int64
}

func newAutomaticMatchingTargetFenceFixture(t *testing.T) automaticTargetFenceFixture {
	return newAutomaticMatchingTargetFenceFixtureWithDatabase(t, nil)
}

func newAutomaticMatchingTargetFenceFixtureWithDatabase(t *testing.T, database *bun.DB) automaticTargetFenceFixture {
	t.Helper()
	ctx := context.Background()
	db := database
	if db == nil {
		db = testpostgres.OpenMigratedWithRiver(t)
	}
	incoming := newIncomingMatchFixture(t, ctx, db)
	if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result SET observed_tags=observed_tags - 'ALBUM'`); err != nil {
		t.Fatal(err)
	}
	setup := persistence.NewSetupManagerRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	client := openScanEnqueueRiver(t, db)
	var event persistence.IncomingMatchingReconcileEvent
	if err := db.NewSelect().Model(&event).Where("reason = ?", "analysis_success").Order("created_at ASC").Order("id ASC").Limit(1).Scan(ctx); err != nil {
		t.Fatalf("read source-analysis reconciliation event: %v", err)
	}
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
		t.Fatalf("dispatch real reconciliation event: %v", err)
	}
	eventPtr, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, event.ID)
	if err != nil || eventPtr == nil || eventPtr.RegisteredJobID == nil {
		t.Fatalf("read dispatched reconciliation event: event=%+v err=%v", eventPtr, err)
	}
	event = *eventPtr
	var source struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		Endpoint   string    `bun:"endpoint"`
		Identity   string    `bun:"configuration_identity"`
	}
	if err := db.NewRaw(`SELECT provider_id,endpoint,configuration_identity FROM provider_source WHERE id=?`, incoming.source).Scan(ctx, &source); err != nil {
		t.Fatalf("read provider source fence: %v", err)
	}
	epoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, event.ID, *event.RegisteredJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim source-analysis reconciliation event: claimed=%v err=%v", claimed, err)
	}
	query := json.RawMessage(`{"schema_version":1,"query":"(artist:\"Fixture Artist\" OR artist:\"fixture artist\")","offset":0,"limit":1}`)
	providerID, sourceID := source.ProviderID, incoming.source
	identity, endpoint, key := source.Identity, source.Endpoint, `artist-search:0:1:(artist:"Fixture Artist" OR artist:"fixture artist")`
	parentID, providerOperationID := uuid.New(), uuid.New()
	parent := &persistence.Operation{ID: parentID, Kind: "matching_evaluation_v1", State: "queued", Stage: "waiting_provider", InputSnapshot: json.RawMessage(`{}`), Attempt: 1}
	provider := &persistence.Operation{
		ID: providerOperationID, Kind: "provider_artist_search", State: "queued", Stage: "queued", InputSnapshot: query,
		ProviderSourceID: &sourceID, ProviderID: &providerID, ProviderConfigurationIdentity: matchingCoordinatorStringPtr(identity),
		ProviderEndpoint: endpoint, ProviderCacheKey: &key, Attempt: 1,
	}
	admitted, err := setup.AdmitAutomaticArtistMatchingRun(ctx, client, persistence.AutomaticArtistMatchingAdmission{
		Parent: parent, ParentArgs: persistence.MatchingEvaluationWakeArgs{OperationID: parentID},
		Provider: persistence.MatchingProviderRequest{Operation: provider, Args: service.ProviderFetchOperationArgs{OperationID: providerOperationID}},
		GroupID:  incoming.group.ID, ExpectedGroupRevision: incoming.group.Revision, GroupingEpoch: incoming.groupingEpoch,
		ArtistQueryPlanVersion: 1, QueryDescriptor: query,
		EventID: event.ID, EventRiverJobID: *event.RegisteredJobID, EventRiverAttempt: 1, EventDeliveryEpoch: epoch,
	})
	if err != nil || admitted.AlreadyAdmitted || admitted.Operation == nil {
		t.Fatalf("admit version-2 automatic run: result=%+v err=%v", admitted, err)
	}
	var jobID int64
	if err := db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, parentID).Scan(ctx, &jobID); err != nil {
		t.Fatalf("read registered matching delivery job: %v", err)
	}
	return automaticTargetFenceFixture{ctx: ctx, db: db, repository: setup, runID: parentID, jobID: jobID}
}

func equalJSONForTest(t *testing.T, left, right any) bool {
	t.Helper()
	leftBytes, err := json.Marshal(left)
	if err != nil {
		t.Fatalf("marshal left JSON value: %v", err)
	}
	rightBytes, err := json.Marshal(right)
	if err != nil {
		t.Fatalf("marshal right JSON value: %v", err)
	}
	return string(leftBytes) == string(rightBytes)
}

func assertMatchingLayoutTargetEvidenceFences(t *testing.T, fixture automaticTargetFenceFixture, groupID uuid.UUID, baseline json.RawMessage) {
	t.Helper()
	ctx := fixture.ctx
	tx, err := fixture.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	captures, threshold, err := persistence.DecodeMatchingLayoutTarget(baseline, groupID)
	if err != nil || len(captures) == 0 || captures[0].CaptureAnalysisID == nil || threshold != 0.70 {
		t.Fatalf("capture layout target baseline: captures=%d threshold=%v err=%v", len(captures), threshold, err)
	}
	checkBaseline := func() {
		t.Helper()
		ready, err := persistence.RecheckMatchingLayoutTargetTx(ctx, tx, groupID, baseline)
		if err != nil || len(ready) != len(captures) {
			t.Fatalf("baseline layout recheck: captures=%d err=%v", len(ready), err)
		}
	}
	checkChange := func(label string, inspect func(), query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, `SAVEPOINT layout_evidence_test`); err != nil {
			t.Fatal(err)
		}
		result, err := tx.NewRaw(query, args...).Exec(ctx)
		if err != nil {
			t.Fatalf("change %s: %v", label, err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			t.Fatalf("change %s: rows=%d err=%v", label, changed, err)
		}
		if _, err := persistence.RecheckMatchingLayoutTargetTx(ctx, tx, groupID, baseline); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("%s-only change was not rejected: %v", label, err)
		}
		if inspect != nil {
			inspect()
		}
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT layout_evidence_test`); err != nil {
			t.Fatal(err)
		}
		checkBaseline()
	}
	checkBaseline()
	checkChange("threshold", nil, `INSERT INTO app_setting(setting_name,setting_value) VALUES(?,?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, appsettings.MatchingPairThresholdKey, "0.80")
	correctionID := uuid.NewString()
	revision, err := json.Marshal(tagencoding.Report{
		Version:      tagencoding.ReportVersion,
		Automatic:    tagencoding.Overlay{Version: tagencoding.OverlayVersion, Entries: []tagencoding.Entry{}},
		Candidates:   []tagencoding.Candidate{},
		UserRevision: correctionID,
	})
	if err != nil {
		t.Fatalf("encode tag encoding revision: %v", err)
	}
	checkChange("tag encoding", func() {
		frozen, _, _, err := persistence.CaptureMatchingLayoutTargetTx(ctx, tx, groupID)
		if err != nil {
			t.Fatal(err)
		}
		decoded, _, err := persistence.DecodeMatchingLayoutTarget(frozen, groupID)
		if err != nil || len(decoded) != len(captures) {
			t.Fatalf("decode layout evidence: members=%d err=%v", len(decoded), err)
		}
		var saved tagencoding.Report
		if json.Unmarshal(decoded[0].TagEncoding, &saved) != nil || saved.UserRevision != correctionID {
			t.Fatalf("reloaded layout evidence did not carry the saved correction revision: %q", decoded[0].TagEncoding)
		}
	}, `UPDATE media_metadata_result SET tag_encoding=?::jsonb WHERE id=?`, string(revision), *captures[0].CaptureAnalysisID)
}

func matchingCoordinatorStringPtr(value string) *string { return &value }

func TestMatchingEvaluationRetryAdvancesDeliveryWithoutChangingTargetGenerationPostgreSQL(t *testing.T) {
	t.Parallel()
	fixture := newAutomaticMatchingTargetFenceFixture(t)
	ctx, db, repository := fixture.ctx, fixture.db, fixture.repository
	client := openScanEnqueueRiver(t, db)
	inserted, err := client.Insert(ctx, persistence.MatchingEvaluationWakeArgs{OperationID: fixture.runID}, nil)
	if err != nil {
		t.Fatalf("insert original matching delivery: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET river_job_id=? WHERE id=?`, inserted.Job.ID, fixture.runID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE matching_run SET current_river_job_id=? WHERE id=?`, inserted.Job.ID, fixture.runID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, fixture.runID, inserted.Job.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	var before struct {
		Attempt          int        `bun:"attempt"`
		ExecutionEpoch   int64      `bun:"execution_epoch"`
		CurrentJobID     int64      `bun:"current_river_job_id"`
		TargetGeneration int64      `bun:"target_generation"`
		HighWater        int64      `bun:"high_water"`
		CurrentRunID     *uuid.UUID `bun:"current_run_id"`
	}
	if err := db.NewRaw(`SELECT operation.attempt, run.execution_epoch, run.current_river_job_id,
			target.target_generation, generation.high_water, generation.current_run_id
		FROM operation
		JOIN matching_run run ON run.id=operation.id
		JOIN matching_run_target target ON target.run_id=run.id
		JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		WHERE operation.id=?`, fixture.runID).Scan(ctx, &before); err != nil {
		t.Fatalf("read retry baseline: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET state='failed', stage='evaluation_failed', safe_error='retry fixture', finished_at=now(), updated_at=now() WHERE id=?`, fixture.runID).Exec(ctx); err != nil {
		t.Fatalf("mark matching operation failed: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE matching_run SET state='failed', updated_at=now() WHERE id=?`, fixture.runID).Exec(ctx); err != nil {
		t.Fatalf("mark matching run failed: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='discarded', finalized_at=now() WHERE id=?`, before.CurrentJobID).Exec(ctx); err != nil {
		t.Fatalf("finish original River job: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE matching_delivery SET consumed_at=now() WHERE river_job_id=?`, before.CurrentJobID).Exec(ctx); err != nil {
		t.Fatalf("consume original registration: %v", err)
	}

	operations := service.NewOperationsWithRiver(repository, client)
	retried, err := operations.Retry(ctx, fixture.runID)
	if err != nil {
		t.Fatalf("retry failed matching evaluation: %v", err)
	}
	if retried == nil || retried.State != "queued" || retried.Stage != "retry:evaluation_failed" ||
		retried.Attempt != before.Attempt+1 || retried.RiverJobID == nil || *retried.RiverJobID != before.CurrentJobID {
		t.Fatalf("retried operation = %+v; want queued retry with the next attempt and delivery", retried)
	}
	job, err := client.JobGet(ctx, *retried.RiverJobID)
	if err != nil || job.Queue != persistence.MatchingLocalQueue {
		t.Fatalf("retry River job = %+v, %v; want queue %q", job, err, persistence.MatchingLocalQueue)
	}

	var after struct {
		State            string     `bun:"state"`
		ExecutionEpoch   int64      `bun:"execution_epoch"`
		CurrentJobID     int64      `bun:"current_river_job_id"`
		ActiveJobID      *int64     `bun:"active_river_job_id"`
		ActiveAttempt    *int       `bun:"active_river_attempt"`
		ActiveEpoch      *int64     `bun:"active_execution_epoch"`
		TargetGeneration int64      `bun:"target_generation"`
		HighWater        int64      `bun:"high_water"`
		CurrentRunID     *uuid.UUID `bun:"current_run_id"`
	}
	if err := db.NewRaw(`SELECT run.state, run.execution_epoch, run.current_river_job_id,
			run.active_river_job_id, run.active_river_attempt, run.active_execution_epoch,
			target.target_generation, generation.high_water, generation.current_run_id
		FROM matching_run run
		JOIN matching_run_target target ON target.run_id=run.id
		JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		WHERE run.id=?`, fixture.runID).Scan(ctx, &after); err != nil {
		t.Fatalf("read retried matching run: %v", err)
	}
	if after.State != "queued" || after.ExecutionEpoch != before.ExecutionEpoch+1 ||
		after.CurrentJobID != *retried.RiverJobID || after.ActiveJobID != nil || after.ActiveAttempt != nil || after.ActiveEpoch != nil {
		t.Fatalf("retried run = %+v; want one queued delivery epoch and no active claim", after)
	}
	if after.TargetGeneration != before.TargetGeneration || after.HighWater != before.HighWater ||
		(after.CurrentRunID == nil) != (before.CurrentRunID == nil) ||
		after.CurrentRunID != nil && before.CurrentRunID != nil && *after.CurrentRunID != *before.CurrentRunID {
		t.Fatalf("retry changed captured target generation: before=%+v after=%+v", before, after)
	}
	current, err := repository.IsMatchingDeliveryCurrent(ctx, fixture.runID, before.Attempt, before.CurrentJobID,
		persistence.MatchingDeliveryClaim{ExecutionEpoch: before.ExecutionEpoch, RiverAttempt: 1})
	if err != nil || current {
		t.Fatalf("old execution claim remains current: current=%v err=%v", current, err)
	}
	var deliveryAttempt int
	var consumed bool
	if err := db.NewRaw(`SELECT operation_attempt, consumed_at IS NOT NULL FROM matching_delivery WHERE run_id=? AND river_job_id=?`,
		fixture.runID, *retried.RiverJobID).Scan(ctx, &deliveryAttempt, &consumed); err != nil {
		t.Fatalf("read registered retry delivery: %v", err)
	}
	if deliveryAttempt != retried.Attempt || consumed {
		t.Fatalf("retry delivery attempt = %d, want operation attempt %d", deliveryAttempt, retried.Attempt)
	}
}

func TestMatchingEvaluationRetryRejectsUnverifiableDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	client := openScanEnqueueRiver(t, f.db)
	job, err := client.Insert(f.ctx, persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := job.Job.ID
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.NewRaw(query, args...).Exec(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE operation SET state='failed',safe_error='fixture',finished_at=now(),river_job_id=? WHERE id=?`, id, f.runID)
	exec(`UPDATE matching_run SET state='failed',current_river_job_id=? WHERE id=?`, id, f.runID)
	exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, f.runID, id)
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, id)
	var originalCount int
	if err := f.db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, f.runID).Scan(f.ctx, &originalCount); err != nil {
		t.Fatal(err)
	}
	operations := service.NewOperationsWithRiver(f.repository, client)
	tests := []struct {
		name   string
		change func()
		reset  func()
	}{
		{"active job", func() { exec(`UPDATE river_job SET state='running',finalized_at=NULL WHERE id=?`, id) }, func() { exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, id) }},
		{"wrong arguments", func() { exec(`UPDATE river_job SET args='{}'::jsonb WHERE id=?`, id) }, func() {
			exec(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text) WHERE id=?`, f.runID.String(), id)
		}},
		{"stale registration", func() { exec(`UPDATE matching_delivery SET operation_attempt=2 WHERE river_job_id=?`, id) }, func() { exec(`UPDATE matching_delivery SET operation_attempt=1 WHERE river_job_id=?`, id) }},
		{"different current job", func() { exec(`UPDATE matching_run SET current_river_job_id=NULL WHERE id=?`, f.runID) }, func() { exec(`UPDATE matching_run SET current_river_job_id=? WHERE id=?`, id, f.runID) }},
		{"missing job", func() {
			exec(`UPDATE operation SET river_job_id=? WHERE id=?`, id+10000000, f.runID)
			exec(`UPDATE matching_run SET current_river_job_id=? WHERE id=?`, id+10000000, f.runID)
		}, func() {
			exec(`UPDATE operation SET river_job_id=? WHERE id=?`, id, f.runID)
			exec(`UPDATE matching_run SET current_river_job_id=? WHERE id=?`, id, f.runID)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.change()
			defer tc.reset()
			if _, err := operations.Retry(f.ctx, f.runID); err == nil {
				t.Fatal("retry unexpectedly succeeded")
			}
			var attempt, count int
			if err := f.db.NewRaw(`SELECT attempt,(SELECT count(*) FROM matching_delivery WHERE run_id=?) FROM operation WHERE id=?`, f.runID, f.runID).Scan(f.ctx, &attempt, &count); err != nil {
				t.Fatal(err)
			}
			if attempt != 1 || count != originalCount {
				t.Fatalf("rejected retry changed attempt or inserted a delivery: attempt=%d count=%d", attempt, count)
			}
		})
	}
}
