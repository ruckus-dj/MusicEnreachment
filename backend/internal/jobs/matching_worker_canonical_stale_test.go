package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type canonicalStaleWorkerRepository struct {
	*missingReceiptRepository
	groupID      uuid.UUID
	refreshOp    uuid.UUID
	attempt      int
	jobID        int64
	claim        persistence.MatchingDeliveryClaim
	cause        error
	releaseCalls int
}

func (r *canonicalStaleWorkerRepository) GetMatchingRunFence(context.Context, uuid.UUID) (persistence.MatchingRunFenceSnapshot, bool, error) {
	return persistence.MatchingRunFenceSnapshot{Version: 2, GroupID: r.groupID}, true, nil
}

func (r *canonicalStaleWorkerRepository) RefreshStaleArtistMatchingDelivery(_ context.Context, op uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim, failure persistence.StaleArtistMatchingFailure) (bool, error) {
	r.refresh++
	r.refreshOp, r.attempt, r.jobID, r.claim = op, attempt, jobID, claim
	r.cause = failure.Cause
	return true, nil
}

func (r *canonicalStaleWorkerRepository) ReleaseMatchingDeliveryClaim(_ context.Context, op uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim) (bool, error) {
	r.releaseCalls++
	if op != r.operation.ID || attempt != r.operation.Attempt || jobID != *r.operation.RiverJobID || claim.ExecutionEpoch != 7 {
		return false, errors.New("incorrect delivery fence")
	}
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
		wantSnooze  bool
	}{
		{name: "wrapped stale dependencies", readErr: fmt.Errorf("read: %w", persistence.ErrMatchingCanonicalDependenciesStale), wantRefresh: 1},
		{name: "validation contention", readErr: fmt.Errorf("validate: %w", persistence.ErrMatchingAcquisitionValidationContention), wantSnooze: true},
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
			if repo.refresh != tc.wantRefresh || repo.failCalls != 0 {
				t.Fatalf("error=%v refresh=%d fail=%d", err, repo.refresh, repo.failCalls)
			}
			if tc.wantSnooze {
				var snooze *river.JobSnoozeError
				facts, _ := safeDeliveryError(t.Context(), err)
				if !errors.As(err, &snooze) || snooze.Duration != time.Second || repo.releaseCalls != 1 ||
					facts.Reason != "database_contention" || facts.Stage != deliverydiagnostic.StageMatching ||
					facts.Action != deliverydiagnostic.ActionReconcileMatching || facts.Impact != deliverydiagnostic.ImpactDeferred ||
					facts.RetryCondition != deliverydiagnostic.RetryResourceAvailable || facts.NextStep != deliverydiagnostic.NextWait || facts.SQLState != "" {
					t.Fatalf("validation contention: err=%v releases=%d facts=%+v", err, repo.releaseCalls, facts)
				}
			} else if !errors.Is(err, tc.wantErr) || repo.releaseCalls != 0 {
				t.Fatalf("err=%v, want %v; unexpected releases=%d", err, tc.wantErr, repo.releaseCalls)
			}
			if tc.wantRefresh != 0 && (repo.refreshOp != op.ID || repo.attempt != op.Attempt || repo.jobID != job.ID || repo.claim.ExecutionEpoch != 7 || !errors.Is(repo.cause, tc.readErr)) {
				t.Fatalf("wrong refresh ownership: operation=%s attempt=%d job=%d claim=%+v", repo.refreshOp, repo.attempt, repo.jobID, repo.claim)
			}
			if tc.wantRefresh != 0 {
				facts := deliverydiagnostic.FactsOf(repo.cause)
				if facts.Reason != "reason_unknown" || facts.RetryCondition != deliverydiagnostic.RetryInputsRefreshed || facts.NextStep != deliverydiagnostic.NextCheckInputs {
					t.Fatalf("stale dependencies: %+v", facts)
				}
			}
		})
	}
}
