package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const CurrentFirstPublicationReturnedStage = "returned_to_dispatcher"

func lockCurrentFirstReturnAlbum(ctx context.Context, tx bun.Tx, operationID uuid.UUID) error {
	var applyID uuid.UUID
	err := tx.NewRaw(`SELECT album.apply_operation_id FROM publication_automatic_album album
		JOIN track_publication_attempt a ON album.apply_operation_id=(a.current_first_scope->'album'->>'ApplyOperationID')::uuid
		WHERE a.operation_id=? FOR UPDATE OF album`, operationID).Scan(ctx, &applyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func returnCurrentFirstPublicationTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, client RiverInserter, manualTakeover bool) error {
	if !manualTakeover {
		if err := rearmCurrentFirstPosition(ctx, tx, *attempt.CurrentFirstScope, attempt.OperationID, client); err != nil {
			return err
		}
	}
	for _, query := range []string{
		`DELETE FROM publication_execution_claim WHERE operation_id=?`,
		`DELETE FROM publication_source_hold WHERE operation_id=?`,
		`DELETE FROM operation_tool_read_hold WHERE operation_id=?`,
		`DELETE FROM track_publication_attempt WHERE operation_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, query, attempt.OperationID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `WITH released AS (
		DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
		WHERE r.namespace_claim_id=c.id AND c.epoch=? AND r.position_id=? AND r.generation=?
		RETURNING r.namespace_claim_id
	) DELETE FROM publication_namespace_claim c USING released r
		WHERE c.id=r.namespace_claim_id AND NOT EXISTS (
			SELECT 1 FROM publication_namespace_reservation other WHERE other.namespace_claim_id=c.id
				AND (other.position_id,other.generation)<>(?,?))`,
		attempt.Epoch, attempt.PositionID, attempt.CandidateGeneration, attempt.PositionID, attempt.CandidateGeneration); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE operation SET state='failed',stage=?,tools_read_required=false,
		safe_error='Current inputs changed before preparation. No publication was installed.',
		finished_at=now(),updated_at=now() WHERE id=?`, CurrentFirstPublicationReturnedStage, attempt.OperationID)
	return err
}

func rearmCurrentFirstPosition(ctx context.Context, tx bun.Tx, scope CurrentFirstPublicationScope, operationID uuid.UUID, client RiverInserter) error {
	if client == nil {
		return errors.New("return current first position: dispatcher is unavailable")
	}
	grant := scope.Album
	if bytes.Equal(grant.LocalLayout, []byte("null")) {
		grant.LocalLayout = nil
	}
	var row automaticAlbumPrerequisiteRow
	err := tx.NewRaw(`SELECT apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout
		FROM publication_automatic_album WHERE apply_operation_id=? FOR UPDATE`, grant.ApplyOperationID).
		Scan(ctx, &row.ApplyOperationID, &row.Delivery, &row.OutputEpoch, &row.ReleaseID, &row.Scope, &row.LocalLayout)
	var positions []automaticAlbumScopePosition
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	var manual *ScanPipelinePublicationManualFailure
	{
		var failure ScanPipelinePublicationManualFailure
		err := tx.NewRaw(`SELECT manual_failure_reason,manual_failure_release_id,manual_failure_position_id
			FROM scan_pipeline_album WHERE apply_operation_id=? AND manual_failure_reason IS NOT NULL FOR UPDATE`, grant.ApplyOperationID).
			Scan(ctx, &failure.Reason, &failure.ReleaseID, &failure.PositionID)
		switch {
		case err == nil:
			manual = &failure
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	var reopenManualPosition uuid.UUID
	if manual != nil {
		// A terminal manual sibling is not consumed. Only reopen the exact
		// recorded slot under its original release and scoped work grant.
		eligible := missing && manual.valid() && manual.ReleaseID == grant.ReleaseID &&
			len(grant.PositionWorkIDs(manual.PositionID)) != 0
		if eligible {
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM release_track WHERE id=? AND release_id=?
			)`, manual.PositionID, grant.ReleaseID).Scan(ctx, &eligible); err != nil {
				return err
			}
		}
		if !eligible {
			// Cannot transfer this terminal to a provably equivalent demand.
			// Preserve it and retain the returned attempt's own scan outcome.
			return nil
		}
		reopenManualPosition = manual.PositionID
	}
	switch {
	case missing:
		row.ApplyOperationID, row.Delivery, row.OutputEpoch, row.ReleaseID = grant.ApplyOperationID, uuid.New(), grant.OutputEpoch, grant.ReleaseID
		for _, position := range grant.Scope {
			slot := automaticAlbumScopePosition{PublicationAutoAlbumPosition: position}
			if position.PositionID != scope.PositionID && position.PositionID != reopenManualPosition {
				slot.Prerequisites = &automaticAlbumPrerequisites{CurrentData: true, Done: true}
			}
			positions = append(positions, slot)
		}
	default:
		if row.OutputEpoch != grant.OutputEpoch || row.ReleaseID != grant.ReleaseID ||
			!sameCurrentFirstLocalLayout(row.LocalLayout, grant.LocalLayout) ||
			json.Unmarshal(row.Scope, &positions) != nil || len(positions) != len(grant.Scope) {
			return ErrPublicationAdmissionConflict
		}
		for i := range positions {
			if !reflect.DeepEqual(positions[i].PublicationAutoAlbumPosition, grant.Scope[i]) {
				return ErrPublicationAdmissionConflict
			}
			if positions[i].PositionID == scope.PositionID || !positions[i].consumedCurrent() {
				positions[i].Prerequisites = nil
			}
		}
	}
	if missing {
		var retained bool
		query := `SELECT EXISTS(SELECT 1 FROM matching_apply_receipt WHERE apply_operation_id=? AND outcome='applied')`
		if grant.LocalLayout != nil {
			query = `SELECT EXISTS(SELECT 1 FROM operation WHERE id=? AND kind='matching_evaluation_v1' AND state='succeeded')`
		}
		if err := tx.NewRaw(query, grant.ApplyOperationID).Scan(ctx, &retained); err != nil {
			return err
		}
		if !retained {
			return nil
		}
		rawScope, err := json.Marshal(positions)
		if err != nil {
			return err
		}
		var layout any
		if len(grant.LocalLayout) > 0 {
			layout = string(grant.LocalLayout)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO publication_automatic_album
			(apply_operation_id,output_epoch,release_id,scope,local_layout,album_delivery) VALUES (?,?,?,?::jsonb,?::jsonb,?)`,
			row.ApplyOperationID, row.OutputEpoch, row.ReleaseID, string(rawScope), layout, row.Delivery); err != nil {
			return fmt.Errorf("restore current first dispatch grant: %w", err)
		}
	} else if err := saveAutomaticAlbumPrerequisites(ctx, tx, &row, positions); err != nil {
		return err
	}
	live, err := readPublicationAutoAlbum(ctx, tx, row.ApplyOperationID, row.Delivery)
	if err != nil && !errors.Is(err, ErrMatchingTargetNeedsRefresh) {
		return err
	}
	if live == nil && err == nil {
		// A revoked grant must not spawn a new automatic delivery.
		if _, err := tx.ExecContext(ctx, `WITH revoked AS (
			DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=? RETURNING apply_operation_id
		) UPDATE scan_pipeline_album SET completed_at=COALESCE(completed_at,clock_timestamp()),failed=true
			WHERE apply_operation_id IN (SELECT apply_operation_id FROM revoked) AND manual_failure_reason IS NULL`, row.ApplyOperationID, row.Delivery); err != nil {
			return err
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE scan_pipeline_album SET completed_at=NULL,failed=false,
		artwork_failure_reason=NULL,artwork_failure_release_id=NULL,lyrics_failure_release_id=NULL,
		manual_failure_reason=NULL,manual_failure_release_id=NULL,manual_failure_position_id=NULL WHERE apply_operation_id=?`, row.ApplyOperationID); err != nil {
		return err
	}
	if err := resumeAutomaticAlbumDispatcher(ctx, tx, client, row.ApplyOperationID, row.Delivery); err != nil {
		return err
	}
	return detachReturnedCurrentFirstPublication(ctx, tx, row.ApplyOperationID, operationID)
}

func detachReturnedCurrentFirstPublication(ctx context.Context, tx bun.Tx, applyID, operationID uuid.UUID) error {
	// The durable successor now owns the scan outcome, not the superseded
	// track attempt. When there is no successor, keep the old attribution.
	_, err := tx.ExecContext(ctx, `DELETE FROM scan_pipeline_publication WHERE parent_operation_id=? AND operation_id=?`, applyID, operationID)
	return err
}

func sameCurrentFirstLocalLayout(left, right json.RawMessage) bool {
	l, lok := canonicalPublicationJSONOrNull(left)
	r, rok := canonicalPublicationJSONOrNull(right)
	return lok && rok && bytes.Equal(l, r)
}
