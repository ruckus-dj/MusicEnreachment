package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestLegacyMatchingPublicationMissingProvenanceFailsButOtherErrorsRetry(t *testing.T) {
	transient := errors.New("database temporarily unavailable")
	for _, tc := range []struct {
		name     string
		err      error
		wantErr  error
		wantFail int
	}{
		{name: "legacy discovery requires replan", err: fmt.Errorf("publish: %w", persistence.ErrMatchingDiscoveryProvenanceMissing), wantFail: 1},
		{name: "ordinary freshness conflict", err: persistence.ErrIncomingMatchConflict, wantErr: persistence.ErrIncomingMatchConflict},
		{name: "transient database error", err: transient, wantErr: transient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			repo := &matchingWorkerTestRepository{operation: op}
			worker := NewMatchingEvaluationWorker(repo, nil, service.NewOperations(&matchingOperationTestRepository{op: op}))
			claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 7, RiverAttempt: 1}
			err := worker.handleLegacyMatchingPublicationError(context.Background(), op, claim, *op.RiverJobID, tc.err)
			if !errors.Is(err, tc.wantErr) || repo.failCalls != tc.wantFail {
				t.Fatalf("error=%v fail calls=%d, want error=%v fail calls=%d", err, repo.failCalls, tc.wantErr, tc.wantFail)
			}
		})
	}
}
