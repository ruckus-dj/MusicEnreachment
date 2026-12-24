package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// ensureReadySourceWorkVariant captures a work's immutable identity only once it
// has durably completed all requested analysis. Callers hold the source/work
// rows and source mutation compatibility (or the exclusive fence).
func ensureReadySourceWorkVariant(ctx context.Context, tx bun.IDB, work SourceAnalysisWork, location SourceLocation) error {
	if work.ID == uuid.Nil || location.ID == uuid.Nil {
		return fmt.Errorf("ensure source work variant identity: work and location are required")
	}
	if !fileversion.Same(work.SizeBytes, work.Mtime, location.SizeBytes, location.Mtime) {
		return nil
	}
	var ready bool
	err := tx.NewRaw(`SELECT COALESCE(
			((metadata.state='succeeded' AND metadata.success_metadata_result_id IS NOT NULL)
				OR (metadata.input_snapshot IS NULL AND (metadata.state='not_requested'
					OR (metadata.state='skipped' AND metadata.skip_reason IN ('disabled','not_requested')))))
		AND NOT EXISTS (SELECT 1 FROM source_analysis_step step
			WHERE step.work_id=work.id AND step.step<>'metadata'
			AND NOT (
				(step.state='succeeded' AND CASE step.step
					WHEN 'sha256' THEN step.success_sha_variant_id IS NOT NULL
					WHEN 'probe' THEN step.success_probe_variant_id IS NOT NULL
					WHEN 'fingerprint' THEN step.success_fingerprint_result_id IS NOT NULL
					ELSE false
				END)
				OR (step.input_snapshot IS NULL AND (step.state='not_requested'
					OR (step.state='skipped' AND step.skip_reason IN ('disabled','not_requested'))))
			)), false)
		FROM source_analysis_work work
		JOIN source_root root ON root.id=work.source_root_id
		JOIN source_location location ON location.id=work.current_location_id AND location.source_root_id=work.source_root_id
		LEFT JOIN source_analysis_step metadata ON metadata.work_id=work.id AND metadata.step='metadata'
		WHERE work.id=? AND work.current_location_id=? AND work.current_location_id=work.location_id
		AND work.invalidated_at IS NULL AND work.source_root_id=? AND location.source_root_id=?
		AND work.relative_path=? AND location.relative_path=? AND work.size_bytes=? AND location.size_bytes=?
		AND work.mtime=? AND location.mtime=? AND root.inventory_path IS NOT NULL
		AND root.inventory_path=root.configured_path AND work.configured_path=root.configured_path
		AND work.inventory_path=root.inventory_path`, work.ID, location.ID, work.SourceRootID, location.SourceRootID,
		work.RelativePath, location.RelativePath, work.SizeBytes, location.SizeBytes,
		fileversion.NormalizeMTime(work.Mtime), fileversion.NormalizeMTime(location.Mtime)).Scan(ctx, &ready)
	if err != nil {
		return fmt.Errorf("ensure source work variant identity: check durable readiness: %w", err)
	}
	if !ready {
		return nil
	}
	var shaStep SourceAnalysisStep
	err = tx.NewRaw(`SELECT * FROM source_analysis_step WHERE work_id=? AND step='sha256' AND state='succeeded'`, work.ID).Scan(ctx, &shaStep)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("ensure source work variant identity: read successful SHA step: %w", err)
	}
	var anchorID uuid.UUID
	if err == nil && shaStep.SuccessSHAVariantID != nil {
		anchorID = *shaStep.SuccessSHAVariantID
	} else {
		var existingID uuid.UUID
		if err := tx.NewRaw(`SELECT media_variant_id FROM source_work_variant_identity WHERE work_id=?`, work.ID).Scan(ctx, &existingID); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("ensure source work variant identity: read existing identity: %w", err)
		}
		if existingID != uuid.Nil {
			anchorID = existingID
		} else {
			anchorID = uuid.New()
			if _, err := tx.NewRaw(`INSERT INTO media_variant(id,size_bytes) VALUES(?,?)`, anchorID, work.SizeBytes).Exec(ctx); err != nil {
				return fmt.Errorf("ensure source work variant identity: create digest-less anchor: %w", err)
			}
		}
	}
	var mappedID uuid.UUID
	err = tx.NewRaw(`SELECT media_variant_id FROM source_work_variant_identity WHERE work_id=? FOR UPDATE`, work.ID).Scan(ctx, &mappedID)
	switch err {
	case nil:
		if mappedID != anchorID {
			return fmt.Errorf("ensure source work variant identity: completed work cannot change identity")
		}
	case sql.ErrNoRows:
		result, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `INSERT INTO source_work_variant_identity(work_id,media_variant_id)
			SELECT id,? FROM source_analysis_work
			WHERE id=? AND current_location_id=location_id AND invalidated_at IS NULL`, anchorID, work.ID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("ensure source work variant identity: persist identity: %w", err)
		}
		if err := requireRowsAffected(result, 1, "attach live source work identity"); err != nil {
			return fmt.Errorf("ensure source work variant identity: %w", err)
		}
		if err := notifySourceWorkVariantIdentityChanges(ctx, tx, []uuid.UUID{work.ID}); err != nil {
			return err
		}
	default:
		return fmt.Errorf("ensure source work variant identity: lock existing identity: %w", err)
	}
	written, err := writeSourceLocationWithDataChange(ctx, tx, `UPDATE source_location location SET media_variant_id=?,updated_at=now()
		FROM source_analysis_work work JOIN source_root root ON root.id=work.source_root_id
		WHERE location.id=? AND location.source_root_id=? AND location.relative_path=?
		AND location.size_bytes=? AND location.mtime=?
		AND work.id=? AND work.location_id=location.id AND work.current_location_id=location.id
		AND work.current_location_id=work.location_id AND work.invalidated_at IS NULL
		AND work.source_root_id=location.source_root_id AND work.relative_path=location.relative_path
		AND work.size_bytes=location.size_bytes AND work.mtime=location.mtime
		AND work.source_root_id=? AND work.relative_path=? AND work.size_bytes=? AND work.mtime=?
		AND work.configured_path=? AND work.inventory_path=?
		AND root.inventory_path IS NOT NULL AND root.inventory_path=root.configured_path
		AND work.configured_path=root.configured_path AND work.inventory_path=root.inventory_path`,
		anchorID, location.ID, location.SourceRootID, location.RelativePath, location.SizeBytes,
		fileversion.NormalizeMTime(location.Mtime), work.ID, work.SourceRootID, work.RelativePath,
		work.SizeBytes, fileversion.NormalizeMTime(work.Mtime), work.ConfiguredPath, work.InventoryPath)
	if err != nil {
		return fmt.Errorf("ensure source work variant identity: link current location: %w", err)
	}
	if written != 1 {
		return fmt.Errorf("ensure source work variant identity: link current source location identity: expected 1 row, got %d", written)
	}
	return nil
}

func deleteSourceWorkVariantIdentities(ctx context.Context, tx bun.IDB, workIDs []uuid.UUID) error {
	if len(workIDs) == 0 {
		return nil
	}
	// Digestless anchors have no canonical cache. Keep the last successful
	// selections even when a later attempt failed or was interrupted.
	// Before readiness the probe itself is the digestless variant.
	if _, err := artistSearchWrite(tx, artistSearchVariantMutation, `UPDATE media_variant AS variant
		SET retained_probe_variant_id=NULLIF(probe.success_probe_variant_id, variant.id),
			retained_metadata_result_id=metadata.success_metadata_result_id,
			retained_fingerprint_result_id=fingerprint.success_fingerprint_result_id
		FROM source_analysis_work w
		LEFT JOIN source_work_variant_identity AS identity ON identity.work_id=w.id
		LEFT JOIN source_analysis_step probe ON probe.work_id=w.id AND probe.step='probe'
		LEFT JOIN source_analysis_step metadata ON metadata.work_id=w.id AND metadata.step='metadata'
		LEFT JOIN source_analysis_step fingerprint ON fingerprint.work_id=w.id AND fingerprint.step='fingerprint'
		LEFT JOIN source_analysis_step sha ON sha.work_id=w.id AND sha.step='sha256'
		WHERE w.id IN (?) AND sha.success_sha_variant_id IS NULL
		AND variant.id=COALESCE(identity.media_variant_id, probe.success_probe_variant_id) AND variant.source_sha256 IS NULL`,
		bun.List(workIDs)).Exec(ctx); err != nil {
		return fmt.Errorf("retain analysis for detached source variant: %w", err)
	}
	if err := notifySourceWorkVariantIdentityChanges(ctx, tx, workIDs); err != nil {
		return err
	}
	_, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `DELETE FROM source_work_variant_identity WHERE work_id IN (?)`, bun.List(workIDs)).Exec(ctx)
	return err
}

// An identity only changes the incoming view if its variant is already
// published and the work has a saved incoming-group member. Notify inside the
// writer's transaction so a rollback cannot leave a client with a false wake.
func notifySourceWorkVariantIdentityChanges(ctx context.Context, tx bun.IDB, workIDs []uuid.UUID) error {
	return notifyIncomingGroupQuery(ctx, tx, true, true, `
		SELECT DISTINCT member.group_id
		FROM source_work_variant_identity identity
		JOIN incoming_group_location_execution member ON member.work_id=identity.work_id
		WHERE identity.work_id IN (?)
		  AND EXISTS (SELECT 1 FROM track_source WHERE media_variant_id=identity.media_variant_id)`, bun.List(workIDs))
}
