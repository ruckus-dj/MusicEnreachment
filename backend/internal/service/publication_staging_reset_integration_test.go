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
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestPublicationPreparationFencesOutputResetAndRetiresQueuedCandidate(t *testing.T) {
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx, cancel := context.WithTimeout(fixture.ctx, 15*time.Second)
		defer cancel()
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}, started: make(chan struct{}, 1), release: make(chan struct{})}
		coordinator := publication.NewCoordinator()
		executor := fixture.newExecutor(coordinator, runner, uuid.New())
		reset := NewOutputReset(fixture.manager, settings.NewResetFilesystem(), nil).WithPublicationCoordinator(coordinator)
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
		if err != nil || len(retired) != 1 || len(retired[0].Directories) != 1 || retired[0].Directories[0].DirectoryName != attempt.PreparedCandidate.DirectoryName {
			t.Fatalf("retired candidate was not journaled with its exact identity: %+v, %v", retired, err)
		}
		if err := executor.SweepPublicationStaging(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired private staging survived cleanup: %v", err)
		}
		if data, err := os.ReadFile(keep); err != nil || string(data) != "published audio" {
			t.Fatalf("former published file changed: %q, %v", data, err)
		}
		retired, err = fixture.manager.ListRetiredPublicationStaging(ctx)
		if err != nil || len(retired) != 0 {
			t.Fatalf("staging cleanup did not consume the journal evidence: %+v, %v", retired, err)
		}
	})
}
