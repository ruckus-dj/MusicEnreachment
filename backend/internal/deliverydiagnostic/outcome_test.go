package deliverydiagnostic

import (
	"context"
	"testing"
)

func TestOutcomeIsIsolatedFromOtherDeliveriesAndFromLiveStage(t *testing.T) {
	ctx, read := WithOutcome(t.Context())
	retryCtx, readRetry := WithOutcome(t.Context())
	ReportFailure(context.WithoutCancel(ctx), Outcome{Reason: "retry_window_expired", HTTPStatus: 503})
	// A second report cannot overwrite the original settled failure.
	ReportFailure(ctx, Outcome{Reason: "http_status", HTTPStatus: 503})
	ReportFailure(retryCtx, Outcome{Reason: "http_status", HTTPStatus: 800})
	if got, ok := read(); !ok || got != (Outcome{Reason: "retry_window_expired", HTTPStatus: 503}) {
		t.Fatalf("first outcome = %+v, %t", got, ok)
	}
	if got, ok := readRetry(); !ok || got != (Outcome{Reason: "http_status"}) {
		t.Fatalf("retry outcome = %+v, %t", got, ok)
	}
}

func TestOutcomeSnapshotsSafeFactsAndSecondaryCause(t *testing.T) {
	ctx, read := WithOutcome(t.Context())
	ConfirmStage(ctx, StagePreparingFile)
	cleanup := Facts{Reason: "private cleanup", Stage: StageCleaningUp, HTTPStatus: 900, OSCode: 13}
	cleanup.Cleanup = &cleanup // No recursion or unbounded metadata.
	ReportFailure(ctx, Outcome{
		Reason: "private primary", HTTPStatus: 206, Cleanup: &cleanup,
		Action: "private action", Role: RoleWriterMarker, SQLState: "23505", OSCode: 13,
	})
	ConfirmStage(ctx, StageInstallingFile)
	cleanup.OSCode = 0
	got, ok := read()
	if !ok || got.Reason != "reason_unknown" || got.Action != "" || got.Stage != StagePreparingFile ||
		got.HTTPStatus != 206 || got.OSCode != 13 || got.SQLState != "23505" || got.Role != RoleWriterMarker {
		t.Fatalf("unexpected primary diagnostic: %+v", got)
	}
	if got.Cleanup == nil || got.Cleanup.Reason != "reason_unknown" || got.Cleanup.Stage != StageCleaningUp ||
		got.Cleanup.HTTPStatus != 0 || got.Cleanup.OSCode != 13 || got.Cleanup.Cleanup != nil {
		t.Fatalf("unexpected secondary diagnostic: %+v", got.Cleanup)
	}
	got.Cleanup.OSCode = 0
	again, _ := read()
	if again.Cleanup == nil || again.Cleanup.OSCode != 13 {
		t.Fatalf("read returned mutable carrier state: %+v", again.Cleanup)
	}
}
