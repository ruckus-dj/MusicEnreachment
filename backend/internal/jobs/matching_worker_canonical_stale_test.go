package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type canonicalStaleWorkerRepository struct {
	*missingReceiptRepository
	groupID   uuid.UUID
	refreshOp uuid.UUID
	attempt   int
	jobID     int64
	claim     persistence.MatchingDeliveryClaim
}

func (r *canonicalStaleWorkerRepository) GetMatchingRunFence(context.Context, uuid.UUID) (persistence.MatchingRunFenceSnapshot, bool, error) {
	return persistence.MatchingRunFenceSnapshot{Version: 2, GroupID: r.groupID}, true, nil
}

func (r *canonicalStaleWorkerRepository) RefreshStaleArtistMatchingDelivery(_ context.Context, op uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim, _ persistence.StaleArtistMatchingFailure) (bool, error) {
	r.refresh++
	r.refreshOp, r.attempt, r.jobID, r.claim = op, attempt, jobID, claim
	return true, nil
}

func TestMatchingWorkerCanonicalStaleAcquisition(t *testing.T) {
	transient := errors.New("database unavailable")
	for _, tc := range []struct {
		name        string
		readErr     error
		consume     bool
		wantErr     error
		wantRefresh int
	}{
		{name: "wrapped stale dependencies", readErr: fmt.Errorf("read: %w", persistence.ErrMatchingCanonicalDependenciesStale), wantRefresh: 1},
		{name: "transient", readErr: transient, wantErr: transient},
		{name: "completed delivery replay", readErr: persistence.ErrMatchingCanonicalDependenciesStale, consume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			request := persistence.MatchingAcquisitionProviderRequest{OperationID: uuid.New(), Kind: "provider_artist_search", CacheKey: "artist-search:0:10:artist", Input: json.RawMessage(`{"schema_version":1,"query":"artist","offset":0,"limit":10}`)}
			repo := &canonicalStaleWorkerRepository{
				missingReceiptRepository: &missingReceiptRepository{
					matchingWorkerTestRepository: &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryClaimed, consume: tc.consume},
					snapshot: persistence.MatchingAcquisitionSnapshot{Phase: "admitted", Input: json.RawMessage(`{}`), Output: json.RawMessage(`{"canonical_mode":"canonical_artist_v1"}`),
						Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{request}}},
					readErr: tc.readErr,
				},
				groupID: uuid.New(),
			}
			worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op})).
				WithAcquisition(service.NewMatchingAcquisitionService(repo, missingReceiptProvider{}, missingReceiptRiver{}))
			job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
			err := worker.Work(context.Background(), job)
			if !errors.Is(err, tc.wantErr) || repo.refresh != tc.wantRefresh || repo.failCalls != 0 {
				t.Fatalf("error=%v refresh=%d fail=%d", err, repo.refresh, repo.failCalls)
			}
			if tc.wantRefresh != 0 && (repo.refreshOp != op.ID || repo.attempt != op.Attempt || repo.jobID != job.ID || repo.claim.ExecutionEpoch != 7) {
				t.Fatalf("wrong refresh ownership: operation=%s attempt=%d job=%d claim=%+v", repo.refreshOp, repo.attempt, repo.jobID, repo.claim)
			}
		})
	}
}

func TestMatchingWorkerCanonicalStalePublication(t *testing.T) {
	transient := errors.New("database unavailable")
	for _, tc := range []struct {
		name        string
		cause       error
		hasFence    bool
		wantErr     error
		wantRefresh int
	}{
		{name: "wrapped stale dependencies", cause: fmt.Errorf("publish: %w", persistence.ErrMatchingCanonicalDependenciesStale), hasFence: true, wantRefresh: 1},
		{name: "transient", cause: transient, hasFence: true, wantErr: transient},
		{name: "no run fence", cause: persistence.ErrMatchingCanonicalDependenciesStale, wantErr: persistence.ErrMatchingCanonicalDependenciesStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			repo := &canonicalStaleWorkerRepository{
				missingReceiptRepository: &missingReceiptRepository{matchingWorkerTestRepository: &matchingWorkerTestRepository{operation: op}},
				groupID:                  uuid.New(),
			}
			worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op}))
			claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 7}
			err := worker.handleSealedMatchingPublicationError(context.Background(), op, claim, *op.RiverJobID, persistence.MatchingRunFenceSnapshot{Version: 2, GroupID: repo.groupID}, tc.hasFence, tc.cause)
			if !errors.Is(err, tc.wantErr) || repo.refresh != tc.wantRefresh || repo.failCalls != 0 {
				t.Fatalf("error=%v refresh=%d fail=%d", err, repo.refresh, repo.failCalls)
			}
			if tc.wantRefresh != 0 && (repo.refreshOp != op.ID || repo.attempt != op.Attempt || repo.jobID != *op.RiverJobID || repo.claim.ExecutionEpoch != claim.ExecutionEpoch) {
				t.Fatalf("wrong refresh ownership: operation=%s attempt=%d job=%d claim=%+v", repo.refreshOp, repo.attempt, repo.jobID, repo.claim)
			}
		})
	}
}
