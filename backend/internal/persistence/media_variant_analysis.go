package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Serialize elections only for this digest. Read liveness in a fresh statement
// after waiting for a concurrent INSERT or takeover at READ COMMITTED. Recovery
// clears execution triples, so a pending job never blocks a running copy.
func electVariantAnalysis(ctx context.Context, tx bun.Tx, locked *lockedSourceStep, digest []byte) (bool, error) {
	work, op := locked.Work.ID, locked.Operation
	// Retirement can cascade from the previous work after ON CONFLICT
	// observed its election but before we lock it. Only that gap needs a
	// fresh election. Keep the delivery fences and SHA writes in this tx.
	for {
		if _, err := tx.NewRaw(`INSERT INTO media_variant_analysis(source_sha256,owner_work_id,operation_id,operation_attempt,job_id)
			VALUES (?,?,?,?,?) ON CONFLICT (source_sha256) DO NOTHING`, digest, work, op.ID, op.Attempt, *op.RiverJobID).Exec(ctx); err != nil {
			return false, err
		}
		var mine bool
		err := tx.NewRaw(`SELECT (owner_work_id,operation_id,operation_attempt,job_id)=(?,?,?,?)
			FROM media_variant_analysis WHERE source_sha256=? FOR UPDATE`, work, op.ID, op.Attempt, *op.RiverJobID, digest).Scan(ctx, &mine)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil || mine {
			return mine, err
		}
		break
	}
	result, err := tx.NewRaw(`UPDATE media_variant_analysis a SET owner_work_id=?,operation_id=?,operation_attempt=?,job_id=?
		WHERE source_sha256=? AND NOT EXISTS (
			SELECT 1 FROM source_analysis_work w
			JOIN source_analysis_step s ON s.work_id=w.id
			JOIN operation o ON o.id=s.execution_operation_id AND o.attempt=s.execution_operation_attempt AND o.river_job_id=s.execution_job_id
			JOIN source_root r ON r.id=w.source_root_id
			JOIN source_location l ON l.id=w.current_location_id
			JOIN media_variant v ON v.source_sha256=l.media_variant_id
			WHERE w.id=a.owner_work_id AND v.source_sha256=a.source_sha256 AND w.invalidated_at IS NULL AND w.location_id=l.id
			AND r.configured_path=w.configured_path AND r.inventory_path=w.inventory_path
			AND l.relative_path=w.relative_path AND l.size_bytes=w.size_bytes AND l.mtime=w.mtime
			AND (o.id,o.attempt,o.river_job_id)=(a.operation_id,a.operation_attempt,a.job_id)
			AND o.state='running' AND s.step<>'sha256' AND s.state IN ('queued','running'))`, work, op.ID, op.Attempt, *op.RiverJobID, digest).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// AcquireVariantAnalysis rechecks a running step after hashing or redelivery.
// A false result means a different verified copy is still computing results.
func (repository *SourceInventoryRepository) AcquireVariantAnalysis(ctx context.Context, claim SourceStepClaim, attempt int) (bool, error) {
	if !validSourceStep(claim.Step) || claim.Step == SourceStepSHA256 || attempt < 1 {
		return false, ErrSourceAnalysisStale
	}
	var acquired bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		locked, err := lockDigestStep(ctx, tx, claim.WorkID, claim.OperationID, claim.OperationAttempt, claim.JobID, claim.Step)
		if err != nil {
			return err
		}
		if locked.Operation.State != "running" || checkSourceStepApplyFence(locked, attempt) != nil {
			return ErrSourceAnalysisStale
		}
		acquired, err = electVariantAnalysis(ctx, tx, locked, locked.Digest)
		if err != nil || acquired {
			return err
		}
		// Return the unstarted siblings to the same River delivery. A snoozed
		// copy must not occupy a worker needed by the owner or its recovery.
		if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET state='queued',updated_at=now()
		WHERE work_id=? AND execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=? AND state='running' AND step<>'sha256'`,
			claim.WorkID, claim.OperationID, claim.OperationAttempt, claim.JobID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_tool_read_hold WHERE operation_id=?`, claim.OperationID).Exec(ctx); err != nil {
			return err
		}
		_, err = tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='queued',stage='queued',started_at=NULL,tools_read_required=false,updated_at=now() WHERE id=?`), claim.OperationID).Exec(ctx)
		return err
	})
	return acquired, err
}

// The root, location, work, operation and running step are locked until commit.
// None of the conditions allowing takeover can change during this write.
func checkVariantOwner(ctx context.Context, tx bun.Tx, locked *lockedSourceStep) error {
	var mine bool
	op := locked.Operation
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_variant_analysis WHERE source_sha256=?
		AND (owner_work_id,operation_id,operation_attempt,job_id)=(?,?,?,?))`, locked.Digest, locked.Work.ID, op.ID, op.Attempt, *op.RiverJobID).Scan(ctx, &mine); err != nil {
		return err
	}
	if !mine {
		return ErrSourceAnalysisStale
	}
	return nil
}

// ReuseSourceMetadata attaches the original capture without copying artwork or
// synthesizing a new observation time.
func (repository *SourceInventoryRepository) ReuseSourceMetadata(ctx context.Context, claim SourceStepClaim, attempt int) (bool, error) {
	if claim.Step != SourceStepMetadata || attempt < 1 {
		return false, ErrSourceAnalysisStale
	}
	reused := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		locked, err := lockHashedSourceStep(ctx, tx, claim.WorkID, claim.OperationID, claim.OperationAttempt, claim.JobID, SourceStepMetadata)
		if err != nil {
			return err
		}
		if locked.Operation.State != "running" || checkSourceStepApplyFence(locked, attempt) != nil {
			return ErrSourceAnalysisStale
		}
		var id uuid.UUID
		err = tx.NewRaw(`SELECT id FROM media_metadata_result WHERE source_sha256=? FOR SHARE`, locked.Digest).Scan(ctx, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET state='succeeded',success_metadata_result_id=?,success_reuse_origin='sha256',
		execution_operation_id=NULL,execution_operation_attempt=NULL,execution_job_id=NULL,last_operation_id=?,updated_at=now()
		WHERE work_id=? AND step='metadata'`, id, claim.OperationID, claim.WorkID).Exec(ctx); err != nil {
			return err
		}
		if err := ensureReadySourceWorkVariant(ctx, tx, locked.Work, locked.Location); err != nil {
			return err
		}
		if err := invalidateIncomingGroupingForLocations(ctx, tx, locked.Location.ID); err != nil {
			return err
		}
		reused = true
		return recordScanPipelineAnalysis(ctx, tx, claim.WorkID, SourceStepMetadata, true)
	})
	return reused, err
}

// An attached copy may have committed only its SHA and have no River job.
// Pending admission selects cached successes (including earlier deliveries)
// and computes only the remaining steps. Never transfer a delivery or its holds.
func resumeVerifiedCopy(ctx context.Context, tx bun.Tx, operationID uuid.UUID, client RiverInserter) error {
	const transferable = `src.work_id=a.owner_work_id AND src.step<>'sha256'
		AND (src.state='succeeded' OR (src.state IN ('queued','running')
			AND src.execution_operation_id=a.operation_id
			AND src.execution_operation_attempt=a.operation_attempt AND src.execution_job_id=a.job_id))`
	// A single owner can hand off this digest. Exclude all reserved work
	// (including other deliveries in recovery) and lock free recipients in
	// stable order. A transient lock must not discard the only usable copy.
	var copies []struct {
		WorkID uuid.UUID `bun:"work_id,type:uuid"`
		RootID uuid.UUID `bun:"root_id,type:uuid"`
	}
	if err := tx.NewRaw(`SELECT w.id AS work_id,w.source_root_id AS root_id
		FROM operation_source_work_hold held
		JOIN media_variant_analysis a ON a.owner_work_id=held.work_id AND a.operation_id=held.operation_id
		JOIN source_analysis_work owner ON owner.id=a.owner_work_id AND owner.invalidated_at IS NOT NULL
		JOIN media_variant v ON v.source_sha256=a.source_sha256
		JOIN source_analysis_step sha ON sha.success_sha_variant_id=v.source_sha256 AND sha.step='sha256' AND sha.state='succeeded'
		JOIN source_analysis_work w ON w.id=sha.work_id
		JOIN source_location l ON l.id=w.current_location_id AND l.media_variant_id=v.source_sha256 AND l.source_root_id=w.source_root_id
		JOIN source_root r ON r.id=w.source_root_id
		WHERE held.operation_id=? AND w.invalidated_at IS NULL AND w.current_location_id=w.location_id AND w.size_bytes=v.size_bytes
		AND w.configured_path=r.configured_path AND w.inventory_path=r.inventory_path
		AND l.relative_path=w.relative_path AND l.size_bytes=w.size_bytes AND l.mtime=w.mtime
		AND NOT EXISTS (SELECT 1 FROM operation_source_work_hold h WHERE h.work_id=w.id)
		AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner c WHERE c.work_id=w.id OR c.source_location_id=l.id)
		AND EXISTS (
			SELECT 1 FROM source_analysis_step src
			LEFT JOIN source_analysis_step dst ON dst.work_id=w.id AND dst.step=src.step
			WHERE `+transferable+`
			AND (dst.work_id IS NULL OR dst.state IN ('not_requested','pending')))
		ORDER BY w.id FOR NO KEY UPDATE OF w`, operationID).Scan(ctx, &copies); err != nil {
		return err
	}
	roots := make(map[uuid.UUID]bool)
	for _, copyWork := range copies {
		// Recheck reservations after waiting for a competing admission.
		var free bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_analysis_work WHERE id=? AND
			`+unreservedSourceAnalysisWork+`)`, copyWork.WorkID).Scan(ctx, &free); err != nil {
			return err
		}
		if !free {
			continue
		}
		if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `INSERT INTO source_analysis_step(work_id,step,state)
			SELECT ?,src.step,'pending' FROM operation_source_work_hold held
			JOIN media_variant_analysis a ON a.owner_work_id=held.work_id AND a.operation_id=held.operation_id
			JOIN source_analysis_step src ON `+transferable+`
			WHERE held.operation_id=?
			ON CONFLICT (work_id,step) DO UPDATE SET state='pending',updated_at=now()
			WHERE source_analysis_step.state='not_requested'`, copyWork.WorkID, operationID).Exec(ctx); err != nil {
			return err
		}
		roots[copyWork.RootID] = true
	}
	for rootID := range roots {
		if err := enqueueSourceAnalysisRootWake(ctx, tx, rootID, client); err != nil {
			return err
		}
	}
	return nil
}
