//go:build integration

package jobs

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func verifyCanonicalWireOnlyPreviewApply(t *testing.T, ctx context.Context, db *bun.DB,
	repository *persistence.SetupManagerRepository, client persistence.RiverInserter, evaluator *service.MatchingEvaluationService,
	fetch *service.ProviderFetchService, applyWorker *MatchingApplyWorker,
	groupID, runID, sourceID uuid.UUID, releaseMBID, revision string, lookupIDs []uuid.UUID, requests *atomic.Int64,
	verifyRecovery bool,
) {
	t.Helper()
	results := persistence.NewIncomingMatchCandidateRepository(db)
	cacheKey := "release-lookup:" + releaseMBID
	var requestID uuid.UUID
	if err := db.NewRaw(`SELECT id FROM operation WHERE id IN (?) AND provider_cache_key=?`, bun.List(lookupIDs), cacheKey).Scan(ctx, &requestID); err != nil {
		t.Fatalf("find selected lookup receipt: %v", err)
	}
	receipt, err := repository.GetMatchingArtistResponse(ctx, runID, requestID)
	if err != nil || receipt == nil || receipt.Projection == nil {
		t.Fatalf("read sealed lookup receipt: receipt=%+v err=%v", receipt, err)
	}
	beforeRequests := requests.Load()
	// Deliberately change only shared wire metadata; the accepted receipt and
	// normalized canonical material remain untouched.
	result, err := db.NewRaw(`UPDATE provider_response_cache SET revision='wire-only-test-revision' WHERE provider_source_id=? AND cache_key=?`,
		sourceID, cacheKey).Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("change lookup wire revision: count=%d err=%v", count, err)
	}
	afterReceipt, err := repository.GetMatchingArtistResponse(ctx, runID, requestID)
	if err != nil || !reflect.DeepEqual(receipt, afterReceipt) {
		t.Fatalf("wire revision changed historical receipt: before=%+v after=%+v err=%v", receipt, afterReceipt, err)
	}
	if _, err := db.NewRaw(`UPDATE matching_provider_dependency SET accepted_artist_response=NULL
		WHERE parent_run_id=? AND request_id=?`, runID, requestID).Exec(ctx); err == nil {
		t.Fatal("historical accepted receipt was mutable")
	}
	rows, err := results.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 100)
	if err != nil || len(rows) != 0 {
		t.Fatalf("wire-only revision caused canonical drift: %+v err=%v", rows, err)
	}
	detector := service.NewArtistMatchingReviewRefreshDetector(repository, evaluator, repository).WithArtistRetrieval(fetch)
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("detect wire-only refresh: %v", err)
	}
	var current string
	if err := db.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=?`, groupID).Scan(ctx, &current); err != nil || current != revision {
		t.Fatalf("wire-only refresh changed evaluation: before=%s after=%s err=%v", revision, current, err)
	}
	releaseID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+releaseMBID))
	preview, err := results.PreviewMatchingManual(ctx, groupID, revision, releaseID, nil)
	if err != nil || preview.ProviderReleaseID != releaseID || preview.PreviewDigest == "" {
		t.Fatalf("preview after wire-only refresh: preview=%+v err=%v", preview, err)
	}
	var apply struct {
		OperationID uuid.UUID `bun:"id"`
		JobID       int64     `bun:"river_job_id"`
		Attempt     int       `bun:"attempt"`
	}
	if err := db.NewRaw(`SELECT op.id,op.river_job_id,op.attempt FROM matching_apply_request request
		JOIN operation op ON op.id=request.apply_operation_id WHERE request.group_id=? AND request.parent_run_id=?`, groupID, runID).Scan(ctx, &apply); err != nil {
		t.Fatalf("read queued apply: %v", err)
	}
	var authority string
	if err := db.NewRaw(`SELECT input_snapshot->>'authority' FROM operation WHERE id=?`, apply.OperationID).Scan(ctx, &authority); err != nil || authority != "canonical_artist_v1" {
		t.Fatalf("producer apply authority=%q err=%v", authority, err)
	}
	// A forced terminal failure also ends scan-pipeline attribution. Do not
	// simulate it in the scenario that verifies attributed first publication.
	if verifyRecovery {
		if _, err := db.NewRaw(`UPDATE operation SET state='failed',stage='failed',safe_error='test failure',finished_at=now() WHERE id=?`, apply.OperationID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, apply.JobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.NewRaw(`UPDATE incoming_matching_generation SET high_water=high_water+1 WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		retryArgs := persistence.MatchingApplyOperationArgs{OperationID: apply.OperationID}
		retry, err := repository.RequeueMatchingApplyOperation(ctx, apply.OperationID, client, retryArgs, nil, false)
		if !errors.Is(err, persistence.ErrIncomingMatchConflict) || retry != nil {
			t.Fatalf("retry with superseded target: operation=%+v err=%v", retry, err)
		}
		if _, err := db.NewRaw(`UPDATE incoming_matching_generation SET high_water=high_water-1 WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=true WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		retry, err = repository.RequeueMatchingApplyOperation(ctx, apply.OperationID, client, retryArgs, nil, false)
		if !errors.Is(err, persistence.ErrIncomingMatchConflict) || retry != nil {
			t.Fatalf("retry with stale canonical review: operation=%+v err=%v", retry, err)
		}
		if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=false WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		retry, err = repository.RequeueMatchingApplyOperation(ctx, apply.OperationID, client, retryArgs, nil, false)
		if err != nil || retry == nil || retry.RiverJobID == nil {
			t.Fatalf("retry current artist apply: operation=%+v err=%v", retry, err)
		}
		apply.JobID, apply.Attempt = *retry.RiverJobID, retry.Attempt
	}
	if err := applyWorker.Work(ctx, &river.Job[persistence.MatchingApplyOperationArgs]{
		JobRow: &rivertype.JobRow{ID: apply.JobID, Attempt: apply.Attempt},
		Args:   persistence.MatchingApplyOperationArgs{OperationID: apply.OperationID},
	}); err != nil {
		t.Fatalf("apply after wire-only refresh: %v", err)
	}
	operation, err := repository.GetOperation(ctx, apply.OperationID)
	if err != nil || operation == nil || operation.State != "succeeded" || operation.Stage != "applied" {
		t.Fatalf("apply after wire-only refresh: operation=%+v err=%v", operation, err)
	}
	var outcome string
	if err := db.NewRaw(`SELECT outcome FROM matching_apply_receipt WHERE apply_operation_id=? AND group_id=?`, apply.OperationID, groupID).Scan(ctx, &outcome); err != nil || outcome != "applied" {
		t.Fatalf("apply receipt outcome=%q err=%v", outcome, err)
	}
	if verifyRecovery {
		if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=true WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.NewRaw(`UPDATE operation SET state='queued',stage='queued',finished_at=NULL,
		provider_delivery_claimed_at=now() WHERE id=?`, apply.OperationID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		changed, err := repository.ApplyMatchingOperation(ctx, apply.OperationID, apply.JobID, operation.ProviderExecutionEpoch)
		if err != nil || !changed {
			t.Fatalf("recover current receipt after drift: changed=%v err=%v", changed, err)
		}
		replayed, err := repository.GetOperation(ctx, apply.OperationID)
		if err != nil || replayed.State != "succeeded" || replayed.Stage != "applied" {
			t.Fatalf("recovered operation=%+v err=%v", replayed, err)
		}
		if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=false WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != beforeRequests {
		t.Fatalf("wire-only detection, preview or apply made HTTP requests: %d -> %d", beforeRequests, requests.Load())
	}
}
