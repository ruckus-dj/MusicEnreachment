package service

import (
	"database/sql"
	"database/sql/driver"
	"errors"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun/driver/pgdriver"
)

func providerOutcome(code string, status int) deliverydiagnostic.Outcome {
	switch code {
	case "network_failure":
		code = "network_error"
	case "deadline":
		code = "deadline_exceeded"
	case "not_found":
		code = "provider_result_missing"
	case "provider_result_save_failed", "save_failed", "refresh_reservation_failed":
		code = "database_error"
	case "provider_configuration_changed", "configuration_changed", "configuration_unavailable", "source_changed":
		code = "inputs_changed"
	}
	return deliverydiagnostic.NewOutcome(code, status)
}

func providerDatabaseFailure(cause error) bool {
	var postgresState interface{ SQLState() string }
	var postgresError pgdriver.Error
	return errors.As(cause, &postgresState) || errors.As(cause, &postgresError) ||
		errors.Is(cause, driver.ErrBadConn) || errors.Is(cause, sql.ErrConnDone) || errors.Is(cause, sql.ErrTxDone)
}
