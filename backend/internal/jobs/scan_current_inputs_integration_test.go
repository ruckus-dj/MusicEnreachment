//go:build integration

package jobs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type scanChangingSettingsRepository struct {
	scanDispatchRepository
	beforeTraversal func(context.Context) error
}

func (repo scanChangingSettingsRepository) ListSourceScanIdentityTargets(ctx context.Context, fence persistence.SourceScanIdentityFence) ([]persistence.SourceScanIdentityTarget, error) {
	if err := repo.beforeTraversal(ctx); err != nil {
		return nil, err
	}
	return repo.SourceInventoryRepository.ListSourceScanIdentityTargets(ctx, fence)
}

func TestSourceScanCapturesCurrentPolicyBeforeTraversalPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.CompleteSetup(ctx); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetSHA256Enabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	inventory := persistence.NewSourceInventoryRepository(db)
	manager := persistence.NewSetupManagerRepository(db)
	roots := service.NewSourceRoots(inventory, registry)
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "song.flac"), []byte("scan fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := roots.Create(ctx, "Fixture", path, "in_place")
	if err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	scans := service.NewSourceScanOperations(inventory, roots, registry, settings.PlatformState{Platform: settings.CurrentPlatform()}, client)
	op, err := scans.Start(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A settings edit before dispatch must be visible to this attempt.
	if err := registry.SetSHA256Enabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	repo := scanChangingSettingsRepository{scanDispatchRepository{manager, inventory}, func(ctx context.Context) error {
		// A second edit during the traversal affects future work, not the
		// immutable observation about which policy this traversal captured.
		return registry.SetSHA256Enabled(ctx, false)
	}}
	job, err := client.JobGet(ctx, *op.RiverJobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewSourceScanWorker(repo).Work(ctx,
		&river.Job[service.ScanSourceJobArgs]{JobRow: job, Args: service.ScanSourceJobArgs{OperationID: op.ID}}); err != nil {
		t.Fatal(err)
	}
	var hash bool
	if err := db.NewRaw(`SELECT sha256_enabled FROM source_analysis_work WHERE source_root_id=?`, root.ID).Scan(ctx, &hash); err != nil {
		t.Fatal(err)
	}
	if !hash {
		t.Fatal("scan consumed admission-time or mid-traversal settings instead of the worker-start snapshot")
	}
}
