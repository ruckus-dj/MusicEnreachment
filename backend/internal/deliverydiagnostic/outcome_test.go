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
	if got, ok := read(); !ok || got != (Outcome{Reason: "retry_window_expired"}) {
		t.Fatalf("first outcome = %+v, %t", got, ok)
	}
	if got, ok := readRetry(); !ok || got != (Outcome{Reason: "http_status"}) {
		t.Fatalf("retry outcome = %+v, %t", got, ok)
	}
}
