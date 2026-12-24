//go:build integration

package persistence

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// This fixture attaches a source snapshot to the publication attempt with valid
// inventory identities, so source ownership is tested independently of nullability.
func pubSourceProtectionHoldWithFixture(t *testing.T, f publicationExecutionFixture) (*SourceInventoryRepository, uuid.UUID, domain.MediaVariantID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	repo := NewSourceInventoryRepository(f.db)
	rootID, locationID, workID := uuid.New(), uuid.New(), uuid.New()
	var variantID domain.MediaVariantID
	mtime := time.Now().UTC().Truncate(time.Microsecond)
	base := t.TempDir()
	configuredPath, inventoryPath := filepath.Join(base, "source"), filepath.Join(base, "inventory")
	if _, err := f.db.ExecContext(ctx, `INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode)
		VALUES (?,?,'Source',1,?,'in_place')`, rootID, configuredPath, inventoryPath); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT decode(frozen_inputs #>> '{audio,media_variant_id}','hex') FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &variantID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO source_location
		(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
		VALUES (?,?,'track.flac',0,?,1,'audio',?)`, locationID, rootID, mtime, variantID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO source_analysis_work
		(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
		VALUES (?,?,?,?,?,'track.flac',0,?,?,?)`,
		workID, locationID, rootID, configuredPath, inventoryPath, mtime, f.guard.OperationID, locationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO publication_source_hold
		(operation_id,application_attempt,river_job_id,epoch,hold_uuid,source_root_id,source_location_id,work_id,media_variant_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
		VALUES (?,1,?,?,?,?,?,?,?,?,?,'track.flac',0,?)`,
		f.guard.OperationID, f.guard.RiverJobID, f.guard.Epoch, uuid.New(), rootID, locationID, workID, variantID,
		configuredPath, inventoryPath, mtime); err != nil {
		t.Fatal(err)
	}
	return repo, rootID, variantID, f.guard.OperationID
}
