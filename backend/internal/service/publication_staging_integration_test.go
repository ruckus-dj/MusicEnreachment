//go:build integration

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPreparedStagingQuotaRefusalsDoNotRegisterWorkspacesPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		holdQuota bool
		occupied  int
	}{
		{name: "quota lock held", holdQuota: true},
		{name: "reservation byte budget full", occupied: publicationStagingByteBudget / publicationStagingReservation},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runT11FirstPublication(t, func(fixture *t11FirstPublication) {
				stagingRoot := filepath.Join(fixture.output, publicationStagingTechnicalDir, publicationStagingDir)
				if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				if tt.holdQuota {
					quota, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(stagingRoot, publicationStagingQuotaLock))
					if err != nil || !acquired {
						t.Fatalf("acquire quota lock: acquired=%t, err=%v", acquired, err)
					}
					defer func() {
						if err := quota.Close(); err != nil {
							t.Error(err)
						}
					}()
				}
				// Unreferenced UUID directories are conservatively charged the full
				// reservation. The test needs neither large files nor extra rows.
				for range tt.occupied {
					if err := os.Mkdir(filepath.Join(stagingRoot, uuid.NewString()), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
				executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
				fixture.startPreparation(t)
				err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1)
				var snooze *river.JobSnoozeError
				if !errors.As(err, &snooze) || !errors.Is(err, ErrPublicationStagingBusy) || filedecision.KindOf(err) != filedecision.Wait {
					t.Fatalf("preparation returned %v; want a staging quota wait", err)
				}
				if errors.Is(err, ErrPublicationStagingQuotaLocked) != tt.holdQuota {
					t.Errorf("quota lock reason = %v; want present=%t", err, tt.holdQuota)
				}
				var count int
				if err := fixture.db.NewRaw(`SELECT count(*) FROM publication_workspace`).Scan(fixture.ctx, &count); err != nil || count != 0 {
					t.Errorf("workspace registrations = %d, %v; want none", count, err)
				}
				entries, err := os.ReadDir(stagingRoot)
				if err != nil {
					t.Fatal(err)
				}
				var dirs int
				for _, entry := range entries {
					if entry.IsDir() {
						dirs++
					}
				}
				if dirs != tt.occupied || runner.encodeCalls() != 0 {
					t.Errorf("staging directories = %d, encoder calls = %d; want %d directories and no encoder calls", dirs, runner.encodeCalls(), tt.occupied)
				}
			})
		})
	}
}
