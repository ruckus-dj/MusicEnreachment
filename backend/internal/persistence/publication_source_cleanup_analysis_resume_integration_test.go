//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestPublicationSourceCleanupResumesAfterAnalysisTerminalPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"terminal wake", "reconnect catchup", "deleted delivery", "step history"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			testPublicationSourceCleanupResumesAfterAnalysisTerminal(t, mode)
		})
	}
}

func testPublicationSourceCleanupResumesAfterAnalysisTerminal(t *testing.T, mode string) {
	t.Helper()
	ctx := context.Background()
	f, repo, variant := publicationSourceCleanupReadyFixture(t)
	var work uuid.UUID
	if err := f.db.NewRaw(`SELECT work_id FROM source_work_variant_identity WHERE media_variant_id=?`, variant).Scan(ctx, &work); err != nil {
		t.Fatal(err)
	}
	operation, job := seedTerminalAnalysisDeliveryForCleanup(t, f, work)
	if mode == "step history" {
		if _, err := f.db.NewRaw(`UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{work_ids}',jsonb_build_array(?::text)) WHERE id=?`, uuid.New(), operation).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.NewRaw(`INSERT INTO source_analysis_step(work_id,step,state,step_attempt,last_operation_id) VALUES (?,'sha256','pending',0,?)`, work, operation).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.requestSourceCleanupTx(ctx, tx, f.guard.OperationID, f.guard.ExpectedPositionID, f.guard.Epoch, f.guard.CandidateGeneration)
	}); err != nil {
		t.Fatal(err)
	}
	inserter := new(publicationSourceCleanupTestInserter)
	result, err := repo.ConsumePublicationSourceCleanupRequest(ctx, f.guard.OperationID, inserter)
	if err != nil || !result.analysisHold {
		t.Fatalf("consume with live analysis = %+v, %v", result, err)
	}
	assertRequest := func(want bool) {
		t.Helper()
		var exists bool
		if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_source_cleanup_request WHERE originating_operation_id=? AND waiting_for_analysis)`, f.guard.OperationID).Scan(ctx, &exists); err != nil {
			t.Fatal(err)
		}
		if exists != want {
			t.Fatalf("retained request = %v, want %v", exists, want)
		}
	}
	assertRequest(true)
	unrelatedOperation, unrelatedJob := seedTerminalAnalysisDeliveryForCleanup(t, f, work)
	if _, err := f.db.NewRaw(`UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{work_ids}',jsonb_build_array(?::text)) WHERE id=?`, uuid.New(), unrelatedOperation).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, unrelatedJob).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var attemptedBefore, attemptedAfter time.Time
	if err := f.db.NewRaw(`SELECT last_attempted_at FROM publication_source_cleanup_request WHERE originating_operation_id=?`, f.guard.OperationID).Scan(ctx, &attemptedBefore); err != nil {
		t.Fatal(err)
	}
	if err := repo.ResumePublicationSourceCleanupAfterAnalysis(ctx, unrelatedJob, inserter); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT last_attempted_at FROM publication_source_cleanup_request WHERE originating_operation_id=?`, f.guard.OperationID).Scan(ctx, &attemptedAfter); err != nil {
		t.Fatal(err)
	}
	if !attemptedBefore.Equal(attemptedAfter) {
		t.Fatal("unrelated analysis delivery retried the retained request")
	}
	assertRequest(true)
	if err := repo.ResumePublicationSourceCleanupAfterAnalysis(ctx, job, inserter); err != nil {
		t.Fatal(err)
	}
	if more, err := repo.CatchUpPublicationSourceCleanupAfterAnalysis(ctx, inserter); err != nil || more {
		t.Fatalf("catch up live analysis = %v, %v", more, err)
	}
	assertRequest(true)
	if mode == "deleted delivery" {
		if _, err := f.db.NewRaw(`DELETE FROM river_job WHERE id=?`, job).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if more, err := repo.CatchUpPublicationSourceCleanupAfterAnalysis(ctx, inserter); err != nil || more {
			t.Fatalf("catch up deleted analysis = %v, %v", more, err)
		}
		assertRequest(false)
		var deliveries int
		if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='cleanup_publication_sources_v1'`).Scan(ctx, &deliveries); err != nil || deliveries != 1 {
			t.Fatalf("cleanup deliveries = %d, %v; want 1", deliveries, err)
		}
		return
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, job).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected insert failure")
	inserter.err = failure
	if err := repo.ResumePublicationSourceCleanupAfterAnalysis(ctx, job, inserter); !errors.Is(err, failure) {
		t.Fatalf("resume failure = %v, want %v", err, failure)
	}
	assertRequest(true)
	var operations int
	if err := f.db.NewRaw(`SELECT count(*) FROM operation WHERE kind='cleanup_publication_sources_v1'`).Scan(ctx, &operations); err != nil || operations != 0 {
		t.Fatalf("rolled-back cleanup operations = %d, %v", operations, err)
	}
	inserter.err = nil
	if mode == "reconnect catchup" {
		if more, err := repo.CatchUpPublicationSourceCleanupAfterAnalysis(ctx, inserter); err != nil || more {
			t.Fatalf("catch up terminal analysis = %v, %v", more, err)
		}
	} else if err := repo.ResumePublicationSourceCleanupAfterAnalysis(ctx, job, inserter); err != nil {
		t.Fatal(err)
	}
	assertRequest(false)
	if err := f.db.NewRaw(`SELECT count(*) FROM operation WHERE kind='cleanup_publication_sources_v1'`).Scan(ctx, &operations); err != nil || operations != 1 {
		t.Fatalf("cleanup operations = %d, %v", operations, err)
	}
}
