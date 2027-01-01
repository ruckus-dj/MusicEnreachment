package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestCurrentFallbackWorkerBudgets(t *testing.T) {
	calculation := persistence.CurrentFallbackCalculationJobArgs{}
	if timeout := (&CurrentFallbackCalculationWorker{}).Timeout(nil); timeout != 120*time.Second || calculation.InsertOpts().MaxAttempts != 1 {
		t.Fatalf("calculation timeout=%s opts=%+v", timeout, calculation.InsertOpts())
	}
	local := persistence.MatchingLocalQueue
	tag := persistence.MatchingAcquisitionCurrentFallbackWait
	for _, tc := range []struct {
		queue    string
		tags     []string
		recovery int
		want     time.Duration
	}{
		{local, nil, 0, 0},
		{local, []string{"artist_current_calculation"}, 0, 0},
		{local, []string{"other", tag}, 0, 180 * time.Second},
		{local, []string{tag}, 1, 30 * time.Minute},
		{persistence.MusicBrainzFetchQueue, []string{tag}, 0, 30 * time.Minute},
		{"other", []string{tag}, 0, 0},
	} {
		job := &river.Job[service.MatchingEvaluationOperationArgs]{
			JobRow: &rivertype.JobRow{Queue: tc.queue, Tags: tc.tags},
			Args:   service.MatchingEvaluationOperationArgs{RecoveryVersion: tc.recovery},
		}
		if got := (&MatchingEvaluationWorker{}).Timeout(job); got != tc.want {
			t.Fatalf("wake %+v timeout=%s", tc, got)
		}
	}
}

type matchingWorkerTestRepository struct {
	operation                *persistence.Operation
	outcome                  persistence.MatchingDeliveryClaimOutcome
	claimCalls, consumeCalls int
	failCalls                int
	failFacts                deliverydiagnostic.Facts
	consume                  bool
}

type matchingReleaseTestRepository struct {
	*matchingWorkerTestRepository
	released bool
	err      error
	calls    int
}

func (r *matchingReleaseTestRepository) ReleaseMatchingDeliveryClaim(_ context.Context, id uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim) (bool, error) {
	r.calls++
	if id != r.operation.ID || attempt != r.operation.Attempt || jobID != *r.operation.RiverJobID || claim.ExecutionEpoch != 7 {
		return false, errors.New("incorrect delivery fence")
	}
	return r.released, r.err
}

func TestMatchingWorkerReleasesClaimBeforeSnooze(t *testing.T) {
	for _, tc := range []struct {
		name     string
		released bool
		cause    error
		err      error
		snooze   bool
	}{
		{name: "dirty grouping", released: true, cause: service.ErrMatchingGroupingDirty, snooze: true},
		{name: "changed headers", released: true, cause: persistence.ErrMatchingArtistHeaderInputsChanged, snooze: true},
		{name: "stale claim", cause: persistence.ErrMatchingArtistHeaderInputsChanged},
		{name: "release failed", cause: persistence.ErrMatchingArtistHeaderInputsChanged, err: errors.New("database unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			repo := &matchingReleaseTestRepository{matchingWorkerTestRepository: &matchingWorkerTestRepository{operation: op}, released: tc.released, err: tc.err}
			worker := NewMatchingEvaluationWorker(repo, nil, nil)
			err := worker.snoozeClaimedDelivery(context.Background(), op, persistence.MatchingDeliveryClaim{ExecutionEpoch: 7}, *op.RiverJobID, tc.cause)
			var snooze *river.JobSnoozeError
			if errors.As(err, &snooze) != tc.snooze || tc.err != nil && !errors.Is(err, tc.err) || tc.err == nil && !tc.snooze && err != nil {
				t.Fatalf("release result: %v", err)
			}
			if repo.calls != 1 || repo.failCalls != 0 || repo.consumeCalls != 0 {
				t.Fatalf("release=%d fail=%d consume=%d", repo.calls, repo.failCalls, repo.consumeCalls)
			}
		})
	}
}

func (r *matchingWorkerTestRepository) GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error) {
	return r.operation, nil
}
func (r *matchingWorkerTestRepository) ClaimMatchingDelivery(context.Context, uuid.UUID, int, int64, int) (persistence.MatchingDeliveryClaim, persistence.MatchingDeliveryClaimOutcome, error) {
	r.claimCalls++
	return persistence.MatchingDeliveryClaim{ExecutionEpoch: 7}, r.outcome, nil
}
func (r *matchingWorkerTestRepository) ConsumePendingMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error) {
	r.consumeCalls++
	return r.consume, nil
}
func (r *matchingWorkerTestRepository) FailMatchingDelivery(_ context.Context, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ string, facts deliverydiagnostic.Facts) (bool, error) {
	r.failCalls++
	r.failFacts = facts
	return true, nil
}
func (*matchingWorkerTestRepository) PublishMatchingEvaluationForDelivery(context.Context, uuid.UUID, int, int64, int64, persistence.IncomingMatchEvaluation, map[uuid.UUID]*string) (bool, error) {
	return false, nil
}

type matchingOperationTestRepository struct{ op *persistence.Operation }

func (r *matchingOperationTestRepository) CreateOperation(context.Context, *persistence.Operation) error {
	return errors.New("unexpected create")
}
func (r *matchingOperationTestRepository) GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error) {
	return r.op, nil
}
func (r *matchingOperationTestRepository) ListOperations(context.Context, ...string) ([]persistence.Operation, error) {
	return nil, nil
}
func (r *matchingOperationTestRepository) UpdateOperation(context.Context, *persistence.Operation) error {
	return nil
}
func (r *matchingOperationTestRepository) TransitionOperation(context.Context, uuid.UUID, func(*persistence.Operation) error) error {
	return nil
}
func (r *matchingOperationTestRepository) DismissOperation(context.Context, uuid.UUID) error {
	return nil
}
func (r *matchingOperationTestRepository) DeleteSucceededBefore(context.Context, time.Time) error {
	return nil
}

func matchingWorkerTestOperation() *persistence.Operation {
	id, jobID := uuid.New(), int64(41)
	return &persistence.Operation{ID: id, Kind: (service.MatchingEvaluationOperationArgs{}).Kind(), State: "running", Attempt: 2, RiverJobID: &jobID,
		InputSnapshot: []byte(`{"schema_version":1,"plan":{"schema_version":2,"targets":[{"group_id":"00000000-0000-4000-8000-000000000001","revision":"r1"}],"evaluation_query_scope":{"group_ids":["00000000-0000-4000-8000-000000000001"]}}}`)}
}

func TestMatchingWorkerNotClaimedDoesNotConsume(t *testing.T) {
	op := matchingWorkerTestOperation()
	repo := &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryNotClaimed}
	worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op}))
	job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if repo.claimCalls != 1 || repo.consumeCalls != 0 {
		t.Fatalf("claim=%d consume=%d; not-claimed must not consume", repo.claimCalls, repo.consumeCalls)
	}
}

type pendingAcquisitionTestRepository struct{}

type matchingV2WorkerTestRepository struct{ *matchingWorkerTestRepository }

func (*matchingV2WorkerTestRepository) GetMatchingRunFence(context.Context, uuid.UUID) (persistence.MatchingRunFenceSnapshot, bool, error) {
	return persistence.MatchingRunFenceSnapshot{Version: 2}, true, nil
}

func (pendingAcquisitionTestRepository) GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error) {
	return persistence.MatchingAcquisitionSnapshot{}, false, nil
}

func (pendingAcquisitionTestRepository) AdvanceMatchingAcquisitionForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase, []persistence.MatchingProviderRequest) (bool, error) {
	return false, errors.New("unexpected acquisition advance")
}

func (pendingAcquisitionTestRepository) ParkMatchingAcquisitionForDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase) (bool, error) {
	return false, errors.New("unexpected acquisition park")
}

type artistWakeTestRepository struct {
	pendingAcquisitionTestRepository
	err error
}

func (r artistWakeTestRepository) ContinueCurrentArtistCalculationForWake(context.Context, persistence.RiverInserter, uuid.UUID, int64, int) (bool, bool, error) {
	return true, false, r.err
}

func TestMatchingWorkerHandlesCurrentArtistWakeErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		snooze bool
	}{
		{name: "inputs displaced", err: persistence.ErrCurrentArtistWakeInputsChanged, snooze: true},
		{name: "database error", err: errors.New("database unavailable")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			repo := &matchingWorkerTestRepository{operation: op}
			worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op})).
				WithAcquisition(service.NewMatchingAcquisitionService(artistWakeTestRepository{err: tt.err}, nil, nil))
			job := &river.Job[service.MatchingEvaluationOperationArgs]{
				JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1},
				Args:   service.MatchingEvaluationOperationArgs{OperationID: op.ID},
			}
			err := worker.Work(t.Context(), job)
			var snooze *river.JobSnoozeError
			if errors.As(err, &snooze) != tt.snooze || !tt.snooze && !errors.Is(err, tt.err) {
				t.Fatalf("worker error = %v, want snooze=%v from %v", err, tt.snooze, tt.err)
			}
			if tt.snooze && describeDeliveryCause(err).Reason != "reason_unknown" {
				t.Fatalf("snooze diagnostic = %+v, want reason_unknown", describeDeliveryCause(err))
			}
			if repo.claimCalls != 0 || repo.consumeCalls != 0 || repo.failCalls != 0 {
				t.Fatalf("wake touched legacy delivery: claim=%d consume=%d fail=%d", repo.claimCalls, repo.consumeCalls, repo.failCalls)
			}
		})
	}
}

func TestMatchingWorkerConsumesPendingDeliveryBeforeAcquisition(t *testing.T) {
	op := matchingWorkerTestOperation()
	repo := &matchingV2WorkerTestRepository{&matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryClaimed, consume: true}}
	worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op})).
		WithAcquisition(service.NewMatchingAcquisitionService(pendingAcquisitionTestRepository{}, nil, nil))
	job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if repo.consumeCalls != 1 || repo.failCalls != 0 {
		t.Fatalf("consume=%d fail=%d; pending delivery should be consumed before acquisition", repo.consumeCalls, repo.failCalls)
	}
}

func TestMatchingWorkerBusySnoozesWithoutConsuming(t *testing.T) {
	op := matchingWorkerTestOperation()
	repo := &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryBusy}
	worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op}))
	job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
	err := worker.Work(context.Background(), job)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) {
		t.Fatalf("busy delivery error=%v, want snooze", err)
	}
	if repo.claimCalls != 1 || repo.consumeCalls != 0 {
		t.Fatalf("claim=%d consume=%d; busy must preserve same delivery", repo.claimCalls, repo.consumeCalls)
	}
}

func TestMatchingWorkerRejectsLegacyPlanBeforeEvaluation(t *testing.T) {
	op := matchingWorkerTestOperation()
	repo := &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryClaimed}
	worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op}))
	job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if repo.failCalls != 1 || repo.consumeCalls != 0 {
		t.Fatalf("fail=%d consume=%d; legacy plan must fail before consuming/evaluating", repo.failCalls, repo.consumeCalls)
	}
	if repo.failFacts.Reason != "invalid_input" {
		t.Fatalf("invalid plan diagnostic: %+v", repo.failFacts)
	}
}
