//go:build integration

package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationCoverDerivativeRoundTripAndVersionBindingPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	original := sha256.Sum256([]byte("original cover"))
	png := []byte("ready publication cover derivative")

	pending, err := ReadPublicationCoverDerivative(ctx, db, original[:], true)
	if err != nil || pending.State != "" {
		t.Fatalf("missing derivative = %+v, %v; want zero state", pending, err)
	}
	if err := SavePublicationCoverDerivativeReady(ctx, db, original[:], png); err != nil {
		t.Fatalf("save ready derivative: %v", err)
	}
	digest := sha256.Sum256(png)
	metadata, err := ReadPublicationCoverDerivative(ctx, db, original[:], false)
	if err != nil {
		t.Fatalf("read derivative metadata: %v", err)
	}
	if metadata.State != PublicationCoverDerivativeReady || metadata.Bytes != nil ||
		!bytes.Equal(metadata.SHA256, digest[:]) || metadata.Size != int64(len(png)) {
		t.Fatalf("derivative metadata = %+v, want state/digest/size without bytes", metadata)
	}
	full, err := ReadPublicationCoverDerivative(ctx, db, original[:], true)
	if err != nil {
		t.Fatalf("read derivative bytes: %v", err)
	}
	if !bytes.Equal(full.Bytes, png) {
		t.Fatalf("derivative bytes = %q, want %q", full.Bytes, png)
	}

	// The same ready result is idempotent, but different bytes never replace it.
	if err := SavePublicationCoverDerivativeReady(ctx, db, original[:], png); err != nil {
		t.Fatalf("resave identical ready derivative: %v", err)
	}
	if err := SavePublicationCoverDerivativeReady(ctx, db, original[:], []byte("different")); !errors.Is(err, ErrPublicationCoverDerivativeConflict) {
		t.Fatalf("replace ready derivative error = %v, want conflict", err)
	}

	// A receipt bound to another transform version reads that version, not the
	// current one, and the two rows remain independent.
	other := []byte("version two publication cover derivative")
	if err := savePublicationCoverDerivativeReadyVersion(ctx, db, original[:], 2, other); err != nil {
		t.Fatalf("save version two derivative: %v", err)
	}
	versionTwo, err := readPublicationCoverDerivativeVersion(ctx, db, original[:], 2, true)
	if err != nil || !bytes.Equal(versionTwo.Bytes, other) {
		t.Fatalf("version two derivative = %+v, %v; want its own bytes", versionTwo, err)
	}
	versionOne, err := readPublicationCoverDerivativeVersion(ctx, db, original[:], PublicationCoverTransformVersion, true)
	if err != nil || !bytes.Equal(versionOne.Bytes, png) {
		t.Fatalf("current derivative after version two insert = %+v, %v; want version one", versionOne, err)
	}

	if err := SavePublicationCoverDerivativeUnusable(ctx, db, original[:]); !errors.Is(err, ErrPublicationCoverDerivativeConflict) {
		t.Fatalf("replace ready derivative with unusable result: %v; want conflict", err)
	}
}

func TestPublicationCoverDerivativeEvidenceIndependencePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.CheckOptimisticSQL(t, testpostgres.OpenMigrated(t))
	ctx := t.Context()
	selected := sha256.Sum256([]byte("selected cover"))
	other := sha256.Sum256([]byte("other cover"))
	guard, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Rollback() }()
	if before, err := ReadPublicationCoverDerivative(ctx, guard, selected[:], false); err != nil || before.State != "" {
		t.Fatalf("initial derivative = %v, %v", before.State, err)
	}
	withShortLockTimeout := func(write func(bun.Tx) error) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
				return err
			}
			return write(tx)
		})
	}
	if err := withShortLockTimeout(func(tx bun.Tx) error {
		return SavePublicationCoverDerivativeUnusable(ctx, tx, other[:])
	}); err != nil {
		t.Fatalf("unrelated digest could not commit: %v", err)
	}
	if err := withShortLockTimeout(func(tx bun.Tx) error {
		return savePublicationCoverDerivativeReadyVersion(ctx, tx, selected[:], PublicationCoverTransformVersion+1, []byte("new transform"))
	}); err != nil {
		t.Fatalf("unrelated transform version could not commit: %v", err)
	}
	err = withShortLockTimeout(func(tx bun.Tx) error {
		return SavePublicationCoverDerivativeReady(ctx, tx, selected[:], []byte("current transform"))
	})
	if err != nil {
		t.Fatalf("reader blocked the first committed derivative: %v", err)
	}
	pending, err := ReadPublicationCoverDerivative(ctx, guard, selected[:], false)
	if err != nil || pending.State != "" {
		t.Fatalf("read guarded absence = %v, %v", pending.State, err)
	}
	if err := guard.Commit(); err != nil {
		t.Fatal(err)
	}
	if after, err := ReadPublicationCoverDerivative(ctx, db, selected[:], false); err != nil || after.State != PublicationCoverDerivativeReady {
		t.Fatalf("fresh derivative = %v, %v", after.State, err)
	}
}

func TestPublicationCoverDerivativeUnusableIsTerminalPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	original := sha256.Sum256([]byte("unusable cover"))
	if err := SavePublicationCoverDerivativeUnusable(ctx, db, original[:]); err != nil {
		t.Fatalf("save unusable derivative: %v", err)
	}
	result, err := ReadPublicationCoverDerivative(ctx, db, original[:], true)
	if err != nil {
		t.Fatalf("read unusable derivative: %v", err)
	}
	if result.State != PublicationCoverDerivativeUnusable || len(result.Bytes) != 0 || len(result.SHA256) != 0 || result.Size != 0 {
		t.Fatalf("unusable derivative = %+v, want state only", result)
	}
	if err := SavePublicationCoverDerivativeUnusable(ctx, db, original[:]); err != nil {
		t.Fatalf("resave unusable derivative: %v", err)
	}
	if err := SavePublicationCoverDerivativeReady(ctx, db, original[:], []byte("late png")); !errors.Is(err, ErrPublicationCoverDerivativeConflict) {
		t.Fatalf("ready after unusable error = %v, want conflict", err)
	}
}
