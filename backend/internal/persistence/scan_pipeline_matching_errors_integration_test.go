//go:build integration

package persistence_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestScanPipelineMatchingErrorsCountProviderFailureOnce(t *testing.T) {
	t.Parallel()
	// Each case owns a separate scan, group, provider and request key.
	// All reads and ledger writes are scoped to those IDs.
	db := testpostgres.OpenMigratedWithRiver(t)
	for _, tc := range []struct {
		name               string
		parentState        string
		outcome            string
		causal             bool
		laterFailureStamp  bool
		late               bool
		refailed           bool
		retried            bool
		unsettled          bool
		quiesced           bool
		replacement        bool
		recording          bool
		recordingUsed      bool
		wrongRequest       bool
		independentFailure bool
		want               persistence.ScanPipelineStageStatus
	}{
		{name: "causal failure and failed evaluation", parentState: "failed", outcome: "failed", causal: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 1}},
		{name: "failed evaluation covers its causal but not its independent child", parentState: "failed", outcome: "failed",
			causal: true, independentFailure: true, want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "child refailed after edge settlement but before parent failure", parentState: "failed", outcome: "failed",
			causal: true, refailed: true, want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "failed evaluation without causal proof does not cover the child", parentState: "failed", outcome: "failed",
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "explicit retries retain historical failure", parentState: "failed", outcome: "failed", retried: true, causal: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 1}},
		{name: "cause of a later failed attempt does not cover a historical failure", parentState: "failed", outcome: "failed",
			retried: true, causal: true, laterFailureStamp: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "late failure is independent of historical evaluation", parentState: "failed", outcome: "failed", late: true, retried: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "later quiescence does not cover a late child failure", parentState: "failed", outcome: "failed", late: true, quiesced: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "child without a recorded terminal dependency outcome is not covered", parentState: "failed", outcome: "failed", unsettled: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 2}},
		{name: "failed child waiting for parent delivery", parentState: "running", outcome: "failed",
			want: persistence.ScanPipelineStageStatus{Pending: 1, TerminalErrors: 1}},
		{name: "retryable request and evaluator remain pending", parentState: "running",
			want: persistence.ScanPipelineStageStatus{Pending: 2}},
		{name: "successful stale replacement needs review, not retry", parentState: "succeeded", outcome: "succeeded", replacement: true,
			want: persistence.ScanPipelineStageStatus{ManualRequired: 1}},
		{name: "failed child of stale run not covered by unrelated later evaluation", parentState: "succeeded", outcome: "failed", replacement: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 1, ManualRequired: 1}},
		{name: "current calculation used the exact failed request's recording", parentState: "succeeded", outcome: "failed",
			recording: true, recordingUsed: true},
		{name: "recovery does not cover an independent failure", parentState: "succeeded", outcome: "failed",
			recording: true, recordingUsed: true, independentFailure: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 1}},
		{name: "successful parent without proof still has a recording error", parentState: "succeeded", outcome: "failed",
			recording: true,
			want:      persistence.ScanPipelineStageStatus{TerminalErrors: 1}},
		{name: "proof for another request for the same recording does not cover the failed request", parentState: "succeeded", outcome: "failed",
			recording: true, wrongRequest: true,
			want: persistence.ScanPipelineStageStatus{TerminalErrors: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			inventory := persistence.NewSourceInventoryRepository(db)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			scan, group, child := uuid.New(), uuid.New(), uuid.New()
			provider, source := uuid.New(), uuid.New()
			exec(`INSERT INTO provider(id,code) VALUES(?,?)`, provider, provider.String())
			exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
				VALUES(?,?,'scan-pipeline-test','https://musicbrainz.invalid/ws/2','test')`, source, provider)
			exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
				VALUES(?,'scan_source','succeeded','finished','{}',clock_timestamp())`, scan)
			exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
				VALUES(?,1,clock_timestamp(),clock_timestamp())`, scan)
			exec(`INSERT INTO scan_pipeline_match_request VALUES(?,1,?,1,false)`, scan, group)

			created := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
			parentFinished := created.Add(20 * time.Second)
			childFinished := created.Add(10 * time.Second)
			if tc.late {
				childFinished = parentFinished.Add(time.Second)
			}
			admit := func(generation int, state, stage string) uuid.UUID {
				t.Helper()
				id := uuid.New()
				exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,created_at,finished_at,safe_error)
					VALUES(?,'matching_evaluation_v1',?,?,'{}',?,
					CASE WHEN ?='running' THEN NULL ELSE ?::timestamptz END,
					CASE WHEN ?='failed' THEN 'evaluation did not complete' END)`,
					id, state, stage, created, state, parentFinished, state)
				exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
					grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state,fence_version)
					VALUES(?,?,?,?, '{"mode":"automatic"}',1,1,?,'test','test',?,2)`, id, id, id.String(), make([]byte, 32), source, state)
				exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
					VALUES(?,?,?,clock_timestamp())`, group, generation, id)
				return id
			}
			stage := tc.parentState
			if tc.replacement && tc.parentState == "succeeded" {
				stage = "stale"
			} else if tc.parentState == "succeeded" {
				stage = "finished"
			}
			parent := admit(1, tc.parentState, stage)
			kind, cacheKey, mbid := "provider_release_lookup", "release-lookup:"+child.String(), ""
			if tc.recording {
				kind = "provider_recording_lookup"
				mbid = uuid.NewString()
				cacheKey = "recording-lookup:" + mbid
			}
			childState := tc.outcome
			if childState == "" {
				childState = "running"
			}
			exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,
				provider_cache_key,created_at,finished_at,safe_error)
				VALUES(?,?,?,?,jsonb_build_object('mbid',?::text),?,'test',?,?,
				CASE WHEN ?='running' THEN NULL ELSE ?::timestamptz END,
				CASE WHEN ?='failed' THEN 'provider lookup failed' END)`,
				child, kind, childState, childState, mbid, source, cacheKey, created, childState, childFinished, childState)
			dependency := func(run uuid.UUID) {
				t.Helper()
				outcome := tc.outcome
				if tc.unsettled {
					outcome = ""
				}
				exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key,terminal_outcome,settled_at)
					VALUES(?,?,?,NULLIF(?,''),CASE WHEN ?='' THEN NULL ELSE ?::timestamptz END)`,
					run, child, cacheKey, outcome, outcome, childFinished)
			}
			dependency(parent)
			if tc.causal {
				failureAt := parentFinished
				if tc.laterFailureStamp {
					failureAt = parentFinished.Add(time.Second)
				}
				exec(`UPDATE matching_provider_dependency SET parent_failure_at=? WHERE parent_run_id=? AND request_id=?`,
					failureAt, parent, child)
			}
			if tc.recording {
				before, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan, 1)
				if err != nil || before.Matching.TerminalErrors != 1 {
					t.Fatalf("scan before proof: matching=%+v err=%v; want one error", before.Matching, err)
				}
				if tc.recordingUsed {
					// The current publishers mark the dependency for the exact
					// request without rewriting its failed terminal outcome.
					exec(`UPDATE matching_provider_dependency SET current_calculation_recording_used=true
						WHERE parent_run_id=? AND request_id=?`, parent, child)
				}
				if tc.wrongRequest {
					other := uuid.New()
					exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,
						provider_cache_key,created_at,finished_at,safe_error)
						SELECT ?,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,
							provider_cache_key,created_at,finished_at,safe_error FROM operation WHERE id=?`, other, child)
					exec(`INSERT INTO matching_provider_dependency
						(parent_run_id,request_id,cache_key,terminal_outcome,settled_at,current_calculation_recording_used)
						VALUES(?,?,?,'failed',?,true)`, parent, other, cacheKey, childFinished)
				}
			}
			if tc.independentFailure {
				independent := uuid.New()
				independentMBID := uuid.NewString()
				key := "recording-lookup:" + independentMBID
				exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,
					provider_cache_key,created_at,finished_at,safe_error)
					VALUES(?,'provider_recording_lookup','failed','failed',jsonb_build_object('mbid',?::text),
					?,'test',?,?,?,'provider lookup failed')`, independent, independentMBID, source, key, created, childFinished)
				exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key,terminal_outcome,settled_at)
					VALUES(?,?,?,'failed',?)`, parent, independent, key, childFinished)
			}
			if tc.quiesced {
				exec(`UPDATE matching_run SET state='waiting_provider',quiesced_at=transaction_timestamp() WHERE id=?`, parent)
			}
			if tc.retried {
				exec(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at)
					SELECT id,stage,finished_at FROM operation WHERE id IN (?,?)`, parent, child)
				exec(`UPDATE operation SET state='queued',stage='queued',attempt=2,finished_at=NULL,safe_error=NULL
					WHERE id IN (?,?)`, parent, child)
				if tc.laterFailureStamp {
					exec(`UPDATE operation SET state='failed',stage='failed',finished_at=?,safe_error='failed again' WHERE id=?`,
						parentFinished.Add(time.Second), parent)
				}
			}
			if tc.replacement {
				replacement := admit(2, "succeeded", "finished")
				exec(`INSERT INTO scan_pipeline_match_followup VALUES(?,?,2)`, parent, group)
				exec(`INSERT INTO scan_pipeline_match_review VALUES(?,?)`, replacement, group)
				dependency(admit(3, "failed", "failed")) // No follow-up to this generation from the scan.
			}
			if tc.refailed {
				refs := []persistence.PipelineScanRunRef{{ScanID: scan, Attempt: 1}}
				current, err := inventory.ReadScanPipelineCurrentErrors(ctx, refs)
				if err != nil || len(current) != 1 || current[0].Matching == nil || *current[0].Matching != 1 {
					t.Fatalf("current matching counts duplicated its exact provider failure: rows=%+v err=%v", current, err)
				}
				exec(`UPDATE operation SET attempt=2,finished_at=? WHERE id=?`, childFinished.Add(time.Second), child)
				current, err = inventory.ReadScanPipelineCurrentErrors(ctx, refs)
				if err != nil || len(current) != 1 || current[0].Matching == nil ||
					*current[0].Matching != tc.want.TerminalErrors {
					t.Fatalf("current matching counts lost independent provider failure: rows=%+v err=%v", current, err)
				}
			}
			status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
			if err != nil || status.Matching != tc.want || (status.FinishedAt != nil) != (tc.want.Pending == 0) {
				t.Fatalf("scan matching = %+v, finished=%v, err=%v; want %+v", status.Matching, status.FinishedAt, err, tc.want)
			}
		})
	}
}
