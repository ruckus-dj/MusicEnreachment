package jobs

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type analysisSettlementRepository struct {
	analysisWorkerRepository
	events *[]string
	err    error
}

func (repository *analysisSettlementRepository) SettleNormalizedSourceAnalysisDelivery(context.Context, uuid.UUID, persistence.SourceAnalysisOperationDelivery, string, string, string) error {
	*repository.events = append(*repository.events, "settle")
	return repository.err
}

type analysisPendingRecorder struct {
	events *[]string
}

func (recorder *analysisPendingRecorder) AdmitPending(context.Context, uuid.UUID) (*persistence.Operation, error) {
	*recorder.events = append(*recorder.events, "admit_pending")
	return nil, nil
}

func TestSourceAnalysisWorkerWakesPendingAfterSettlement(t *testing.T) {
	for _, state := range []string{"succeeded", "failed"} {
		t.Run(state, func(t *testing.T) {
			events := []string{}
			repository := &analysisSettlementRepository{events: &events}
			worker := &SourceAnalysisWorker{repository: repository, operations: service.NewOperations(nil)}
			worker.SetPendingDispatcher(&analysisPendingRecorder{events: &events})

			rootID := uuid.New()
			operation := &persistence.Operation{ID: uuid.New(), Attempt: 2, TargetSourceRootID: &rootID}
			safeError := ""
			if state == "failed" {
				safeError = "analysis failed"
			}
			if err := worker.settleDelivery(t.Context(), operation, 17, state, "applying", safeError, deliverydiagnostic.Facts{}); err != nil {
				t.Fatalf("settleDelivery: %v", err)
			}
			if !reflect.DeepEqual(events, []string{"settle", "admit_pending"}) {
				t.Fatalf("events = %v, want settlement followed by pending admission", events)
			}
		})
	}
}

func TestSourceAnalysisWorkerDoesNotWakePendingAfterFailedSettlement(t *testing.T) {
	events := []string{}
	settleErr := errors.New("settlement failed")
	repository := &analysisSettlementRepository{events: &events, err: settleErr}
	worker := &SourceAnalysisWorker{repository: repository, operations: service.NewOperations(nil)}
	worker.SetPendingDispatcher(&analysisPendingRecorder{events: &events})

	rootID := uuid.New()
	operation := &persistence.Operation{ID: uuid.New(), Attempt: 1, TargetSourceRootID: &rootID}
	err := worker.settleDelivery(t.Context(), operation, 3, "failed", "queued", "analysis failed", deliverydiagnostic.Facts{})
	if !errors.Is(err, settleErr) {
		t.Fatalf("settleDelivery = %v, want %v", err, settleErr)
	}
	if !reflect.DeepEqual(events, []string{"settle"}) {
		t.Fatalf("events = %v, want settlement only", events)
	}
}
