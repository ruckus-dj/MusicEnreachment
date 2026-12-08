//go:build integration

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/color"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPublicationCoverDerivativeEnsureUsesLockedConnectionUnderSinglePoolSlot(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	// The preparer must not need a second connection while it owns the per-digest
	// session lock; otherwise a one-connection pool would deadlock.
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	repository := persistence.NewLibraryRepository(db)
	preparer := NewPublicationCoverDerivatives(repository)
	original := audioUpgradeImage(t, "image/png", color.RGBA{A: 255})
	conversions := 0
	preparer.render = func(ctx context.Context, data []byte, dimension int) ([]byte, error) {
		conversions++
		return renderArtworkThumbnail(ctx, data, dimension)
	}
	if err := preparer.Ensure(ctx, original); err != nil {
		t.Fatalf("ensure derivative under single connection: %v", err)
	}
	if conversions != 1 {
		t.Fatalf("rendered %d times, want one", conversions)
	}
	digest := sha256.Sum256(original)
	ready, err := repository.ReadPublicationCoverDerivative(ctx, digest[:], true)
	if err != nil {
		t.Fatalf("read ready derivative: %v", err)
	}
	if ready.State != persistence.PublicationCoverDerivativeReady || len(ready.Bytes) == 0 {
		t.Fatalf("derivative = %+v, want ready bytes", ready)
	}
}

func TestPublicationCoverDerivativeEnsureRecordsUnusableTerminalState(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	repository := persistence.NewLibraryRepository(db)
	preparer := NewPublicationCoverDerivatives(repository)
	original := []byte("permanently unusable cover")
	conversions := 0
	preparer.render = func(context.Context, []byte, int) ([]byte, error) {
		conversions++
		return nil, fmt.Errorf("native conversion: %w", artwork.ErrThumbnailImageUnusable)
	}
	if err := preparer.Ensure(ctx, original); err != nil {
		t.Fatalf("ensure unusable derivative = %v, want settled nil", err)
	}
	if conversions != 1 {
		t.Fatalf("rendered unusable image %d times, want one", conversions)
	}
	digest := sha256.Sum256(original)
	unusable, err := repository.ReadPublicationCoverDerivative(ctx, digest[:], false)
	if err != nil {
		t.Fatalf("read unusable derivative: %v", err)
	}
	if unusable.State != persistence.PublicationCoverDerivativeUnusable {
		t.Fatalf("derivative state = %q, want unusable", unusable.State)
	}

	// A restart must observe the durable terminal state and never call native
	// conversion for the same original again.
	restarted := NewPublicationCoverDerivatives(persistence.NewLibraryRepository(db))
	restarted.render = func(context.Context, []byte, int) ([]byte, error) {
		t.Fatal("restarted preparer reran native conversion for an unusable image")
		return nil, nil
	}
	if err := restarted.Ensure(ctx, original); err != nil {
		t.Fatalf("ensure settled unusable derivative after restart: %v", err)
	}
}

func TestPublicationCoverDerivativeEnsureDoesNotPersistTransientFailure(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	repository := persistence.NewLibraryRepository(db)
	preparer := NewPublicationCoverDerivatives(repository)
	original := audioUpgradeImage(t, "image/png", color.RGBA{A: 255})
	preparer.render = func(context.Context, []byte, int) ([]byte, error) {
		return nil, errors.New("temporary staging failure")
	}
	if err := preparer.Ensure(ctx, original); err == nil {
		t.Fatal("transient conversion failure was reported as settled")
	}
	digest := sha256.Sum256(original)
	pending, err := repository.ReadPublicationCoverDerivative(ctx, digest[:], false)
	if err != nil {
		t.Fatalf("read derivative after transient failure: %v", err)
	}
	if pending.State != "" {
		t.Fatalf("transient failure was persisted as %q", pending.State)
	}
}
