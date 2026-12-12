package service

import (
	"fmt"
	"testing"

	"github.com/uptrace/bun/driver/pgdriver"
)

func TestProviderOutcomeNormalizesOnlySafeDiagnosticCodes(t *testing.T) {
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
		{"http_status", 503, "http_status", 503},
		{"http_status", 900, "http_status", 0},
		{"secret-token", 503, "reason_unknown", 0},
	} {
		t.Run(tt.providerCode, func(t *testing.T) {
			got := providerOutcome(tt.providerCode, tt.status)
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
