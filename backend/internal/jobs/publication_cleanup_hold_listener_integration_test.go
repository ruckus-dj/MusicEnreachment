//go:build integration

package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPublicationCleanupHoldListenerRetriesGatedReleaseOnReconnect(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}

	var gated, released atomic.Bool
	gated.Store(true)
	subscribed := make(chan struct{})
	dispatchFailed := make(chan error, 1)
	catchUpFailed := make(chan error, 1)
	resumed := make(chan struct{}, 1)
	done := make(chan struct{})
	origin := uuid.New()
	go func() {
		defer close(done)
		RunPublicationCleanupHoldListener(ctx, config, func(_ context.Context, got, _, _ uuid.UUID) error {
			if got != origin {
				err := errors.New("unexpected origin")
				dispatchFailed <- err
				return err
			}
			released.Store(true) // The committed release remains available for catch-up.
			dispatchFailed <- persistence.ErrToolInstallationActive
			return persistence.ErrToolInstallationActive
		}, func(context.Context) error {
			if !released.Load() {
				close(subscribed)
				return nil
			}
			if gated.Load() {
				catchUpFailed <- persistence.ErrToolInstallationActive
				return persistence.ErrToolInstallationActive
			}
			resumed <- struct{}{}
			return nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-subscribed:
	case <-ctx.Done():
		t.Fatal("listener did not subscribe")
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_notify(?, ?)`, persistence.PublicationCleanupHoldWakeChannel, "origin:"+origin.String()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-dispatchFailed:
		if !errors.Is(err, persistence.ErrToolInstallationActive) {
			t.Fatalf("dispatch: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("release was not dispatched")
	}
	select {
	case err := <-catchUpFailed:
		if !errors.Is(err, persistence.ErrToolInstallationActive) {
			t.Fatalf("catch-up: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("gated release was not retried on reconnect")
	}
	gated.Store(false)
	select {
	case <-resumed:
	case <-ctx.Done():
		t.Fatal("release did not resume on reconnect without another notification")
	}
}
