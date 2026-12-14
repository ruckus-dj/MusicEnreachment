//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationSourceHoldRejectsInvalidationDuringInsertPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := testpostgres.OpenMigratedWithRiver(t)
	initializeRiver(t, ctx, db)
	fixture := newFirstAdmissionFixture(t, ctx, db)
	request := sourceHoldAdmissionRequest(t, fixture, "source-hold-invalidation")
	invalidation, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	if _, err := invalidation.ExecContext(ctx, `SELECT id FROM source_location WHERE id=? FOR UPDATE`, fixture.locationID); err != nil {
		t.Fatal(err)
	}
	if _, err := invalidation.ExecContext(ctx, `SELECT id FROM source_analysis_work WHERE id=? FOR UPDATE`, fixture.workID); err != nil {
		t.Fatal(err)
	}

	inserter := new(publicationAdmissionInserter)
	done := make(chan error, 1)
	go func() {
		_, err := fixture.repo.AdmitPublication(ctx, request, inserter)
		done <- err
	}()
	assertPublicationSourceWriteWait(t, ctx, db, pid, done, "INSERT INTO publication_source_hold")
	if detached, err := detachChangedSourceAnalysisWork(ctx, invalidation, fixture.workID, fixture.locationID); err != nil || !detached {
		t.Fatalf("invalidate source work: detached=%v, error=%v", detached, err)
	}
	if err := invalidation.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("source hold admitted across committed invalidation: %v", err)
	}
	assertNoAdmissionArtifacts(t, ctx, db, request, nil)
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE id=?`, inserter.id).Scan(ctx, &jobs); err != nil || inserter.id == 0 || jobs != 0 {
		t.Fatalf("late conflict did not roll back River delivery: id=%d rows=%d error=%v", inserter.id, jobs, err)
	}
}

func TestPublicationSourceHoldExcludesCleanupOwnerPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := testpostgres.OpenMigratedWithRiver(t)
	initializeRiver(t, ctx, db)
	fixture := newFirstAdmissionFixture(t, ctx, db)
	request := sourceHoldAdmissionRequest(t, fixture, "source-hold-cleanup")
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('publication_remove_sources','true') ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}

	inserter := new(publicationAdmissionInserter)
	input, err := request.prepareAdmission(inserter)
	if err != nil {
		t.Fatal(err)
	}
	publisher, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	if _, err := fixture.repo.admitPublicationTx(ctx, publisher, request, input, uuid.New(), inserter); err != nil {
		t.Fatal(err)
	}
	cleanupRequest := PublicationSourceCleanupAdmission{
		PositionID: request.PositionID, ExpectedGeneration: *request.ExpectedGeneration, ExpectedEpoch: fixture.epoch,
	}
	cleanupInserter := new(publicationSourceCleanupTestInserter)
	done := make(chan error, 1)
	var skipped PublicationSourceCleanupAdmissionResult
	go func() {
		var err error
		skipped, err = fixture.repo.AdmitPublicationSourceCleanup(ctx, cleanupRequest, cleanupInserter)
		done <- err
	}()
	assertPublicationSourceWriteWait(t, ctx, db, pid, done, "INSERT INTO publication_source_lifecycle")
	if err := publisher.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if err != nil || skipped.OperationID != uuid.Nil || len(skipped.Blockers) != 1 || skipped.Blockers[0] != "source is protected by a publication hold" {
		t.Fatalf("cleanup admitted while source was held: %+v, %v", skipped, err)
	}

	// Once the hold is released, admit cleanup first. A later publish attempt
	// must see that owner rather than taking a competing durable hold.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold WHERE hold_uuid=?`, request.Source.HoldUUID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE position_id=?`, request.PositionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cleanup, cleanupPID := beginPublicationNamespaceBlocker(t, ctx, db)
	if err := AcquireOutputAdmissionGate(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	if err := lockPublicationSourceCleanupPolicy(ctx, cleanup, true); err != nil {
		t.Fatal(err)
	}
	if err := lockSourceMutationCompatibility(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	admitted, err := fixture.repo.admitPublicationSourceCleanupTx(ctx, cleanup, cleanupRequest, cleanupInserter)
	if err != nil || admitted.OperationID == uuid.Nil {
		t.Fatalf("cleanup remained blocked after hold release: %+v, %v", admitted, err)
	}
	request.CandidateGeneration = uuid.New()
	done = make(chan error, 1)
	go func() {
		_, err := fixture.repo.AdmitPublication(ctx, request, new(publicationAdmissionInserter))
		done <- err
	}()
	assertPublicationSourceWriteWait(t, ctx, db, cleanupPID, done, "INSERT INTO publication_source_lifecycle")
	if err := cleanup.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("publication took a cleanup-owned source: %v", err)
	}
	var revisions []int64
	if err := db.NewRaw(`SELECT revision FROM publication_source_lifecycle
		WHERE (identity_kind='location' AND identity_id=?) OR (identity_kind='work' AND identity_id=?)`,
		fixture.locationID, fixture.workID).Scan(ctx, &revisions); err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 || revisions[0] != 2 || revisions[1] != 2 {
		t.Fatalf("expected one committed revision per winner on both identities, got %v", revisions)
	}
}

func assertPublicationSourceWriteWait(t *testing.T, ctx context.Context, db *bun.DB, pid int, done <-chan error, prefix string) {
	t.Helper()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
	var query string
	if err := db.NewRaw(`SELECT query FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))`,
		pid).Scan(ctx, &query); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(query, prefix) {
		t.Fatalf("source admission waited on %q, want %q", query, prefix)
	}
}

func sourceHoldAdmissionRequest(t *testing.T, fixture *firstAdmissionFixture, scope string) PublicationAdmission {
	t.Helper()
	request := seedSourceRepublishAdmissionFixture(t, fixture, scope).request
	input, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil {
		t.Fatal(err)
	}
	input.Version = PublicationInputsVersion
	input.InitialLyrics = &input.SourceRepublish.LyricsAuthority
	input.SourceRepublish = nil
	request.FrozenInputs = mustJSON(input)
	return request
}
