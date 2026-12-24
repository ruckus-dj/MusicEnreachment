package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type admissionWorkerRepository struct {
	*missingReceiptRepository
	err error
}

func (r *admissionWorkerRepository) GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error) {
	return r.snapshot, r.err == nil, r.err
}

func TestMatchingWorkerAdmissionProof(t *testing.T) {
	transient := errors.New("database unavailable")
	for _, tc := range []struct {
		name     string
		wantErr  error
		err      error
		wantFail int
	}{
		{name: "missing artist proof", err: persistence.ErrMatchingDiscoveryProvenanceMissing, wantFail: 1},
		{name: "verified artist"},
		{name: "read error", err: transient, wantErr: transient},
		{name: "freshness conflict", err: persistence.ErrIncomingMatchConflict, wantErr: persistence.ErrIncomingMatchConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			base := &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryClaimed, consume: true}
			repo := &admissionWorkerRepository{missingReceiptRepository: &missingReceiptRepository{
				matchingWorkerTestRepository: base,
				snapshot:                     persistence.MatchingAcquisitionSnapshot{Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: 2}},
			}, err: tc.err}
			worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op})).
				WithAcquisition(service.NewMatchingAcquisitionService(repo, missingReceiptProvider{}, missingReceiptRiver{}))
			job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
			err := worker.Work(context.Background(), job)
			if !errors.Is(err, tc.wantErr) || base.failCalls != tc.wantFail {
				t.Fatalf("error=%v failures=%d, want error=%v failures=%d", err, base.failCalls, tc.wantErr, tc.wantFail)
			}
		})
	}
}
