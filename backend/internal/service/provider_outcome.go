package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/uptrace/bun/driver/pgdriver"
)

// providerOutcomeWithCause keeps facts known at the failure site before the
// reason is reduced to a safe allowlisted code.
func providerOutcomeWithCause(code string, status int, cause error) deliverydiagnostic.Outcome {
	outcome := deliverydiagnostic.NewOutcome(providerReason(code), status)
	if cause != nil {
		facts := deliverydiagnostic.FactsOf(cause)
		outcome.DurationMS, outcome.DurationBasis = facts.DurationMS, facts.DurationBasis
		outcome.SQLState = deliverydiagnostic.SQLStateOf(cause)
		outcome.DatabaseAction = deliverydiagnostic.DatabaseActionOf(cause)
		if outcome.Reason == "database_error" && deliverydiagnostic.IsContentionSQLState(outcome.SQLState) {
			outcome.Reason = "database_contention"
		}
	}
	return outcome
}

func providerOutcomeAtStage(outcome deliverydiagnostic.Outcome, stage deliverydiagnostic.Stage) deliverydiagnostic.Outcome {
	outcome.Stage = stage
	switch stage {
	case deliverydiagnostic.StageReadingCache:
		outcome.Role = deliverydiagnostic.RoleProviderCache
	case deliverydiagnostic.StageSavingResult:
		outcome.Action = deliverydiagnostic.ActionPersistResult
		outcome.Role = deliverydiagnostic.RoleProviderCache
	case deliverydiagnostic.StageHTTPRequest:
		outcome.Action = deliverydiagnostic.ActionProviderRequest
		outcome.Role = deliverydiagnostic.RoleProviderResponse
	case deliverydiagnostic.StageProcessingResponse:
		outcome.Role = deliverydiagnostic.RoleProviderResponse
	}
	return outcome
}

func providerFailureOutcome(ctx context.Context, outcome deliverydiagnostic.Outcome) deliverydiagnostic.Outcome {
	outcome = outcome.Safe()
	if outcome.Reason == "" {
		outcome.Reason = "reason_unknown"
	}
	if outcome.Stage == "" {
		outcome.Stage = deliverydiagnostic.LastStage(ctx)
	}
	if outcome.Impact == "" {
		outcome.Impact = deliverydiagnostic.ImpactFailed
	}
	return outcome
}

func providerReason(code string) string {
	switch code {
	case "network_failure":
		code = "network_error"
	case "deadline":
		code = "deadline_exceeded"
	case "not_found":
		code = "provider_result_missing"
	case "provider_result_save_failed", "save_failed", "refresh_reservation_failed":
		code = "database_error"
	case "configuration_unavailable":
		code = "provider_unavailable"
	case "provider_configuration_changed", "configuration_changed", "source_changed":
		code = "reason_unknown"
	}
	return code
}

func providerDatabaseFailure(cause error) bool {
	var postgresState interface{ SQLState() string }
	var postgresError pgdriver.Error
	return errors.As(cause, &postgresState) || errors.As(cause, &postgresError) ||
		errors.Is(cause, driver.ErrBadConn) || errors.Is(cause, sql.ErrConnDone) || errors.Is(cause, sql.ErrTxDone)
}

// providerObservedStage reports the last stage the delivery actually entered,
// preferring a live provider stage over a completed stage's failure marker.
func providerObservedStage(ctx context.Context) deliverydiagnostic.Stage {
	delivery, ok := provideractivity.DeliveryFromContext(ctx)
	if !ok {
		return ""
	}
	if stage, active := provideractivity.CurrentStage(delivery); active {
		return deliverydiagnostic.Stage(stage)
	}
	return deliverydiagnostic.Stage(provideractivity.FailedStage(ctx))
}
