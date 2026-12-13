package deliverydiagnostic

import (
	"errors"

	"github.com/uptrace/bun/driver/pgdriver"
)

// SQLStateOf extracts the code from the database driver without the original
// message, statement, or parameters.
func SQLStateOf(err error) string {
	var state interface{ SQLState() string }
	var postgres pgdriver.Error
	switch {
	case errors.As(err, &state):
		return SafeSQLState(state.SQLState())
	case errors.As(err, &postgres):
		return SafeSQLState(postgres.Field('C'))
	default:
		return ""
	}
}

func IsContentionSQLState(state string) bool {
	switch state {
	case "55P03", "40001", "40P01":
		return true
	default:
		return false
	}
}

type databaseActionError struct {
	action DatabaseAction
	cause  error
}

func (err databaseActionError) Error() string { return err.cause.Error() }
func (err databaseActionError) Unwrap() error { return err.cause }

func WithDatabaseAction(err error, action DatabaseAction) error {
	if err == nil {
		return nil
	}
	return databaseActionError{action: action, cause: err}
}

func DatabaseActionOf(err error) DatabaseAction {
	var marked databaseActionError
	if !errors.As(err, &marked) {
		return ""
	}
	return marked.action.safe()
}
