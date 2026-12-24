package main

import (
	"context"
	"fmt"
	"io"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun/driver/pgdriver"
)

type silentControlLogger struct{}

func (silentControlLogger) Printf(context.Context, string, ...any) {}

// This mode is exclusive to the diagnostic process. Never emit DSN, driver
// messages, query errors, panic values, collection counts or digests.
func runSelfCheck(dsn string, output io.Writer) int {
	status := compareMatchingControl(dsn)
	if _, err := fmt.Fprintln(output, status); err != nil {
		return 1
	}
	switch status {
	case "equal":
		return 0
	case "different":
		return 3
	default:
		return 1
	}
}

func compareMatchingControl(dsn string) (status string) {
	defer func() {
		if recover() != nil {
			status = "error"
		}
	}()
	logger := pgdriver.Logger
	pgdriver.Logger = silentControlLogger{}
	defer func() { pgdriver.Logger = logger }()
	db := openReplayDatabase(dsn)
	defer func() {
		if db.Close() != nil {
			status = "error"
		}
	}()
	ctx := context.Background()
	first, err := persistence.ReadMatchingControl(ctx, db)
	if err != nil {
		return "error"
	}
	second, err := persistence.ReadMatchingControl(ctx, db)
	if err != nil {
		return "error"
	}
	if !first.SameSnapshot(second) {
		return "different"
	}
	return "equal"
}
