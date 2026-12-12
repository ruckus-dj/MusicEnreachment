package persistence

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCurrentFirstPublicationStartContention(t *testing.T) {
	t.Parallel()

	lockBusy := &pgconn.PgError{Code: "55P03"}
	for _, tt := range []struct {
		name       string
		cause      error
		contention bool
	}{
		{name: "lock not available", cause: lockBusy, contention: true},
		{name: "serialization failure", cause: &pgconn.PgError{Code: "40001"}, contention: true},
		{name: "deadlock", cause: &pgconn.PgError{Code: "40P01"}, contention: true},
		{name: "constraint violation", cause: &pgconn.PgError{Code: "23505"}},
		{name: "unknown transaction outcome", cause: driver.ErrBadConn},
		{name: "only text matches", cause: errors.New("SQLSTATE 55P03")},
		{name: "joined errors", cause: errors.Join(lockBusy, driver.ErrBadConn)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := currentFirstPublicationStartError(fmt.Errorf("load current plan: %w", tt.cause))
			var contention *CurrentFirstPublicationContentionError
			if got := errors.As(err, &contention); got != tt.contention || !errors.Is(err, tt.cause) {
				t.Fatalf("start error = %v; contention = %t, want %t and original cause", err, got, tt.contention)
			}
		})
	}
}
