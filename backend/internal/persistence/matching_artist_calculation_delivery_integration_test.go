//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

var errCurrentArtistTestPublication = errors.New("persistent test publication failure")

// Intervene after the phase observation, before the claim's first route write.
// The writer uses a separate transaction and must never wait on route row locks.
type currentArtistClaimRaceHook struct {
	db       *sql.DB
	runID    uuid.UUID
	jobID    int64
	query    string
	rollback bool
	seen     int
	err      error
}

func (*currentArtistClaimRaceHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *currentArtistClaimRaceHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if event.Err != nil || hook.seen != 0 || !strings.Contains(event.Query, "SELECT target.group_id, phase.phase, phase.revision, phase.input, phase.output") {
		return
	}
	hook.seen++
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tx, err := hook.db.BeginTx(ctx, nil)
	if err != nil {
		hook.err = err
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, hook.query, hook.runID, hook.jobID)
	if err == nil {
		var count int64
		count, err = result.RowsAffected()
		if err == nil && count != 1 {
			err = fmt.Errorf("racing writer affected %d rows", count)
		}
	}
	if err == nil && !hook.rollback {
		err = tx.Commit()
	}
	hook.err = err
}

func TestClaimCurrentArtistCalculationDeliveryRacingWriterPostgreSQL(t *testing.T) {
	for _, mutation := range []struct {
		name, query string
	}{
		{"same attempt new attempted_at", `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=$2 AND $1::uuid IS NOT NULL`},
		{"consumed delivery", `UPDATE matching_delivery SET consumed_at=clock_timestamp() WHERE run_id=$1 AND river_job_id=$2`},
		{"quiesced run", `UPDATE matching_run SET quiesced_at=now() WHERE id=$1 AND $2::bigint IS NOT NULL`},
	} {
		for _, rollback := range []bool{false, true} {
			name := mutation.name + "/commit"
			if rollback {
				name = mutation.name + "/rollback"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				db := testpostgres.OpenMigratedWithRiver(t)
				fixture := newIncomingMatchFixture(t, ctx, db)
				runID := uuid.New()
				exec := func(query string, args ...any) {
					t.Helper()
					if _, err := db.ExecContext(ctx, query, args...); err != nil {
						t.Fatal(err)
					}
				}
				var jobID int64
				if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
					VALUES ('matching_artist_calculation_v1',?,jsonb_build_object('operation_id',?::text),'running',1,clock_timestamp()) RETURNING id`,
					persistence.MatchingLocalQueue, runID).Scan(ctx, &jobID); err != nil {
					t.Fatal(err)
				}
				evaluation := fixture.evaluation(nil)
				exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id)
					VALUES (?,'matching_evaluation_v1','queued','queued','{}',1,?)`, runID, jobID)
				exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
					grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,
					state,execution_epoch,current_river_job_id)
					VALUES (?,?,?,?,'{"mode":"automatic"}',?,?,?,?,?,'queued',1,?)`,
					runID, runID, runID.String(), make([]byte, 32), fixture.groupingEpoch, fixture.groupingEpoch,
					fixture.source, evaluation.Provider.ConfigurationIdentity, evaluation.PolicyVersion, jobID)
				exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
					VALUES (?,?,'not a current input',1)`, runID, fixture.group.ID)
				exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, runID, jobID)
				exec(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase,revision)
					VALUES (?,2,'{}',?,'artist_current_calculation',0)`, runID, make([]byte, 32))
				exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
					VALUES (?,0,'artist_current_calculation','{"release_ids":[]}','{}','[]')`, runID)

				snapshot := func() string {
					t.Helper()
					var state string
					if err := db.NewRaw(`SELECT jsonb_build_array(to_jsonb(o),to_jsonb(r)-'quiesced_at',to_jsonb(d)-'consumed_at')::text
						FROM matching_run r JOIN operation o ON o.id=r.id
						JOIN matching_delivery d ON d.run_id=r.id AND d.river_job_id=? WHERE r.id=?`, jobID, runID).Scan(ctx, &state); err != nil {
						t.Fatal(err)
					}
					return state
				}
				before := snapshot()
				hook := &currentArtistClaimRaceHook{db: db.DB, runID: runID, jobID: jobID, query: mutation.query, rollback: rollback}
				db.AddQueryHook(hook)
				delivery, err := persistence.NewSetupManagerRepository(db).ClaimCurrentArtistCalculationDelivery(ctx, runID, jobID, 1)
				if hook.err != nil || hook.seen != 1 {
					t.Fatalf("racing writer: phase observations=%d err=%v (route must not lock observed rows)", hook.seen, hook.err)
				}
				if err != nil {
					t.Fatalf("claim: %v", err)
				}
				var runState, operationState string
				var epoch int64
				var activeJob, activeEpoch, claimedEpoch sql.NullInt64
				var activeAttempt sql.NullInt64
				var consumed, quiesced bool
				if err := db.NewRaw(`SELECT r.state,o.state,r.execution_epoch,r.active_river_job_id,r.active_river_attempt,
					r.active_execution_epoch,d.claimed_execution_epoch,d.consumed_at IS NOT NULL,r.quiesced_at IS NOT NULL
					FROM matching_run r JOIN operation o ON o.id=r.id JOIN matching_delivery d ON d.run_id=r.id AND d.river_job_id=?
					WHERE r.id=?`, jobID, runID).Scan(ctx, &runState, &operationState, &epoch, &activeJob, &activeAttempt, &activeEpoch, &claimedEpoch, &consumed, &quiesced); err != nil {
					t.Fatal(err)
				}
				if !rollback {
					if after := snapshot(); after != before {
						t.Errorf("committed racing writer left provisional route changes:\nbefore %s\nafter  %s", before, after)
					}
					if delivery != nil || runState != "queued" || operationState != "queued" || epoch != 1 ||
						activeJob.Valid || activeAttempt.Valid || activeEpoch.Valid || claimedEpoch.Valid ||
						consumed != (mutation.name == "consumed delivery") || quiesced != (mutation.name == "quiesced run") {
						t.Fatalf("committed writer left claim changes: delivery=%+v run=%s operation=%s epoch=%d active=%v/%v/%v claimed=%v consumed=%v quiesced=%v",
							delivery, runState, operationState, epoch, activeJob, activeAttempt, activeEpoch, claimedEpoch, consumed, quiesced)
					}
				} else if delivery == nil || runState != "running" || operationState != "running" || epoch != 2 ||
					!activeJob.Valid || activeJob.Int64 != jobID || !activeAttempt.Valid || activeAttempt.Int64 != 1 ||
					!activeEpoch.Valid || activeEpoch.Int64 != epoch || !claimedEpoch.Valid || claimedEpoch.Int64 != epoch ||
					consumed || quiesced || delivery.Claim.ExecutionEpoch != epoch || delivery.Claim.RiverAttempt != 1 {
					t.Fatalf("rolled-back writer prevented claim: delivery=%+v run=%s operation=%s epoch=%d active=%v/%v/%v claimed=%v consumed=%v quiesced=%v",
						delivery, runState, operationState, epoch, activeJob, activeAttempt, activeEpoch, claimedEpoch, consumed, quiesced)
				}
				if rollback && mutation.name == "same attempt new attempted_at" {
					repo := persistence.NewSetupManagerRepository(db)
					var start time.Time
					if err := db.NewRaw(`SELECT claimed_attempted_at FROM matching_delivery WHERE river_job_id=?`, jobID).Scan(ctx, &start); err != nil {
						t.Fatal(err)
					}
					stamp := deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: 1, AttemptedAt: start}
					check := func(want int64) {
						t.Helper()
						got, err := repo.ClaimCurrentArtistCalculationDelivery(deliverydiagnostic.WithExecutionStamp(ctx, stamp), runID, jobID, 1)
						if err != nil || (want == 0 && got != nil) || (want > 0 && (got == nil || got.Claim.ExecutionEpoch != want)) {
							t.Fatalf("claim at %v: got=%+v err=%v want epoch=%d", stamp.AttemptedAt, got, err, want)
						}
					}
					check(0)
					exec(`UPDATE river_job SET attempted_at=? WHERE id=?`, start.Add(time.Second), jobID)
					check(0)
					stamp.AttemptedAt = start.Add(time.Second)
					check(epoch + 1)
					check(0)
				}
			})
		}
	}
}

type currentArtistWakeGenerationHook struct {
	db      *sql.DB
	runID   uuid.UUID
	enabled bool
	seen    int
	err     error
}

func (*currentArtistWakeGenerationHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *currentArtistWakeGenerationHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if !hook.enabled || event.Err != nil || !strings.Contains(event.Query, "SELECT target.group_id, phase.phase, phase.revision, phase.input, phase.output") {
		return
	}
	hook.seen++
	if hook.seen != 1 {
		return
	}
	// This must commit independently after the observation and before the route
	// claim. The timeout makes an unintended row lock fail instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result, err := hook.db.ExecContext(ctx, `UPDATE matching_run SET provider_wake_generation=provider_wake_generation+1 WHERE id=$1`, hook.runID)
	if err == nil {
		var rows int64
		rows, err = result.RowsAffected()
		if err == nil && rows != 1 {
			err = fmt.Errorf("generation update affected %d rows", rows)
		}
	}
	hook.err = err
}

type failingCurrentArtistPublisher struct {
	*persistence.SetupManagerRepository
}

func (failingCurrentArtistPublisher) PublishCurrentArtistCalculationForDelivery(
	context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, persistence.CurrentArtistCalculationStart, persistence.CurrentArtistCalculationResult,
) (bool, error) {
	return false, errCurrentArtistTestPublication
}

type driftingCurrentArtistPublisher struct {
	*persistence.SetupManagerRepository
	beforePublish func(persistence.CurrentArtistCalculationStart)
}

func (publisher driftingCurrentArtistPublisher) PublishCurrentArtistCalculationForDelivery(
	ctx context.Context, runID uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim,
	start persistence.CurrentArtistCalculationStart, result persistence.CurrentArtistCalculationResult,
) (bool, error) {
	publisher.beforePublish(start)
	return publisher.SetupManagerRepository.PublishCurrentArtistCalculationForDelivery(ctx, runID, attempt, jobID, claim, start, result)
}

func TestCurrentArtistCalculationDeliveryPostgreSQL(t *testing.T) {
	tests := []struct {
		name        string
		empty       bool
		failedState string
		inputDrift  bool
		expiredWait bool
	}{
		{name: "missing inputs park and recover using the same operation"},
		{name: "expired input wait records a terminal matching diagnostic", expiredWait: true},
		{name: "explicit empty shortlist computes without cards", empty: true},
		{name: "discarded compute settles until explicit retry", empty: true, failedState: "discarded"},
		{name: "cancelled compute settles until explicit retry", empty: true, failedState: "cancelled"},
		{name: "unknown pruned deliveries have one replacement per attempt", empty: true, failedState: "pruned"},
		{name: "changed effective values replace rather than replay the calculation", empty: true, inputDrift: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			fixture := newIncomingMatchFixture(t, ctx, db)
			repository := persistence.NewSetupManagerRepository(db)
			client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
			if err != nil {
				t.Fatal(err)
			}
			worker := jobs.NewCurrentArtistCalculationWorker(repository, client, service.NewOperations(repository))
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO app_setting(setting_name,setting_value)
				VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
				ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
			const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			writeCard := func(title string, fetchOrder int) {
				t.Helper()
				exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
					VALUES (?,?,'recording',?,?,jsonb_build_object('title',?::text,'artist-credit','[]'::jsonb),
						'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2},
						"name":{"authority":3,"fetch_order":2},"title":{"authority":3,"fetch_order":2}}',3,?,true)
					ON CONFLICT (provider_source_id, entity_kind, provider_key) DO UPDATE
						SET name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,
							fetch_order=EXCLUDED.fetch_order,complete=true`,
					fixture.source, fixture.provider, recording, title, title, fetchOrder)
			}
			removeCard := func() {
				t.Helper()
				exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
					fixture.source, recording)
			}
			removeCard()
			runID := uuid.New()
			var hydrationID int64
			if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt)
				VALUES ('matching_evaluation_v1',?,jsonb_build_object('operation_id',?::text),'running',1) RETURNING id`,
				persistence.MatchingLocalQueue, runID).Scan(ctx, &hydrationID); err != nil {
				t.Fatal(err)
			}
			evaluation := fixture.evaluation(nil)
			exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id)
				VALUES (?,'matching_evaluation_v1','running','running','{}',1,?)`, runID, hydrationID)
			exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
				grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,
				state,execution_epoch,current_river_job_id,active_river_job_id,active_river_attempt,active_execution_epoch)
				VALUES (?,?,?,?,'{"mode":"automatic"}',?,?,?,?,?,'running',1,?,?,1,1)`,
				runID, runID, runID.String(), make([]byte, 32), fixture.groupingEpoch, fixture.groupingEpoch,
				fixture.source, evaluation.Provider.ConfigurationIdentity, evaluation.PolicyVersion, hydrationID, hydrationID)
			exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
				VALUES (?,?,'not a current input',1)`, runID, fixture.group.ID)
			exec(`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id)
				VALUES (?,1,?) ON CONFLICT(group_id) DO UPDATE SET high_water=1,current_run_id=EXCLUDED.current_run_id`,
				fixture.group.ID, runID)
			exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, runID, hydrationID)
			releases := fixture.releaseKeys[:1]
			phase := persistence.MatchingAcquisitionArtistRecordingHydration
			if tt.empty {
				releases = []string{}
				phase = persistence.MatchingAcquisitionReleaseHydration
			}
			exec(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase,revision)
				VALUES (?,2,'{}',?,?,0)`, runID, make([]byte, 32), phase)
			ranked, err := json.Marshal(releases)
			if err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
				VALUES (?,0,?,jsonb_build_object('canonical_mode','canonical_artist_v1','ranked_release_ids',?::jsonb),'{}','[]')`,
				runID, phase, string(ranked))
			jobFor := func(kind, stage string) int64 {
				t.Helper()
				var id int64
				var gotKind, gotStage string
				var exact bool
				if err := db.NewRaw(`SELECT j.id,j.kind,op.stage,j.args=jsonb_build_object('operation_id',op.id::text)
					FROM operation op JOIN river_job j ON j.id=op.river_job_id WHERE op.id=?`, runID).Scan(ctx, &id, &gotKind, &gotStage, &exact); err != nil {
					t.Fatal(err)
				}
				if gotKind != kind || gotStage != stage || !exact {
					t.Fatalf("delivery = %s/%s ID-only=%v, want %s/%s", gotKind, gotStage, exact, kind, stage)
				}
				return id
			}
			compute := func(jobID int64, attempt int) {
				t.Helper()
				if err := worker.Work(ctx, &river.Job[persistence.CurrentArtistCalculationJobArgs]{
					JobRow: &rivertype.JobRow{ID: jobID, Attempt: attempt},
					Args:   persistence.CurrentArtistCalculationJobArgs{OperationID: runID},
				}); err != nil {
					t.Fatal(err)
				}
			}
			claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}
			changed, err := repository.DispatchCurrentArtistCalculationForHydration(ctx, client, runID, 1, hydrationID, claim, 0)
			if err != nil || !changed {
				t.Fatalf("dispatch changed=%v: %v", changed, err)
			}
			computeKind := (persistence.CurrentArtistCalculationJobArgs{}).Kind()
			wakeKind := (persistence.MatchingEvaluationWakeArgs{}).Kind()
			runWake := func(wakeID int64) {
				t.Helper()
				exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, wakeID)
				handled, changed, err := repository.ContinueCurrentArtistCalculationForWake(ctx, client, runID, wakeID, 1)
				if err != nil || !handled || !changed {
					t.Fatalf("continue wake handled=%v changed=%v: %v", handled, changed, err)
				}
			}
			if !tt.empty {
				wakeID := jobFor(wakeKind, "waiting_provider")
				if tt.expiredWait {
					// Move the persisted deadline into the past without sleeping.
					if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						if _, err := tx.ExecContext(ctx, `ALTER TABLE matching_acquisition_phase DISABLE TRIGGER matching_acquisition_phase_append_only`); err != nil {
							return err
						}
						if _, err := tx.ExecContext(ctx, `UPDATE matching_acquisition_phase phase
							SET output=phase.output || jsonb_build_object('reconsider_until', now()-interval '1 minute')
							FROM matching_acquisition acquisition WHERE phase.run_id=acquisition.run_id
							AND phase.revision=acquisition.revision AND acquisition.run_id=?`, runID); err != nil {
							return err
						}
						_, err := tx.ExecContext(ctx, `ALTER TABLE matching_acquisition_phase ENABLE TRIGGER matching_acquisition_phase_append_only`)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					stamp := deliverydiagnostic.ExecutionStamp{JobID: wakeID, Attempt: 1}
					if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
						WHERE id=? RETURNING attempted_at`, wakeID).Scan(ctx, &stamp.AttemptedAt); err != nil {
						t.Fatal(err)
					}
					handled, changed, err := repository.ContinueCurrentArtistCalculationForWake(
						deliverydiagnostic.WithExecutionStamp(ctx, stamp), client, runID, wakeID, 1)
					if err != nil || !handled || !changed {
						t.Fatalf("expire artist wake: handled=%t changed=%t err=%v", handled, changed, err)
					}
					assertMatchingTerminalDiagnostic(t, ctx, db, runID, wakeID, stamp.AttemptedAt, "retry_window_expired")
					return
				}
				writeCard("before first dispatch", 2)
				// Lost wake: process catch-up rediscovers the registration even
				// after River prunes its row, and dispatches from current cards.
				exec(`DELETE FROM river_job WHERE id=?`, wakeID)
				if err := repository.RecoverMatchingRuntime(ctx, client); err != nil {
					t.Fatal(err)
				}
				runWake(jobFor(wakeKind, "waiting_provider"))
				jobID := jobFor(computeKind, "evaluation_queued")
				removeCard()
				exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID)
				compute(jobID, 1)
				wakeID = jobFor(wakeKind, "waiting_provider")
				compute(jobID, 1) // replay of the consumed delivery is a no-op
				if replayID := jobFor(wakeKind, "waiting_provider"); replayID != wakeID {
					t.Fatalf("replayed delivery replaced wake %d with %d", wakeID, replayID)
				}
				writeCard("before second dispatch", 3)
				var beforeDeliveries, beforeConsumed, beforeWakes int
				if err := db.NewRaw(`SELECT count(*), count(*) FILTER (WHERE consumed_at IS NOT NULL),
					(SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?)
					FROM matching_delivery WHERE run_id=?`, wakeKind, runID.String(), runID).
					Scan(ctx, &beforeDeliveries, &beforeConsumed, &beforeWakes); err != nil {
					t.Fatal(err)
				}
				hook := &currentArtistWakeGenerationHook{db: db.DB, runID: runID, enabled: true}
				db.AddQueryHook(hook)
				runWake(wakeID)
				hook.enabled = false
				if hook.err != nil || hook.seen < 2 {
					t.Fatalf("generation intervention: phase observations=%d err=%v", hook.seen, hook.err)
				}
				var afterDeliveries, afterConsumed, afterWakes int
				if err := db.NewRaw(`SELECT count(*), count(*) FILTER (WHERE consumed_at IS NOT NULL),
					(SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?)
					FROM matching_delivery WHERE run_id=?`, wakeKind, runID.String(), runID).
					Scan(ctx, &afterDeliveries, &afterConsumed, &afterWakes); err != nil {
					t.Fatal(err)
				}
				if afterDeliveries != beforeDeliveries+1 || afterConsumed != beforeConsumed+1 || afterWakes != beforeWakes {
					t.Fatalf("retry changed deliveries/consumptions/wakes %d/%d/%d -> %d/%d/%d",
						beforeDeliveries, beforeConsumed, beforeWakes, afterDeliveries, afterConsumed, afterWakes)
				}
				// The inputs are allowed to change between queueing and start.
				writeCard("at actual worker start", 4)
			}
			jobID := jobFor(computeKind, "evaluation_queued")
			var displacedHash, expectedHash string
			if tt.inputDrift {
				driftingWorker := jobs.NewCurrentArtistCalculationWorker(driftingCurrentArtistPublisher{
					SetupManagerRepository: repository,
					beforePublish: func(start persistence.CurrentArtistCalculationStart) {
						displacedHash = start.Witness.TargetSHA256
						exec(`UPDATE media_metadata_result
							SET observed_tags=observed_tags || '{"ALBUM":["changed comparison tag"]}'::jsonb`)
					},
				}, client, service.NewOperations(repository))
				exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID)
				if err := driftingWorker.Work(ctx, &river.Job[persistence.CurrentArtistCalculationJobArgs]{
					JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1},
					Args:   persistence.CurrentArtistCalculationJobArgs{OperationID: runID},
				}); err != nil {
					t.Fatal(err)
				}
				var stalePublished bool
				if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM incoming_match_evaluation WHERE group_id=?)`,
					fixture.group.ID).Scan(ctx, &stalePublished); err != nil || stalePublished {
					t.Fatalf("displaced calculation published: published=%v err=%v", stalePublished, err)
				}
				live, err := repository.ReadCurrentArtistCalculationStart(ctx, fixture.group.ID, releases)
				if err != nil {
					t.Fatal(err)
				}
				expectedHash = live.Witness.TargetSHA256
				if displacedHash == "" || expectedHash == displacedHash {
					t.Fatalf("effective target did not change: start=%q live=%q", displacedHash, expectedHash)
				}
				runWake(jobFor(wakeKind, "waiting_provider"))
				nextJobID := jobFor(computeKind, "evaluation_queued")
				if nextJobID == jobID {
					t.Fatal("dispatcher reused the displaced calculation")
				}
				jobID = nextJobID
			}
			if tt.failedState != "" {
				wantRemainingJobs := 1
				if tt.failedState == "pruned" {
					for i := range 2 {
						if i == 1 {
							jobID = jobFor(wakeKind, "waiting_provider")
						}
						exec(`DELETE FROM river_job WHERE id=?`, jobID)
						if err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, jobID); err != nil {
							t.Fatal(err)
						}
					}
					wantRemainingJobs = 0
				} else {
					flaky := jobs.NewCurrentArtistCalculationWorker(failingCurrentArtistPublisher{repository}, client, service.NewOperations(repository))
					for attempt := 1; attempt <= 2; attempt++ {
						exec(`UPDATE river_job SET state='running',attempt=?,max_attempts=2 WHERE id=?`, attempt, jobID)
						err := flaky.Work(ctx, &river.Job[persistence.CurrentArtistCalculationJobArgs]{
							JobRow: &rivertype.JobRow{ID: jobID, Attempt: attempt},
							Args:   persistence.CurrentArtistCalculationJobArgs{OperationID: runID},
						})
						if !errors.Is(err, errCurrentArtistTestPublication) {
							t.Fatalf("worker hid persistent failure on attempt %d: %v", attempt, err)
						}
					}
					exec(`UPDATE river_job SET state=?,finalized_at=now() WHERE id=?`, tt.failedState, jobID)
				}
				for range 2 {
					if err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, jobID); err != nil {
						t.Fatal(err)
					}
					if err := repository.RecoverMatchingRuntime(ctx, client); err != nil {
						t.Fatal(err)
					}
				}
				var computeCount int
				if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?`,
					computeKind, runID.String()).Scan(ctx, &computeCount); err != nil || computeCount != wantRemainingJobs {
					t.Fatalf("terminal recovery inserted more compute deliveries: count=%d want=%d err=%v", computeCount, wantRemainingJobs, err)
				}
				failed, err := repository.GetOperation(ctx, runID)
				if err != nil || failed.State != "failed" || failed.SafeError == nil || failed.RiverJobID == nil || *failed.RiverJobID != jobID {
					t.Fatalf("terminal recovery did not settle the same operation: %+v err=%v", failed, err)
				}
				retried, err := repository.RetryMatchingEvaluationOperationAndEnqueue(ctx, runID, client, persistence.MatchingEvaluationWakeArgs{OperationID: runID}, nil)
				if err != nil || retried.ID != runID || retried.Attempt != failed.Attempt+1 {
					t.Fatalf("explicit retry did not retain the operation: %+v err=%v", retried, err)
				}
				runWake(jobFor(wakeKind, "waiting_provider"))
				jobID = jobFor(computeKind, "evaluation_queued")
			}
			exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID)
			compute(jobID, 1)
			compute(jobID, 1)
			header, _ := mustIncomingMatchResult(t, ctx, persistence.NewIncomingMatchCandidateRepository(db), fixture.group.ID)
			if header.TargetRunID != runID || header.ResultKind != persistence.MatchingArtistCurrentResultKind ||
				header.CurrentArtistInput == nil || !reflect.DeepEqual(header.CurrentArtistInput.ReleaseIDs, releases) {
				t.Fatalf("unexpected result for logical selection %v: %#v", releases, header)
			}
			if tt.inputDrift && header.CurrentArtistInput.TargetSHA256 != expectedHash {
				t.Fatalf("worker published target hash %q, want current %q", header.CurrentArtistInput.TargetSHA256, expectedHash)
			}
			var shortlistOnly bool
			if err := db.NewRaw(`SELECT bool_and(input=jsonb_build_object('release_ids',?::jsonb) AND response_provenance='[]'::jsonb)
				FROM matching_acquisition_phase WHERE run_id=? AND phase=?`,
				string(ranked), runID, persistence.MatchingAcquisitionCurrentArtistCalculation).Scan(ctx, &shortlistOnly); err != nil || !shortlistOnly {
				t.Fatalf("current phase persisted more than the logical shortlist: %v", err)
			}
		})
	}
}
