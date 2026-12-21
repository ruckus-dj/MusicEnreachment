package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/uptrace/bun/driver/pgdriver"
)

type testSQLStateError string

func (err testSQLStateError) Error() string    { return "database failure" }
func (err testSQLStateError) SQLState() string { return string(err) }

func TestProviderOutcomeNormalizesOnlySafeDiagnosticCodes(t *testing.T) {
	if lookupDeferral(fmt.Errorf("wait for slot: %w", musicbrainz.ErrLookupAdmissionTimeout)) != time.Second ||
		lookupDeferral(&musicbrainz.LookupCooldownError{Remaining: time.Minute}) != time.Minute ||
		lookupDeferral(context.DeadlineExceeded) != 0 || lookupDeferral(musicbrainz.ErrTemporarilyUnavailable) != 0 {
		t.Fatal("only waits before dispatch should preserve the current lookup attempt")
	}
	for _, tt := range []struct {
		providerCode string
		status       int
		reason       string
		httpStatus   int
	}{
		{"provider_result_save_failed", 0, "database_error", 0},
		{"save_failed", 0, "database_error", 0},
		{"provider_configuration_changed", 0, "inputs_changed", 0},
		{"configuration_unavailable", 0, "inputs_changed", 0},
		{"network_failure", 0, "network_error", 0},
		{"deadline", 0, "deadline_exceeded", 0},
		{"retry_window_expired", 0, "retry_window_expired", 0},
		{"invalid_command", 0, "invalid_command", 0},
		{"invalid_input", 0, "invalid_input", 0},
		{"encode_failed", 0, "encode_failed", 0},
		{"http_status", 503, "http_status", 503},
		{"http_status", 900, "http_status", 0},
		{"secret-token", 503, "reason_unknown", 503},
	} {
		t.Run(tt.providerCode, func(t *testing.T) {
			got := providerOutcomeWithCause(tt.providerCode, tt.status, nil)
			if got.Reason != tt.reason || got.HTTPStatus != tt.httpStatus {
				t.Fatalf("outcome = %+v, want %s/HTTP %d", got, tt.reason, tt.httpStatus)
			}
		})
	}
	dbFailure := pgdriver.NewError(map[byte]string{'C': "23000", 'M': "private SQL value"})
	if !providerDatabaseFailure(fmt.Errorf("read saved inputs: %w", dbFailure)) {
		t.Fatal("typed PostgreSQL error was not recognized")
	}
}

func TestProviderOutcomePreservesSQLStateAndDatabaseAction(t *testing.T) {
	cause := deliverydiagnostic.WithDatabaseAction(
		fmt.Errorf("save provider result: %w", testSQLStateError("55P03")),
		deliverydiagnostic.LockPublicationBindingRows,
	)
	got := providerOutcomeWithCause("save_failed", 0, cause)
	if got.Reason != "database_contention" || got.SQLState != "55P03" ||
		got.DatabaseAction != deliverydiagnostic.LockPublicationBindingRows {
		t.Fatalf("outcome = %+v, want database_contention with SQLSTATE 55P03 and the lock action", got)
	}
	if malformed := providerOutcomeWithCause("save_failed", 0, testSQLStateError("bad")); malformed.SQLState != "" {
		t.Fatalf("malformed SQLSTATE was retained: %q", malformed.SQLState)
	}
}

func TestProviderObservedStagePrefersLiveStage(t *testing.T) {
	delivery := provideractivity.Delivery{OperationID: uuid.New(), RiverJobID: 1, Attempt: 1}
	ctx := provideractivity.WithDelivery(context.Background(), delivery)
	if stage := providerObservedStage(ctx); stage != "" {
		t.Fatalf("stage without a marked delivery = %q, want empty", stage)
	}
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageHTTPRequest)
	defer provideractivity.ClearDelivery(delivery)
	if stage := providerObservedStage(ctx); stage != deliverydiagnostic.StageHTTPRequest {
		t.Fatalf("observed stage = %q, want %q", stage, deliverydiagnostic.StageHTTPRequest)
	}
}
