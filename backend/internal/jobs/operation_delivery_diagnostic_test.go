package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestDetachedDeliveryDiagnosticRequiresMatchingObject(t *testing.T) {
	t.Parallel()

	positionID := uuid.New()
	start := time.Now().UTC()
	job := &rivertype.JobRow{
		ID: 19, Kind: "automatic_album_first_cover_v1", Attempt: 2, AttemptedAt: &start,
		EncodedArgs: []byte(`{"position_id":"` + positionID.String() + `","secret":"not diagnostic data"}`),
	}
	stamp := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: start}
	for _, id := range []uuid.UUID{positionID, uuid.New()} {
		output := deliverydiagnostic.DeliveryOutput{
			Facts:  deliverydiagnostic.Facts{Reason: "http_deadline"},
			Object: &deliverydiagnostic.WorkObject{Kind: "position", ID: id},
		}
		var err error
		job.Metadata, err = json.Marshal(map[string]any{"output": output.SafeFor(stamp)})
		if err != nil {
			t.Fatal(err)
		}
		got, ok := readDeliveryDiagnostic(job, job.Attempt)
		if wantObject := id == positionID; !ok || (got.Object != nil) != wantObject || got.Reason != "http_deadline" {
			t.Fatalf("diagnostic = %+v, %t; object match=%t", got, ok, wantObject)
		}
	}
}

type operationDiagnosticStoreFuncs struct {
	find   func(context.Context, deliverydiagnostic.ExecutionStamp, uuid.UUID) (persistence.OperationDiagnosticOwner, bool, error)
	record func(context.Context, persistence.OperationDiagnosticOwner, deliverydiagnostic.ExecutionStamp, deliverydiagnostic.Facts, bool) (bool, error)
	output func(deliverydiagnostic.ExecutionStamp, deliverydiagnostic.DeliveryOutput)
}

func (s operationDiagnosticStoreFuncs) FindOwner(ctx context.Context, stamp deliverydiagnostic.ExecutionStamp, id uuid.UUID) (persistence.OperationDiagnosticOwner, bool, error) {
	return s.find(ctx, stamp, id)
}

func (s operationDiagnosticStoreFuncs) Record(ctx context.Context, owner persistence.OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp, facts deliverydiagnostic.Facts, failed bool) (bool, error) {
	return s.record(ctx, owner, stamp, facts, failed)
}

func (s operationDiagnosticStoreFuncs) RecordOutput(_ context.Context, stamp deliverydiagnostic.ExecutionStamp, output deliverydiagnostic.DeliveryOutput) error {
	if s.output != nil {
		s.output(stamp, output)
	}
	return nil
}

func TestOperationDeliveryRecordsFactsBeforeAcknowledgingBusinessFailure(t *testing.T) {
	t.Parallel()

	const secret = "private database argument"
	for _, tt := range []struct {
		name        string
		saveFailure error
		committed   bool
		cancelled   bool
	}{
		{name: "recorded"},
		{name: "write failed", saveFailure: errors.New(secret)},
		{name: "atomically committed", committed: true},
		{name: "cancelled worker context still permits bounded settlement", cancelled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			operation := uuid.New()
			start := time.Date(2026, 12, 12, 20, 1, 0, 0, time.UTC)
			job := &rivertype.JobRow{
				ID: 112, Attempt: 3, AttemptedAt: &start, ScheduledAt: start, Kind: "provider_fetch_v1",
				EncodedArgs: []byte(`{"operation_id":"` + operation.String() + `"}`),
			}
			expected := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: start}
			owner := persistence.OperationDiagnosticOwner{OperationID: operation, OperationAttempt: 2}
			var resolved, executed, recorded bool
			store := operationDiagnosticStoreFuncs{
				find: func(_ context.Context, stamp deliverydiagnostic.ExecutionStamp, id uuid.UUID) (persistence.OperationDiagnosticOwner, bool, error) {
					if stamp != expected || id != operation || executed {
						t.Fatalf("captured owner of %s at %+v after worker started=%v", id, stamp, executed)
					}
					resolved = true
					return owner, true, nil
				},
				record: func(ctx context.Context, gotOwner persistence.OperationDiagnosticOwner, stamp deliverydiagnostic.ExecutionStamp, facts deliverydiagnostic.Facts, businessFailed bool) (bool, error) {
					if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil {
						t.Fatalf("diagnostic requires a live, bounded settlement context: %v", ctx.Err())
					}
					if gotOwner.OperationID != owner.OperationID || gotOwner.OperationAttempt != owner.OperationAttempt ||
						stamp != expected || facts.Reason != "http_deadline" || !businessFailed || !executed {
						t.Fatalf("unexpected persistence: owner=%+v stamp=%+v diagnostic=%+v businessFailed=%v", gotOwner, stamp, facts, businessFailed)
					}
					recorded = true
					return tt.saveFailure == nil, tt.saveFailure
				},
			}
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			workerCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := diagnoseDelivery(logger, store)(workerCtx, job, func(ctx context.Context) error {
				stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
				if stamp != expected || !ok || !resolved {
					t.Fatalf("worker did not receive resolved execution: %+v", stamp)
				}
				executed = true
				outcome := deliverydiagnostic.NewOutcome("http_deadline", 0)
				if tt.committed {
					deliverydiagnostic.ReportCommittedFailure(ctx, outcome)
				} else {
					deliverydiagnostic.ReportFailure(ctx, outcome)
				}
				if tt.cancelled {
					cancel()
				}
				return nil
			})
			if recorded == tt.committed || (err != nil) != (tt.saveFailure != nil) || err != nil && strings.Contains(err.Error(), secret) {
				t.Fatalf("recorded=%v middleware return=%v", recorded, err)
			}
		})
	}
}

func TestDetachedDeliveryDoesNotReplaceCommittedRiverOutput(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := time.Now().UTC()
	job := &rivertype.JobRow{ID: 31, Attempt: 1, AttemptedAt: &start}
	store := operationDiagnosticStoreFuncs{output: func(deliverydiagnostic.ExecutionStamp, deliverydiagnostic.DeliveryOutput) {
		t.Fatal("middleware tried to replace committed detached output")
	}}
	for _, workerErr := range []error{nil, errors.New("private error")} {
		err := diagnoseDelivery(logger, store)(t.Context(), job, func(ctx context.Context) error {
			deliverydiagnostic.ReportCommittedRiverFailure(ctx, deliverydiagnostic.Facts{Reason: "http_deadline"})
			return workerErr
		})
		if (err == nil) != (workerErr == nil) {
			t.Fatalf("middleware changed the worker outcome: %v", err)
		}
	}
}

func TestUnknownOwnerLookupFailureIsCounted(t *testing.T) {
	t.Parallel()

	const secret = "private owner lookup failure"
	var logs strings.Builder
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	start := time.Now().UTC()
	job := &rivertype.JobRow{
		ID: 37, Attempt: 1, AttemptedAt: &start,
		EncodedArgs: []byte(`{"operation_id":"` + uuid.New().String() + `"}`),
	}
	store := operationDiagnosticStoreFuncs{
		find: func(context.Context, deliverydiagnostic.ExecutionStamp, uuid.UUID) (persistence.OperationDiagnosticOwner, bool, error) {
			return persistence.OperationDiagnosticOwner{}, false, errors.New(secret)
		},
	}
	err := diagnoseDelivery(logger, store)(t.Context(), job, func(context.Context) error {
		t.Fatal("work ran after owner lookup failed")
		return nil
	})
	output := logs.String()
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(output, secret) ||
		strings.Count(output, `"unclassified_failure":true`) != 1 ||
		!strings.Contains(output, `"execution_stage":"reading_state"`) {
		t.Fatalf("unexpected owner lookup outcome: error=%v logs=%s", err, output)
	}
}
