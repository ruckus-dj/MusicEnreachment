//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
)

func TestRecoverTerminalPublicationSourceCleanupRequestPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, repo, _ := publicationSourceCleanupReadyFixture(t)
	origin := f.guard.OperationID
	if _, err := f.db.NewRaw(`INSERT INTO publication_source_cleanup_request
		(originating_operation_id,position_id,output_epoch,publication_generation) VALUES (?,?,?,?)`,
		origin, f.guard.ExpectedPositionID, f.guard.Epoch, f.guard.CandidateGeneration).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	insertJob := func(state, queue string) int64 {
		t.Helper()
		var id int64
		if err := f.db.NewRaw(`INSERT INTO river_job(kind,queue,state,args,finalized_at)
			VALUES (?,?,?::river_job_state,jsonb_build_object('origin_id',?::text),
				CASE WHEN ?='discarded' THEN now() END) RETURNING id`,
			(PublicationSourceCleanupRequestArgs{}).Kind(), queue, state, origin.String(), state).Scan(ctx, &id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	queue := (PublicationSourceCleanupRequestArgs{}).InsertOpts().Queue
	terminal := insertJob("discarded", queue)
	active := insertJob("available", queue)
	wrongQueue := insertJob("discarded", "default")
	inserter := &publicationSourceCleanupTestInserter{err: errors.New("injected")}
	assertRequest := func(want int) {
		t.Helper()
		var count int
		if err := f.db.NewRaw(`SELECT count(*) FROM publication_source_cleanup_request WHERE originating_operation_id=?`, origin).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("request count = %d, want %d", count, want)
		}
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupRequest(ctx, terminal, inserter); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupRequests(ctx, inserter); err != nil {
		t.Fatal(err)
	}
	assertRequest(1)
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, active).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupRequest(ctx, wrongQueue, inserter); err != nil {
		t.Fatal(err)
	}
	assertRequest(1)
	if _, err := f.db.NewRaw(`UPDATE publication_source_cleanup_request SET waiting_for_analysis=true WHERE originating_operation_id=?`, origin).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupRequest(ctx, terminal, inserter); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupRequests(ctx, inserter); err != nil {
		t.Fatal(err)
	}
	assertRequest(1)
	if _, err := f.db.NewRaw(`UPDATE publication_source_cleanup_request SET waiting_for_analysis=false WHERE originating_operation_id=?`, origin).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupRequest(ctx, terminal, inserter); err == nil {
		t.Fatal("expected consume insertion failure")
	}
	assertRequest(1)
	inserter.err = nil
	if err := repo.RecoverTerminalPublicationSourceCleanupRequests(ctx, inserter); err != nil {
		t.Fatal(err)
	}
	assertRequest(0)
	if err := repo.RecoverTerminalPublicationSourceCleanupRequest(ctx, terminal, inserter); err != nil {
		t.Fatal(err)
	}
}
