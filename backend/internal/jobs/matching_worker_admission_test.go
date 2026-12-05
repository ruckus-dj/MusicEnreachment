package jobs

import (
	"context"
	"encoding/json"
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
	mode        string
	hasRequests bool
	err         error
}

func (r *admissionWorkerRepository) GetMatchingAcquisitionAdmissionMode(context.Context, uuid.UUID) (string, bool, error) {
	return r.mode, r.hasRequests, r.err
}

func TestMatchingWorkerAdmissionCutover(t *testing.T) {
	transient := errors.New("database unavailable")
	for _, tc := range []struct {
		name        string
		version     int
		plan        string
		mode        string
		hasRequests bool
		err         error
		wantFail    int
	}{
		{name: "unmarked artist", version: 2, hasRequests: true, wantFail: 1},
		{name: "unmarked fallback", version: 3, plan: `{"schema_version":1,"stages":[{}]}`, hasRequests: true, wantFail: 1},
		{name: "empty fallback", version: 3, plan: `{"schema_version":1,"stages":[]}`},
		{name: "empty fallback with requests", version: 3, plan: `{"schema_version":1,"stages":[]}`, hasRequests: true, wantFail: 1},
		{name: "marked artist", version: 2, mode: "canonical_artist_v1", hasRequests: true},
		{name: "marked fallback", version: 3, mode: persistence.MatchingCanonicalFallbackMode, hasRequests: true},
		{name: "read error", version: 2, err: transient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			base := &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryClaimed, consume: true}
			repo := &admissionWorkerRepository{missingReceiptRepository: &missingReceiptRepository{
				matchingWorkerTestRepository: base,
				snapshot: persistence.MatchingAcquisitionSnapshot{Intent: persistence.MatchingAcquisitionIntent{
					SchemaVersion: tc.version, FallbackQueryPlan: json.RawMessage(tc.plan),
				}},
			}, mode: tc.mode, hasRequests: tc.hasRequests, err: tc.err}
			worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op})).
				WithAcquisition(service.NewMatchingAcquisitionService(repo, missingReceiptProvider{}, missingReceiptRiver{}))
			job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
			err := worker.Work(context.Background(), job)
			if !errors.Is(err, tc.err) || base.failCalls != tc.wantFail {
				t.Fatalf("error=%v failures=%d, want error=%v failures=%d", err, base.failCalls, tc.err, tc.wantFail)
			}
		})
	}
}
