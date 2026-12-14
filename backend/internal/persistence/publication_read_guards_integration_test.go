//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationReleaseBindingGuardFencesAbsentAndExistingBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	provider, edition, otherEdition := uuid.New(), uuid.New(), uuid.New()
	release := seedReleaseCoverRelease(t, db, ctx)
	otherRelease := seedReleaseCoverRelease(t, db, ctx)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Edition'),(?,?,?,'Other')`,
		edition, provider, edition.String(), otherEdition, provider, otherEdition.String())
	const insert = `INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method) VALUES (?,?,?,'manual')`
	const remove = `DELETE FROM provider_local_release WHERE local_release_id=?`

	t.Run("empty binding cannot be inserted", func(t *testing.T) {
		guard, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = guard.Rollback() }()
		if err := lockPublicationReleaseBinding(ctx, guard, release); err != nil {
			t.Fatal(err)
		}
		if err := publicationGuardWriteWithTimeout(ctx, db, insert, provider, otherEdition, otherRelease); err != nil {
			t.Fatalf("disjoint release binding was blocked: %v", err)
		}
		assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db, insert, provider, edition, release))
	})
	exec(insert, provider, edition, release)

	t.Run("existing binding cannot be removed", func(t *testing.T) {
		guard, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = guard.Rollback() }()
		if err := lockPublicationReleaseBinding(ctx, guard, release); err != nil {
			t.Fatal(err)
		}
		if err := publicationGuardWriteWithTimeout(ctx, db, remove, otherRelease); err != nil {
			t.Fatalf("disjoint release detach was blocked: %v", err)
		}
		assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db, remove, release))
	})
}

func TestPublicationProjectionGuardCoordinatesWithRefreshForAbsentGraph(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	provider, wanted, other := uuid.New(), uuid.NewString(), uuid.NewString()
	reader, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }()
	proof := musicBrainzGraphCapture{sourceID: provider}
	if err := proof.observe(ctx, reader, "release", wanted); err != nil {
		t.Fatal(err)
	}
	write := func(cacheKey string) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			kind, key, _ := musicBrainzDirectLookupKey(cacheKey)
			writer := musicBrainzGraphCapture{sourceID: provider}
			if err := writer.observe(ctx, tx, kind, key); err != nil {
				return err
			}
			return writer.advance(ctx, tx)
		})
	}
	if err := write("release-lookup:" + other); err != nil {
		t.Fatalf("unrelated release response was blocked: %v", err)
	}
	if err := write("recording-lookup:" + wanted); err != nil {
		t.Fatalf("same MBID in a different kind was blocked: %v", err)
	}
	if err := validatePublicationProjection(ctx, reader, &proof); err != nil {
		t.Fatal(err)
	}
	if err := write("release-lookup:" + wanted); err != nil {
		t.Fatal(err)
	}
	if err := validatePublicationProjection(ctx, reader, &proof); !errors.Is(err, errPublicationProjectionChanged) {
		t.Fatalf("accepted stale projection: %v", err)
	}
	if err := reader.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := write("release-lookup:" + wanted); err != nil {
		t.Fatalf("same release remained blocked after the guard committed: %v", err)
	}
}

func TestPublicationNoopRejectsChangedBindingWithoutLosingPendingWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := preparePendingGraphFixture(t)
	replacement := uuid.New()
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title)
			VALUES (?,?,?,'Replacement binding')`, replacement, fixture.source.ProviderID, replacement.String()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE provider_local_release SET provider_release_id=?
			WHERE provider_id=? AND local_release_id=?`, replacement, fixture.source.ProviderID, fixture.release)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	acknowledged, err := fixture.repo.AcknowledgePublicationReconciliationNoop(ctx, fixture.guard, fixture.witness)
	if err != nil || acknowledged {
		t.Fatalf("no-op acknowledgement after relink = %v, %v; want false, nil", acknowledged, err)
	}
	guard, err := fixture.repo.ReadPendingPublicationUpdate(ctx, fixture.guard.OutputEpoch, fixture.position)
	if err != nil || guard == nil || *guard != fixture.guard {
		t.Fatalf("rejected no-op lost pending reconciliation: guard=%+v, error=%v", guard, err)
	}
}

func TestPublicationAdmissionRechecksMatchingBridgeAfterPositionLock(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := preparePublicationResultFixture(t)
	old, claimID, source, _ := seedMatchingRecheckMove(t, fixture, t.TempDir(), false)
	recheckID := seedMatchingRecheckBatch(t, fixture.db, source)
	predecessor, err := matchingRecheckMoveWitness(old, claimID, "")
	if err != nil {
		t.Fatal(err)
	}
	bridge, pid := beginPublicationNamespaceBlocker(t, ctx, fixture.db)
	if _, err := bridge.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, old.PositionID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		repo := NewSetupManagerRepository(fixture.db)
		done <- fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := repo.admitPublicationTx(ctx, tx, PublicationAdmission{
				PositionID: old.PositionID, ExpectedEpoch: old.Epoch, ExpectedGeneration: &old.Generation,
			}, PublicationInputs{}, uuid.New(), new(publicationAdmissionInserter))
			return err
		})
	}()
	waitForPublicationNamespaceBlocker(t, ctx, fixture.db, pid, done)
	if _, err := bridge.ExecContext(ctx, `INSERT INTO matching_local_recheck_publication(operation_id,recheck_id,output_epoch,
		position_id,candidate_generation,predecessor_position_id,predecessor_generation,predecessor_claim_id,same_path,predecessor_snapshot)
		VALUES (?,?,?,?,?,?,?,?,false,?::jsonb)`, fixture.guard.OperationID, recheckID, old.Epoch, fixture.guard.ExpectedPositionID,
		fixture.guard.CandidateGeneration, old.PositionID, old.Generation, claimID, string(predecessor)); err != nil {
		t.Fatal(err)
	}
	if err := bridge.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) || !strings.Contains(err.Error(), "unsettled matching recheck") {
		t.Fatalf("publication admission passed stale membership predicate: %v", err)
	}
}

func publicationGuardWriteWithTimeout(ctx context.Context, db *bun.DB, query string, args ...any) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

func assertPublicationLockTimeout(t *testing.T, err error) {
	t.Helper()
	var pgerr *pgconn.PgError
	if !errors.As(err, &pgerr) || pgerr.Code != "55P03" {
		t.Fatalf("same-scope write error = %v, want lock_not_available", err)
	}
}
