//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

func assertPublicationInstallEndpointCount(t *testing.T, db *bun.DB, operationID uuid.UUID, want int) {
	t.Helper()
	var count int
	err := db.NewRaw(`SELECT count(*) FROM publication_install_endpoint WHERE operation_id=?`, operationID).Scan(t.Context(), &count)
	if err != nil || count != want {
		t.Fatalf("publication installation endpoint count = %d, %v; want %d", count, err, want)
	}
}

func TestPublicationInstallEndpointsRejectOverlapOutsidePreparedSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	writer := newPublicationExecutionFixture(t)
	preparedWriter := newPublicationExecutionFixtureWithDatabase(t, writer.db, "prepared")
	root := t.TempDir()
	path := "album/track.flac"
	first := publicationInstallScope{
		Root:   root,
		Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: "ordinary.flac", RelativePath: path},
	}
	next := publicationInstallScope{
		Root:   root,
		Target: publicationInstallEndpoint{PositionID: preparedWriter.guard.ExpectedPositionID, CanonicalKey: "prepared.flac", RelativePath: path},
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	err := writer.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var before int
		if err := tx.NewRaw(`SELECT count(*) FROM publication_install_endpoint`).Scan(ctx, &before); err != nil || before != 0 {
			t.Fatalf("endpoint snapshot = %d, %v", before, err)
		}
		var want error
		release, want = seedDestructiveConsumerPermit(t, writer.db, writer.guard, false, first)
		if err := writer.db.RunInTx(ctx, nil, func(ctx context.Context, probe bun.Tx) error {
			return readPublicationInstallEndpointConflictsTx(ctx, probe, writer.guard.Epoch, uuid.Nil, next.Target)
		}); !errors.Is(err, want) {
			t.Fatalf("new transaction did not see winning permit: %v", err)
		}
		if err := readPublicationInstallEndpointConflictsTx(ctx, tx, writer.guard.Epoch, uuid.Nil, next.Target); err != nil {
			t.Fatalf("older repeatable-read snapshot saw winning permit: %v", err)
		}
		return insertPublicationInstallEndpoints(ctx, tx, preparedWriter.guard.Epoch, preparedWriter.guard.OperationID, "prepared", next)
	})
	if deliverydiagnostic.SQLStateOf(err) != "40001" {
		t.Fatalf("admission did not reject a committed endpoint outside its snapshot: %v", err)
	}
	assertPublicationInstallEndpointCount(t, writer.db, preparedWriter.guard.OperationID, 0)
	err = writer.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertPublicationInstallEndpoints(ctx, tx, preparedWriter.guard.Epoch, preparedWriter.guard.OperationID, "prepared", next)
	})
	if !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("conditional insert did not reject a visible conflicting endpoint: %v", err)
	}
	assertPublicationInstallEndpointCount(t, writer.db, preparedWriter.guard.OperationID, 0)
	assertPublicationInstallEndpointCount(t, writer.db, writer.guard.OperationID, 3)
}
