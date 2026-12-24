//go:build integration

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPublicationPreparationFencesOutputResetAndRetiresQueuedCandidate(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx, cancel := context.WithTimeout(fixture.ctx, 15*time.Second)
		defer cancel()
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}, started: make(chan struct{}, 1), release: make(chan struct{})}
		coordinator := publication.NewCoordinator()
		executor := fixture.newExecutor(coordinator, runner, uuid.New())
		// Reset is the competing administrator, not part of the publication
		// delivery whose SQL the fixture traces.
		admin := persistence.NewSetupManagerRepository(fixture.db)
		reset := NewOutputReset(admin, settings.NewResetFilesystem(), nil).WithPublicationCoordinator(coordinator)
		reset.registry = fixture.registry
		runtime, err := fixture.registry.ReadRuntimeSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		newRoot := filepath.Join(base, "new-output")
		keep := filepath.Join(fixture.output, "published.flac")
		if err := os.WriteFile(keep, []byte("published audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		fixture.startPreparation(t)
		completed := make(chan error, 1)
		go func() {
			completed <- executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1)
		}()
		select {
		case <-runner.started:
		case err := <-completed:
			t.Fatalf("preparation returned before the encoder started: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		tryReset := func() error {
			_, err := reset.ResetRuntime(ctx, runtime.ToolsDirectory, fixture.output, newRoot, settings.RuntimeUpdate{})
			return err
		}
		if err := tryReset(); err == nil || !strings.Contains(err.Error(), "while operations or filesystem claims are active") {
			t.Fatalf("output reset with a live writer = %v; want a claimed-execution refusal", err)
		}
		close(runner.release)
		select {
		case err := <-completed:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		attempt := fixture.readAttempt(t)
		staged := fixture.stagingDirectory(t, attempt)
		if _, err := fixture.db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, fixture.riverJobID); err != nil {
			t.Fatal(err)
		}
		if err := tryReset(); err != nil {
			t.Fatalf("untouched installer must not block output reset: %v", err)
		}
		if fixture.readAttempt(t) != nil {
			t.Fatal("candidate remained installable after reset")
		}
		retired, err := fixture.manager.ListRetiredPublicationStaging(ctx)
		if err != nil || len(retired) != 0 {
			t.Fatalf("registered workspace shouldn't also appear in the reset cleanup journal: %+v, %v", retired, err)
		}
		id := uuid.MustParse(attempt.PreparedCandidate.DirectoryName)
		if err := NewPublicationWorkspaceSweeper(fixture.manager, nil).Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired private staging survived cleanup: %v", err)
		}
		if data, err := os.ReadFile(keep); err != nil || string(data) != "published audio" {
			t.Fatalf("former published file changed: %q, %v", data, err)
		}
		var retained bool
		if err := fixture.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_workspace WHERE id=?)`, id).
			Scan(ctx, &retained); err != nil || retained {
			t.Fatalf("cleanup did not retire the workspace row: retained=%t, err=%v", retained, err)
		}
	})
}

func TestRetiredPublicationStagingSweeperAdvancesPastBlockedJournals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewSetupManagerRepository(db)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	missingRoot := filepath.Join(base, "missing")
	availableRoot := filepath.Join(base, "available")
	if err := os.Mkdir(availableRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	tiedTime := time.Date(2026, 12, 1, 0, 0, 0, 123456000, time.UTC)
	// Nine journals stay blocked, including one with a greater token but
	// earlier timestamp. The last row shares a timestamp with the page boundary.
	for i := 10; i >= 1; i-- {
		oldRoot, state, createdAt := "invalid-old-root", "finished", tiedTime
		switch i {
		case 10:
			createdAt = tiedTime.Add(-time.Microsecond)
		case 9:
			oldRoot, state = availableRoot, "committed"
		case 8:
			oldRoot = missingRoot
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO output_reset_journal
			(token,state,old_root,new_root,created_at,cleanup_outcomes)
			VALUES (?,?,?,?,?,'{"publication_staging":[],"other_evidence":true}')`,
			uuid.UUID{15: byte(i)}, state, oldRoot, base, createdAt); err != nil {
			t.Fatal(err)
		}
	}
	countEvidence := func(want int) {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM output_reset_journal WHERE cleanup_outcomes->'publication_staging' IS NOT NULL`).Scan(ctx, &count); err != nil || count != want {
			t.Fatalf("journals retaining prepared evidence = %d, %v; want %d", count, err, want)
		}
	}
	sweeper := NewRetiredPublicationStagingSweeper(repository)
	for pass, wantPending := range []int{10, 9} {
		err := sweeper.Sweep(ctx)
		if pass == 0 && (err == nil || !strings.Contains(err.Error(), "retired publication staging root is invalid")) {
			t.Fatalf("first pass did not report blocked journals: %v", err)
		}
		if pass == 1 && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("second pass did not preserve the unavailable root: %v", err)
		}
		countEvidence(wantPending)
	}
	var outcomes string
	if err := db.NewRaw(`SELECT cleanup_outcomes::text FROM output_reset_journal WHERE token=?`,
		uuid.UUID{15: 9}).Scan(ctx, &outcomes); err != nil || outcomes != `{"other_evidence": true}` {
		t.Fatalf("cleanup of the committed journal did not preserve unrelated evidence: %q, %v", outcomes, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE output_reset_journal SET old_root=? WHERE token=?`, availableRoot, uuid.UUID{15: 10}); err != nil {
		t.Fatal(err)
	}
	if err := sweeper.Sweep(ctx); err == nil || !strings.Contains(err.Error(), "retired publication staging root is invalid") {
		t.Fatalf("wrapped pass did not retry blocked journals: %v", err)
	}
	countEvidence(8)
}
