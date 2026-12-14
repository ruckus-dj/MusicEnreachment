//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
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
			return checkPublicationInstallEndpointConflictsTx(ctx, probe, writer.guard.Epoch, uuid.Nil, next.Target)
		}); !errors.Is(err, want) {
			t.Fatalf("new transaction did not see winning permit: %v", err)
		}
		if err := checkPublicationInstallEndpointConflictsTx(ctx, tx, writer.guard.Epoch, uuid.Nil, next.Target); err != nil {
			t.Fatalf("older repeatable-read snapshot saw winning permit: %v", err)
		}
		candidate := validPreparedCandidateForTest(t)
		guard := preparedWriter.guard
		guard.PreparedCandidateLeaseDirectory = candidate.DirectoryName
		permit := preparedPublicationInstall{token: uuid.New()}
		return permit.admit(ctx, tx, guard, &TrackPublicationAttempt{PreparedCandidate: &candidate}, candidate.Result, next)
	})
	if !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("admission overlapped committed exact path outside snapshot: %v", err)
	}
	var retained int
	if err := writer.db.NewRaw(`SELECT count(*) FROM publication_prepared_install_permit WHERE operation_id=?`,
		preparedWriter.guard.OperationID).Scan(ctx, &retained); err != nil || retained != 0 {
		t.Fatalf("conflicting permit survived: %d, %v", retained, err)
	}
	assertPublicationInstallEndpointCount(t, writer.db, preparedWriter.guard.OperationID, 0)
	assertPublicationInstallEndpointCount(t, writer.db, writer.guard.OperationID, 3)
}
