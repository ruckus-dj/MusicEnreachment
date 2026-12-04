//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/uptrace/bun"
)

func TestPublicationSourceCleanupRequestEnqueueAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, repo, _ := publicationSourceCleanupReadyFixture(t)
	failure := errors.New("injected insert failure")
	inserter := &publicationSourceCleanupTestInserter{err: failure}
	repo.SetRiverInserter(inserter)
	request := func() error {
		return f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return repo.requestSourceCleanupTx(ctx, tx, f.guard.OperationID, f.guard.ExpectedPositionID, f.guard.Epoch, f.guard.CandidateGeneration)
		})
	}
	if err := request(); !errors.Is(err, failure) {
		t.Fatalf("request error = %v, want %v", err, failure)
	}
	var requests, jobs int
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_source_cleanup_request WHERE originating_operation_id=?`, f.guard.OperationID).Scan(ctx, &requests); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, (PublicationSourceCleanupRequestArgs{}).Kind()).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if requests != 0 || jobs != 0 {
		t.Fatalf("failed insertion left %d requests and %d jobs", requests, jobs)
	}
	inserter.err = nil
	if err := request(); err != nil {
		t.Fatal(err)
	}
	args, ok := inserter.args.(PublicationSourceCleanupRequestArgs)
	if !ok || args.OriginID != f.guard.OperationID {
		t.Fatalf("inserted args = %#v", inserter.args)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_source_cleanup_request WHERE originating_operation_id=?`, f.guard.OperationID).Scan(ctx, &requests); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("committed requests = %d, want 1", requests)
	}
}
