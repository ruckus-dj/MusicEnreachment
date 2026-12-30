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
	"github.com/jackc/pgx/v5/pgconn"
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
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	// All writes target the new run and job. Use the unique job ID as the target generation within the shared group.
	fixture := newIncomingMatchFixture(t, t.Context(), db)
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
					grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,
					state,execution_epoch,current_river_job_id)
					VALUES (?,?,?,?,'{"mode":"automatic"}',?,?,?,?,'queued',1,?)`,
					runID, runID, runID.String(), make([]byte, 32), fixture.groupingEpoch, fixture.groupingEpoch,
					fixture.source, evaluation.Provider.ConfigurationIdentity, jobID)
				exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
					VALUES (?,?,'not a current input',?)`, runID, fixture.group.ID, jobID)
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
				delivery, err := persistence.NewSetupManagerRepository(db.WithQueryHook(hook)).ClaimCurrentArtistCalculationDelivery(ctx, runID, jobID, 1)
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
					checkRejected := func() {
						t.Helper()
						got, err := repo.ClaimCurrentArtistCalculationDelivery(deliverydiagnostic.WithExecutionStamp(ctx, stamp), runID, jobID, 1)
						if err != nil || got != nil {
							t.Fatalf("reclaimed calculation at %v: got=%+v err=%v", stamp.AttemptedAt, got, err)
						}
					}
					checkRejected()
					exec(`UPDATE river_job SET attempted_at=? WHERE id=?`, start.Add(time.Second), jobID)
					checkRejected()
					// The old epoch still matches, but the River execution changed.
					changed, err := repo.SettleCurrentArtistCalculationWithoutResult(ctx, openScanEnqueueRiver(t, db),
						runID, jobID, *delivery, persistence.ErrCurrentArtistCalculationInputsChanged, true)
					if err != nil || changed {
						t.Fatalf("old calculation parked a restarted job: changed=%v err=%v", changed, err)
					}
					stamp.AttemptedAt = start.Add(time.Second)
					checkRejected()
				}
			})
		}
	}
}

type currentArtistWakeGenerationHook struct {
	afterScope func()
	db         *sql.DB
	runID      uuid.UUID
	jobID      int64
	mutation   string
	writes     int
	enabled    bool
	seen       int
	err        error
}

func (*currentArtistWakeGenerationHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *currentArtistWakeGenerationHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if hook.afterScope != nil && event.Err == nil && strings.Contains(event.Query, "incoming_group_location_execution") {
		change := hook.afterScope
		hook.afterScope = nil
		change()
	}
	if event.Err == nil && strings.HasPrefix(strings.TrimSpace(event.Query), "INSERT INTO incoming_match_evaluation\n") {
		hook.writes++
	}
	anchor := "SELECT target.group_id, phase.phase, phase.revision, phase.input, phase.output"
	if hook.mutation == "recovery cursor" {
		anchor = "SELECT run.id AS run_id, operation.attempt AS operation_attempt"
	}
	if !hook.enabled || event.Err != nil || !strings.Contains(event.Query, anchor) {
		return
	}
	hook.seen++
	limit := 1
	if hook.mutation == "generation exhaustion" {
		limit = 3
	}
	if hook.seen > limit || hook.mutation == "observe" {
		return
	}
	// This must commit independently after the observation and before the route
	// claim. The timeout makes an unintended row lock fail instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	query := `UPDATE matching_run SET provider_wake_generation=provider_wake_generation+1 WHERE id=$1 AND $2::bigint IS NOT NULL`
	switch hook.mutation {
	case "start":
		query = `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=$2 AND $1::uuid IS NOT NULL`
	case "consumed":
		query = `UPDATE matching_delivery SET consumed_at=clock_timestamp() WHERE run_id=$1 AND river_job_id=$2`
	case "recovery cursor":
		query = `WITH advanced AS (
			UPDATE matching_acquisition SET revision=revision+1 WHERE run_id=$1 AND $2::bigint IS NOT NULL
			RETURNING run_id,revision)
			INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			SELECT a.run_id,a.revision,p.phase,p.input,p.output,p.response_provenance
			FROM advanced a JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision-1`
	}
	result, err := hook.db.ExecContext(ctx, query, hook.runID, hook.jobID)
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

// Observe the real reservation and the completed scorer separately. A
// resume enters the publisher without either of them.
type artistScoreObserver struct {
	*persistence.SetupManagerRepository
	t              *testing.T
	group          uuid.UUID
	beforePublish  func()
	indeterminate  bool
	key            string
	job, order     int64
	reserved, done int
	resumes        int
}

func (o *artistScoreObserver) ReserveAutomaticScore(ctx context.Context, group uuid.UUID, key string, job int64) error {
	if err := o.SetupManagerRepository.ReserveAutomaticScore(ctx, group, key, job); err != nil {
		return err
	}
	if group != o.group || key == "" || job == o.job || o.done != o.reserved {
		o.t.Fatal("unexpected artist score reservation")
	}
	o.key, o.job = key, job
	o.reserved++
	return nil
}

func (o *artistScoreObserver) PublishCurrentArtistCalculationForDelivery(
	ctx context.Context, runID uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim,
	start persistence.CurrentArtistCalculationStart, result persistence.CurrentArtistCalculationResult,
) (bool, error) {
	if result.Scored != nil {
		if o.reserved != o.done+1 || o.job != jobID || result.Scored.Key != o.key || start.Order <= o.order ||
			len(start.Projection.Releases) != 1 || !start.Projection.Releases[0].Complete || len(start.Projection.Releases[0].Tracks) == 0 {
			o.t.Fatal("expected a complete scored layout for this reservation")
		}
		o.order = start.Order
		o.done++
		if o.done == 1 {
			o.beforePublish()
		}
	} else {
		if o.done != 1 || jobID == o.job || start.Order != o.order || start.Publication == nil || start.Publication.Delivery.PendingOrder != o.order {
			o.t.Fatal("resume lost the original calculation order")
		}
		o.resumes++
		if o.indeterminate && o.resumes == 1 {
			// Exercise the real key projection with a conflicting duplicate
			// without replacing the fixture's persisted grouping.
			rebuild := start.Publication.Rebuild
			start.Publication.Rebuild = func(ctx context.Context, input persistence.CurrentArtistCalculationInput, version int, saved persistence.ArtistScoreDecision) (persistence.CurrentArtistCalculationResult, string, error) {
				duplicate := input.ScoringCaptures[0]
				duplicate.WorkID, duplicate.LocationID, duplicate.Fingerprint = uuid.New(), uuid.New(), new("another")
				duplicate.FingerprintResultID = nil
				duplicate.RelativePath = "copy/another.flac"
				input.ScoringCaptures = append(input.ScoringCaptures, duplicate)
				return rebuild(ctx, input, version, saved)
			}
		}
	}
	return o.SetupManagerRepository.PublishCurrentArtistCalculationForDelivery(ctx, runID, attempt, jobID, claim, start, result)
}

func TestCurrentArtistCalculationDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	shared := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, t.Context(), shared)
	if _, err := shared.ExecContext(t.Context(), `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name        string
		empty       bool
		failedState string
		inputDrift  bool
		expiredWait bool
		race        string
		post        string
	}{
		{name: "missing inputs park and recover using the same operation", post: "reuse"},
		{name: "scope replaced before grouping lock at publication and wake", post: "scope"},
		{name: "dirty and indeterminate inputs retain the original score", post: "uncertain"},
		{name: "pending score displaced by a changed competitor input", post: "drift"},
		{name: "pending publication rollback then cancellation and retry", post: "rollback", failedState: "cancelled"},
		{name: "pending score expires with missing recording", post: "expiry"},
		{name: "wake start changes after observation", race: "start"},
		{name: "wake consumed after observation", race: "consumed"},
		{name: "wake snoozes after three generation changes then dispatches", race: "generation exhaustion"},
		{name: "expired input wait records a terminal matching diagnostic", expiredWait: true},
		{name: "explicit empty shortlist computes without cards", empty: true},
		{name: "discarded compute settles until explicit retry", empty: true, failedState: "discarded"},
		{name: "cancelled compute settles until explicit retry", empty: true, failedState: "cancelled"},
		{name: "pruned compute settles until explicit retry", empty: true, failedState: "pruned"},
		{name: "unconsumed completed compute requires retry", empty: true, failedState: "completed"},
		{name: "changed effective values replace rather than replay the calculation", empty: true, inputDrift: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			hook := &currentArtistWakeGenerationHook{}
			db := shared.WithQueryHook(hook)
			repository := persistence.NewSetupManagerRepository(db)
			client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
			if err != nil {
				t.Fatal(err)
			}
			worker := jobs.NewCurrentArtistCalculationWorker(repository, client, service.NewOperations(repository))
			wakeWorker := jobs.NewMatchingEvaluationWorker(repository, &service.MatchingEvaluationService{}, service.NewOperations(repository)).
				WithAcquisition(service.NewMatchingAcquisitionService(repository, nil, client))
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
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
			// Recovery scans all runs. Retire this case's deliveries and
			// result before reusing the captured source and group.
			defer func() {
				exec(`DELETE FROM incoming_match_evaluation WHERE group_id=?;
					DELETE FROM scan_pipeline_match_review WHERE run_id=?;
					DELETE FROM scan_pipeline_operation_end WHERE operation_id=?;
					DELETE FROM matching_apply_request WHERE parent_run_id=?;
					DELETE FROM matching_run WHERE id=?;
					DELETE FROM operation WHERE id=?;
					DELETE FROM river_job WHERE args->>'operation_id'=?`,
					fixture.group.ID, runID, runID, runID, runID, runID, runID.String())
			}()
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
				grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,
				state,execution_epoch,current_river_job_id,active_river_job_id,active_river_attempt,active_execution_epoch)
				VALUES (?,?,?,?,'{"mode":"automatic"}',?,?,?,?,'running',1,?,?,1,1)`,
				runID, runID, runID.String(), make([]byte, 32), fixture.groupingEpoch, fixture.groupingEpoch,
				fixture.source, evaluation.Provider.ConfigurationIdentity, hydrationID, hydrationID)
			exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
				VALUES (?,?,'not a current input',1)`, runID, fixture.group.ID)
			exec(`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id)
				VALUES (?,1,?) ON CONFLICT(group_id) DO UPDATE SET high_water=1,current_run_id=EXCLUDED.current_run_id,
					committed_current_artist_order=0`,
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
			fastStart := tt.post != "" && tt.post != "reuse"
			if fastStart {
				writeCard("at actual worker start", 4)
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
			expire := func(wakeID int64) {
				t.Helper()
				// Move the persisted deadline into the past without sleeping.
				if _, err := db.NewRaw(`UPDATE matching_acquisition_phase phase
					SET output=phase.output || jsonb_build_object('reconsider_until', now()-interval '1 minute')
					FROM matching_acquisition acquisition WHERE phase.run_id=acquisition.run_id
					AND phase.revision=acquisition.revision AND acquisition.run_id=?`, runID).Exec(ctx); err != nil {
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
			}
			if !tt.empty && !fastStart {
				wakeID := jobFor(wakeKind, "waiting_provider")
				if tt.expiredWait {
					expire(wakeID)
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
				if tt.race == "" {
					// An expedited wake can arrive before all inputs are ready.
					// Retrying its observation may consume only that extra wake.
					var extra int64
					if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
						VALUES (?,?,jsonb_build_object('operation_id',?::text),'running',1,now()) RETURNING id`,
						wakeKind, persistence.MatchingLocalQueue, runID).Scan(ctx, &extra); err != nil {
						t.Fatal(err)
					}
					exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, runID, extra)
					// Keep the new generation invisible through the initial read.
					// Even a final ordinary SELECT would miss this settlement.
					writer, err := db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = writer.Rollback() }()
					var pid int
					if err := writer.NewRaw(`UPDATE matching_run SET provider_wake_generation=provider_wake_generation+1
						WHERE id=? RETURNING pg_backend_pid()`, runID).Scan(ctx, &pid); err != nil {
						t.Fatal(err)
					}
					*hook = currentArtistWakeGenerationHook{db: db.DB, runID: runID, jobID: extra, enabled: true, mutation: "observe"}
					bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
					defer cancel()
					done := make(chan error, 1)
					go func() {
						handled, _, err := repository.ContinueCurrentArtistCalculationForWake(bounded, client, runID, extra, 1)
						if err == nil && !handled {
							err = errors.New("extra wake not handled")
						}
						done <- err
					}()
					for {
						var waiting bool
						if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))
							AND query ILIKE '%UPDATE matching_run%')`, pid).Scan(bounded, &waiting); err != nil {
							t.Fatal(err)
						}
						if waiting {
							break
						}
						select {
						case err := <-done:
							t.Fatalf("extra wake acknowledged before generation committed: %v", err)
						case <-time.After(10 * time.Millisecond):
						}
					}
					if err := writer.Commit(); err != nil {
						t.Fatal(err)
					}
					err = <-done
					hook.enabled = false
					if err != nil || hook.seen != 2 {
						t.Fatalf("extra wake: observations=%d err=%v", hook.seen, err)
					}
					var exact bool
					if err := db.NewRaw(`SELECT count(*)=2 AND bool_and((consumed_at IS NOT NULL)=(river_job_id=?))
						FROM matching_delivery WHERE run_id=? AND river_job_id IN (?,?)`, extra, runID, extra, wakeID).
						Scan(ctx, &exact); err != nil || !exact || jobFor(wakeKind, "waiting_provider") != wakeID {
						t.Fatalf("extra wake displaced original: exact=%t err=%v", exact, err)
					}
				}
				writeCard("before second dispatch", 3)
				var beforeDeliveries, beforeConsumed, beforeWakes, beforePhases, beforeJobs int
				if err := db.NewRaw(`SELECT count(*), count(*) FILTER (WHERE consumed_at IS NOT NULL),
					(SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?),
					(SELECT count(*) FROM matching_acquisition_phase WHERE run_id=?),
					(SELECT count(*) FROM river_job WHERE args->>'operation_id'=?)
					FROM matching_delivery WHERE run_id=?`, wakeKind, runID.String(), runID, runID.String(), runID).
					Scan(ctx, &beforeDeliveries, &beforeConsumed, &beforeWakes, &beforePhases, &beforeJobs); err != nil {
					t.Fatal(err)
				}
				stamp := deliverydiagnostic.ExecutionStamp{JobID: wakeID, Attempt: 1}
				if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
					WHERE id=? RETURNING attempted_at`, wakeID).Scan(ctx, &stamp.AttemptedAt); err != nil {
					t.Fatal(err)
				}
				*hook = currentArtistWakeGenerationHook{db: db.DB, runID: runID, jobID: wakeID, mutation: tt.race, enabled: true}
				wakeJob := &river.Job[service.MatchingEvaluationOperationArgs]{
					JobRow: &rivertype.JobRow{ID: wakeID, Attempt: 1},
					Args:   service.MatchingEvaluationOperationArgs{OperationID: runID},
				}
				err := wakeWorker.Work(deliverydiagnostic.WithExecutionStamp(ctx, stamp), wakeJob)
				hook.enabled = false
				if tt.race == "generation exhaustion" {
					var snooze *river.JobSnoozeError
					if !errors.As(err, &snooze) || hook.err != nil || hook.seen != 3 {
						t.Fatalf("exhausted wake: observations=%d hook err=%v worker err=%v; want snooze", hook.seen, hook.err, err)
					}
					var untouched bool
					if err := db.NewRaw(`SELECT EXISTS (
						SELECT 1 FROM matching_run r JOIN operation op ON op.id=r.id
						JOIN matching_delivery d ON d.run_id=r.id AND d.river_job_id=r.current_river_job_id
						JOIN river_job j ON j.id=d.river_job_id
						WHERE r.id=? AND op.river_job_id=? AND op.attempt=1 AND op.state='queued' AND op.stage='waiting_provider'
						AND r.state='waiting_provider' AND r.active_river_job_id IS NULL
						AND d.consumed_at IS NULL AND d.claimed_execution_epoch IS NULL
						AND NOT jsonb_exists(j.metadata, 'melotrove_matching_consumed'))`, runID, wakeID).Scan(ctx, &untouched); err != nil || !untouched {
						t.Fatalf("snoozed wake changed owner or registration: untouched=%t err=%v", untouched, err)
					}
					// River reuses the same attempt number after a snooze but
					// gives the next execution its own attempted_at.
					staleStamp := stamp
					if err := db.NewRaw(`UPDATE river_job SET attempted_at=attempted_at+interval '1 second'
						WHERE id=? RETURNING attempted_at`, wakeID).Scan(ctx, &stamp.AttemptedAt); err != nil {
						t.Fatal(err)
					}
					if err := wakeWorker.Work(deliverydiagnostic.WithExecutionStamp(ctx, staleStamp), wakeJob); err != nil {
						t.Fatalf("replay of snoozed execution: %v", err)
					}
					if jobFor(wakeKind, "waiting_provider") != wakeID {
						t.Fatal("snoozed execution displaced the wake")
					}
					err = wakeWorker.Work(deliverydiagnostic.WithExecutionStamp(ctx, stamp), wakeJob)
				}
				if err != nil || hook.err != nil || hook.seen < 1 || tt.race == "" && hook.seen < 2 {
					t.Fatalf("route intervention: phase observations=%d hook err=%v worker err=%v", hook.seen, hook.err, err)
				}
				var afterDeliveries, afterConsumed, afterWakes, afterPhases, afterJobs int
				if err := db.NewRaw(`SELECT count(*), count(*) FILTER (WHERE consumed_at IS NOT NULL),
					(SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?),
					(SELECT count(*) FROM matching_acquisition_phase WHERE run_id=?),
					(SELECT count(*) FROM river_job WHERE args->>'operation_id'=?)
					FROM matching_delivery WHERE run_id=?`, wakeKind, runID.String(), runID, runID.String(), runID).
					Scan(ctx, &afterDeliveries, &afterConsumed, &afterWakes, &afterPhases, &afterJobs); err != nil {
					t.Fatal(err)
				}
				if tt.race == "start" || tt.race == "consumed" {
					wantConsumed := beforeConsumed
					if tt.race == "consumed" {
						wantConsumed++
					}
					if afterDeliveries != beforeDeliveries || afterConsumed != wantConsumed || afterWakes != beforeWakes ||
						afterPhases != beforePhases || afterJobs != beforeJobs || jobFor(wakeKind, "waiting_provider") != wakeID {
						t.Fatalf("stale wake left partial dispatch: deliveries=%d/%d consumed=%d/%d wakes=%d/%d phases=%d/%d jobs=%d/%d",
							beforeDeliveries, afterDeliveries, beforeConsumed, afterConsumed, beforeWakes, afterWakes,
							beforePhases, afterPhases, beforeJobs, afterJobs)
					}
					return
				}
				if afterDeliveries != beforeDeliveries+1 || afterConsumed != beforeConsumed+1 || afterWakes != beforeWakes {
					t.Fatalf("retry changed deliveries/consumptions/wakes %d/%d/%d -> %d/%d/%d",
						beforeDeliveries, beforeConsumed, beforeWakes, afterDeliveries, afterConsumed, afterWakes)
				}
				if err := wakeWorker.Work(deliverydiagnostic.WithExecutionStamp(ctx, stamp), &river.Job[service.MatchingEvaluationOperationArgs]{
					JobRow: &rivertype.JobRow{ID: wakeID, Attempt: 1},
					Args:   service.MatchingEvaluationOperationArgs{OperationID: runID},
				}); err != nil {
					t.Fatalf("replay wake: %v", err)
				}
				var replayDeliveries, replayConsumed, replayJobs, replayPhases int
				if err := db.NewRaw(`SELECT count(*), count(*) FILTER (WHERE consumed_at IS NOT NULL),
					(SELECT count(*) FROM river_job WHERE args->>'operation_id'=?),
					(SELECT count(*) FROM matching_acquisition_phase WHERE run_id=?)
					FROM matching_delivery WHERE run_id=?`, runID.String(), runID, runID).
					Scan(ctx, &replayDeliveries, &replayConsumed, &replayJobs, &replayPhases); err != nil {
					t.Fatal(err)
				}
				if replayDeliveries != afterDeliveries || replayConsumed != afterConsumed || replayJobs != afterJobs || replayPhases != afterPhases {
					t.Fatalf("replayed wake changed deliveries/consumptions/jobs/phases: %d/%d/%d/%d -> %d/%d/%d/%d",
						afterDeliveries, afterConsumed, afterJobs, afterPhases, replayDeliveries, replayConsumed, replayJobs, replayPhases)
				}
				// The inputs are allowed to change between queueing and start.
				writeCard("at actual worker start", 4)
			}
			jobID := jobFor(computeKind, "evaluation_queued")
			var observer *artistScoreObserver
			var firstKey string
			var before int
			// Check the parked owner, not just the incoming River job. A
			// rollback must restore both the decision and its exact veto.
			assertOwner := func(owner int64, state string, pending bool, displacements int) {
				t.Helper()
				var exact bool
				var key string
				err := db.NewRaw(`SELECT r.current_river_job_id=? AND op.river_job_id=r.current_river_job_id AND r.state=?
					AND COALESCE((p.output->>'input_displacements')::int,0)=?
					AND CASE WHEN ? THEN
						(r.pending_artist_decision->>'phase_revision')::bigint=a.revision
						AND (r.pending_artist_decision->>'calculation_order')::bigint=?
						AND g.blocked_mb_scores=jsonb_build_object(r.pending_artist_decision->>'automatic_score_key',r.current_river_job_id)
					ELSE r.pending_artist_decision IS NULL AND g.blocked_mb_scores='{}'::jsonb END
					AND (SELECT count(*) FROM matching_delivery WHERE run_id=r.id AND consumed_at IS NULL)=
						CASE WHEN r.state IN ('failed','succeeded') THEN 0 ELSE 1 END
					AND (r.state IN ('failed','succeeded') OR EXISTS (SELECT 1 FROM matching_delivery d
						WHERE d.run_id=r.id AND d.operation_attempt=op.attempt AND d.river_job_id=r.current_river_job_id AND d.consumed_at IS NULL))
					AND NOT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE parent_run_id=r.id)
					AND NOT EXISTS (SELECT 1 FROM river_job WHERE queue=?)
					AND NOT EXISTS (SELECT 1 FROM provider_musicbrainz_delivery)
					AND (SELECT count(*) FROM incoming_match_evaluation WHERE group_id=g.group_id)=
						CASE WHEN r.state='succeeded' THEN 1 ELSE 0 END,
					COALESCE(r.pending_artist_decision->>'automatic_score_key','')
					FROM matching_run r JOIN operation op ON op.id=r.id JOIN matching_acquisition a ON a.run_id=r.id
					JOIN matching_acquisition_phase p ON p.run_id=r.id AND p.revision=a.revision
					JOIN incoming_matching_generation g ON g.group_id=? WHERE r.id=?`,
					owner, state, displacements, pending, observer.order, persistence.MusicBrainzFetchQueue, fixture.group.ID, runID).
					Scan(ctx, &exact, &key)
				if err != nil || !exact || pending && key != observer.key {
					t.Fatalf("artist ownership, reservation, publication or provider work at %s: %v", state, err)
				}
			}
			if tt.post != "" {
				observer = &artistScoreObserver{SetupManagerRepository: repository, t: t, group: fixture.group.ID, beforePublish: removeCard}
				if tt.post == "scope" {
					// The execution view falls back to location_id when the
					// grouped file version no longer matches the current work.
					observer.beforePublish = func() {
						hook.afterScope = func() {
							exec(`UPDATE incoming_group_member_location SET size_bytes=size_bytes+1 WHERE group_id=?`, fixture.group.ID)
						}
					}
					defer exec(`UPDATE incoming_group_member_location m SET size_bytes=l.size_bytes
						FROM source_location l WHERE m.group_id=? AND m.location_id=l.id`, fixture.group.ID)
				}
				if tt.post == "uncertain" {
					observer.indeterminate = true
					observer.beforePublish = func() { exec(`UPDATE incoming_grouping_state SET needs_refresh=true WHERE singleton`) }
					defer exec(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`)
				}
				worker = jobs.NewCurrentArtistCalculationWorker(observer, client, service.NewOperations(repository))
				var deadline string
				if err := db.NewRaw(`SELECT COALESCE((p.output->>'input_displacements')::int,0),COALESCE(p.output->>'reconsider_until','')
					FROM matching_acquisition a JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision
					WHERE a.run_id=?`, runID).Scan(ctx, &before, &deadline); err != nil {
					t.Fatal(err)
				}
				original := jobID
				exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, original)
				compute(original, 1)
				firstKey = observer.key
				wakeID := jobFor(wakeKind, "waiting_provider")
				var exact bool
				if err := db.NewRaw(`SELECT j.queue=? AND j.state IN ('available','scheduled') AND j.scheduled_at<=clock_timestamp()
					AND d.consumed_at IS NOT NULL AND op.attempt=1 AND op.state='queued'
					AND p.output->>'reconsider_until' IS NOT NULL AND (?='' OR p.output->>'reconsider_until'=?)
					FROM operation op JOIN river_job j ON j.id=op.river_job_id JOIN matching_delivery d ON d.run_id=op.id
					JOIN matching_acquisition a ON a.run_id=op.id JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision
					WHERE op.id=? AND d.river_job_id=?`, persistence.MatchingLocalQueue, deadline, deadline, runID, original).
					Scan(ctx, &exact); err != nil || !exact || observer.done != 1 || observer.reserved != 1 || hook.writes != 0 {
					t.Fatalf("incomplete input did not park a completed score on an immediate wake: %v", err)
				}
				assertOwner(wakeID, "waiting_provider", true, before)
				if tt.post == "scope" {
					if hook.afterScope != nil {
						t.Fatal("publication did not observe the source replacement")
					}
					hook.afterScope = func() {
						exec(`UPDATE incoming_group_member_location SET size_bytes=size_bytes-1 WHERE group_id=?`, fixture.group.ID)
					}
					runWake(wakeID)
					next := jobFor(wakeKind, "waiting_provider")
					if hook.afterScope != nil || next == wakeID {
						t.Fatal("wake did not defer the unfenced membership")
					}
					wakeID = next
					assertOwner(wakeID, "waiting_provider", true, before)
				}
				if tt.post == "expiry" {
					expire(wakeID)
					assertOwner(wakeID, "failed", false, before)
					return
				}
				if tt.post == "uncertain" {
					runWake(wakeID) // Still dirty at dispatch.
					wakeID = jobFor(wakeKind, "waiting_provider")
					assertOwner(wakeID, "waiting_provider", true, before)
					exec(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`)
					func() {
						exec(`DELETE FROM app_setting WHERE setting_name='musicbrainz_base_url'`)
						defer exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_base_url','https://musicbrainz.example')`)
						runWake(wakeID)
					}()
					wakeID = jobFor(wakeKind, "waiting_provider")
					assertOwner(wakeID, "waiting_provider", true, before)
				}
				writeCard("at actual worker start", 5)
				runWake(wakeID)
				jobID = jobFor(computeKind, "evaluation_queued")
				if jobID == original || jobID == wakeID {
					t.Fatal("expected a fresh compute owner")
				}
				compute(original, 1)
				assertOwner(jobID, "queued", true, before)
				switch tt.post {
				case "uncertain":
					exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID)
					compute(jobID, 1)
					wakeID = jobFor(wakeKind, "waiting_provider")
					assertOwner(wakeID, "waiting_provider", true, before)
					var delayed bool
					if err := db.NewRaw(`SELECT j.scheduled_at>clock_timestamp() AND
						j.scheduled_at<=(p.output->>'reconsider_until')::timestamptz
						FROM river_job j JOIN matching_acquisition a ON a.run_id=?
						JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision
						WHERE j.id=?`, runID, wakeID).Scan(ctx, &delayed); err != nil || !delayed {
						t.Fatalf("indeterminate projection did not defer within deadline: %v", err)
					}
					runWake(wakeID)
					jobID = jobFor(computeKind, "evaluation_queued")
				case "reuse":
					// Raw review evidence changes while the D projection stays fixed.
					exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"GENRE":["post-score"]}'::jsonb`)
					defer exec(`UPDATE media_metadata_result SET observed_tags=observed_tags-'GENRE'`)
				case "drift":
					exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["different"]}'::jsonb`)
					defer exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["Fixture Album"]}'::jsonb`)
					exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID)
					compute(jobID, 1)
					wakeID = jobFor(wakeKind, "waiting_provider")
					assertOwner(wakeID, "waiting_provider", false, before+1)
					if observer.done != 1 || observer.reserved != 1 || observer.resumes != 1 {
						t.Fatal("drift scored before redispatch")
					}
					runWake(wakeID)
					jobID = jobFor(computeKind, "evaluation_queued")
				}
			}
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
				live, err := repository.ReadCurrentArtistCalculationStart(ctx, uuid.Nil, fixture.group.ID, releases)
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
					exec(`DELETE FROM river_job WHERE id=?`, jobID)
					wantRemainingJobs = 0
				} else {
					flaky := jobs.NewCurrentArtistCalculationWorker(failingCurrentArtistPublisher{repository}, client, service.NewOperations(repository))
					if tt.post == "rollback" {
						// Fail the real INSERT after clearing pending and its reservation.
						exec(`ALTER TABLE incoming_match_evaluation ADD CONSTRAINT reject_artist_insert CHECK (false) NOT VALID`)
						flaky = worker
						wantRemainingJobs++
					}
					var maxAttempts int
					if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=? RETURNING max_attempts`, jobID).Scan(ctx, &maxAttempts); err != nil || maxAttempts != 1 {
						t.Fatalf("local artist calculation max_attempts=%d err=%v", maxAttempts, err)
					}
					err := flaky.Work(ctx, &river.Job[persistence.CurrentArtistCalculationJobArgs]{
						JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1, MaxAttempts: maxAttempts},
						Args:   persistence.CurrentArtistCalculationJobArgs{OperationID: runID},
					})
					if tt.post == "rollback" {
						exec(`ALTER TABLE incoming_match_evaluation DROP CONSTRAINT reject_artist_insert`)
						var sqlErr *pgconn.PgError
						if !errors.As(err, &sqlErr) || sqlErr.Code != "23514" || sqlErr.ConstraintName != "reject_artist_insert" {
							t.Fatal("expected the injected evaluation write failure")
						}
						assertOwner(jobID, "running", true, before)
					} else if !errors.Is(err, errCurrentArtistTestPublication) {
						t.Fatalf("worker hid persistent failure: %v", err)
					}
					exec(`UPDATE river_job SET state=?,finalized_at=now() WHERE id=?`, tt.failedState, jobID)
					if tt.failedState == "cancelled" {
						// A new provider wake cannot invalidate a terminal
						// recovery decision that reads no live inputs.
						*hook = currentArtistWakeGenerationHook{db: db.DB, runID: runID, jobID: jobID, enabled: true}
						err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, jobID)
						hook.enabled = false
						op, readErr := repository.GetOperation(ctx, runID)
						if err != nil || readErr != nil || op == nil || op.State != "failed" || hook.err != nil || hook.seen != 1 {
							t.Fatalf("recovery after wake: op=%+v observed=%d writer=%v recovery=%v read=%v", op, hook.seen, hook.err, err, readErr)
						}
					}
					if tt.failedState == "discarded" {
						*hook = currentArtistWakeGenerationHook{db: db.DB, runID: runID, jobID: jobID, mutation: "recovery cursor", enabled: true}
						err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, jobID)
						hook.enabled = false
						if err != nil || hook.err != nil || hook.seen != 1 {
							t.Fatalf("recovery cursor intervention: observed=%d writer=%v recovery=%v", hook.seen, hook.err, err)
						}
						var untouched bool
						if err := db.NewRaw(`SELECT op.state='running' AND d.consumed_at IS NULL
							FROM operation op JOIN matching_delivery d ON d.run_id=op.id AND d.river_job_id=op.river_job_id
							WHERE op.id=? AND op.river_job_id=?`, runID, jobID).Scan(ctx, &untouched); err != nil || !untouched {
							t.Fatalf("stale recovery consumed a newer phase: untouched=%t err=%v", untouched, err)
						}
					}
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
				if err != nil || failed == nil || failed.State != "failed" || failed.RiverJobID == nil || *failed.RiverJobID != jobID ||
					failed.SafeError == nil || *failed.SafeError != "Matching was interrupted before completion. Retry to evaluate the current inputs." {
					t.Fatalf("terminal recovery did not settle the same operation: %+v err=%v", failed, err)
				}
				if tt.post == "rollback" {
					assertOwner(jobID, "failed", false, before)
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
			if tt.failedState == "pruned" {
				exec(`DELETE FROM river_job WHERE id=?`, jobID)
				if err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, jobID); err != nil {
					t.Fatal(err)
				}
				if op, err := repository.GetOperation(ctx, runID); err != nil || op == nil || op.State != "succeeded" {
					t.Fatalf("recovery changed published artist result: %+v %v", op, err)
				}
			}
			header, _ := mustIncomingMatchResult(t, ctx, persistence.NewIncomingMatchCandidateRepository(db), fixture.group.ID)
			if header.TargetRunID != runID || header.ResultKind != persistence.MatchingArtistCurrentResultKind ||
				header.CurrentArtistInput == nil || !reflect.DeepEqual(header.CurrentArtistInput.ReleaseIDs, releases) {
				t.Fatal("unexpected run, result kind or logical shortlist")
			}
			if observer != nil {
				want, used, resumes := 1, before, 1
				if tt.post == "uncertain" {
					resumes++
				}
				if tt.post == "drift" {
					want, used = 2, before+1
				} else if tt.post == "rollback" {
					want, used = 2, 0 // Explicit retry starts a new operation attempt.
				}
				assertOwner(jobID, "succeeded", false, used)
				if observer.done != want || observer.reserved != want || observer.resumes != resumes || hook.writes != 1 ||
					header.CalcOrder == nil || *header.CalcOrder != observer.order || (observer.key != firstKey) != (tt.post == "drift") {
					t.Fatalf("reservations=%d scores=%d resumes=%d publishes=%d", observer.reserved, observer.done, observer.resumes, hook.writes)
				}
				var evidence struct {
					Key    string `json:"automatic_score_key"`
					Review struct {
						Files []struct {
							Tags map[string][]string `json:"raw_tags"`
						} `json:"files"`
					} `json:"review_proposal"`
				}
				if json.Unmarshal(header.EvaluationEvidence, &evidence) != nil || evidence.Key != observer.key || len(evidence.Review.Files) != 2 {
					t.Fatal("published decision lost its score binding or review scope")
				}
				for _, file := range evidence.Review.Files {
					if tt.post == "reuse" && !reflect.DeepEqual(file.Tags["GENRE"], []string{"post-score"}) {
						t.Fatal("published stale review evidence")
					}
				}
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
