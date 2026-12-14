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
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

const CurrentFirstPublicationReturnedStage = "returned_to_dispatcher"

var publicationReturnDiagnostic = deliverydiagnostic.Facts{
	Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState,
	Impact: deliverydiagnostic.ImpactFailed, RetryCondition: deliverydiagnostic.RetryInputsRefreshed,
	NextStep: deliverydiagnostic.NextCheckInputs,
}

func writePublicationReturnDiagnosticTx(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) (bool, error) {
	return writeTerminalOperationDiagnosticTx(ctx, tx.Tx,
		OperationDiagnosticOwner{OperationID: guard.OperationID, OperationAttempt: guard.ApplicationAttempt},
		guard.RiverJobID, publicationReturnDiagnostic)
}

func returnCurrentFirstStartTx(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot,
	hold *PublicationSourceHold, toolHold uuid.UUID, client RiverInserter, manualTakeover bool,
) error {
	attempt := &delivery.Attempt
	if err := finishPublicationStart(ctx, tx, delivery, hold, toolHold, "failed", CurrentFirstPublicationReturnedStage,
		"Current inputs changed before preparation. No publication was installed."); err != nil {
		return err
	}
	if !manualTakeover {
		if err := rearmCurrentFirstPosition(ctx, tx, *attempt.CurrentFirstScope, attempt.OperationID, client); err != nil {
			return err
		}
	}
	if err := markCurrentFirstReturned(ctx, tx, attempt); err != nil {
		return err
	}
	if err := releasePublicationStartNamespace(ctx, tx, attempt); err != nil {
		return err
	}
	return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
}

func markCurrentFirstReturned(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt) error {
	_, err := tx.ExecContext(ctx, `WITH superseded AS (
		UPDATE automatic_publication_outcome SET state='superseded',publication_operation_id=NULL,
			warning='',recorded_at=clock_timestamp()
		WHERE apply_operation_id=? AND output_epoch=? AND position_id=? AND publication_operation_id=?
		RETURNING 1
	) SELECT pg_notify(?, '') WHERE EXISTS (SELECT 1 FROM superseded)`, attempt.CurrentFirstScope.Album.ApplyOperationID,
		attempt.Epoch, attempt.PositionID, attempt.OperationID, PipelineChangeChannel)
	if err != nil {
		return fmt.Errorf("mark returned first publication outcome: %w", err)
	}
	return nil
}

func releasePublicationStartNamespace(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt) error {
	return releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt, true)
}

// The caller must have proved that the attempt's generation never touched the
// filesystem and fenced the output epoch and this position.
func releaseUninstalledPublicationNamespaceTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, requireReservation ...bool) error {
	var claims []PublicationNamespaceClaim
	if err := tx.NewRaw(`SELECT c.* FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.epoch=? AND r.position_id=? AND r.generation=?
		ORDER BY c.canonical_key COLLATE "C"`,
		attempt.Epoch, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &claims); err != nil {
		return fmt.Errorf("read uninstalled publication namespace claims: %w", err)
	}
	released := false
	for _, claim := range claims {
		advanced, err := advancePublicationNamespaceReleaseRevision(ctx, tx, attempt, &claim)
		if err != nil {
			return err
		}
		if !advanced {
			continue
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
			WHERE r.namespace_claim_id=c.id AND c.id=? AND c.epoch=? AND c.release_revision=?
				AND r.position_id=? AND r.generation=?`,
			claim.ID, attempt.Epoch, claim.ReleaseRevision, attempt.PositionID, attempt.CandidateGeneration)
		if err != nil {
			return fmt.Errorf("release uninstalled publication namespace reservation: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count released publication namespace reservations: %w", err)
		}
		if rows != 1 {
			return fmt.Errorf("uninstalled namespace reservation changed before its release: %w", ErrPublicationAdmissionConflict)
		}
		released = true

		// A new reservation might be invisible to this statement but win the
		// FK race. In that case retain its claim, not our deleted reservation.
		_, _, err = execPublicationNamespaceClaimDML(ctx, tx, `DELETE FROM publication_namespace_claim c
			WHERE c.id=? AND c.epoch=? AND c.release_revision=?
				AND c.key_digest=? AND c.canonical_key=? AND c.relative_path=? AND c.node_kind=?
				AND c.owner_position_id IS NOT DISTINCT FROM ?::uuid
				AND c.directory_scope_key IS NOT DISTINCT FROM ?::text
				AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)`,
			claim.ID, attempt.Epoch, claim.ReleaseRevision, claim.KeyDigest, claim.CanonicalKey, claim.RelativePath, claim.NodeKind,
			claim.OwnerPositionID, claim.DirectoryScopeKey)
		if err != nil {
			return fmt.Errorf("retire unreferenced publication namespace claim: %w", err)
		}
	}
	if len(requireReservation) != 0 && requireReservation[0] && !released {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// Record one release on the exact claim, atomically with removing its
// reservation. Concurrent returns must observe earlier releases before
// deciding whether to delete the claim; otherwise both could leave an orphan.
func advancePublicationNamespaceReleaseRevision(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, claim *PublicationNamespaceClaim) (bool, error) {
	for {
		result, err := tx.ExecContext(ctx, `UPDATE publication_namespace_claim c
			SET release_revision=c.release_revision+1
			WHERE c.id=? AND c.epoch=? AND c.release_revision=?
				AND c.key_digest=? AND c.canonical_key=? AND c.relative_path=? AND c.node_kind=?
				AND c.owner_position_id IS NOT DISTINCT FROM ?::uuid
				AND c.directory_scope_key IS NOT DISTINCT FROM ?::text
				AND EXISTS (SELECT 1 FROM publication_namespace_reservation r
					WHERE r.namespace_claim_id=c.id AND r.position_id=? AND r.generation=?)`,
			claim.ID, attempt.Epoch, claim.ReleaseRevision, claim.KeyDigest, claim.CanonicalKey, claim.RelativePath, claim.NodeKind,
			claim.OwnerPositionID, claim.DirectoryScopeKey, attempt.PositionID, attempt.CandidateGeneration)
		if err != nil {
			return false, fmt.Errorf("advance publication namespace release revision: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("count publication namespace release revisions: %w", err)
		}
		if rows == 1 {
			claim.ReleaseRevision++
			return true, nil
		}
		var revision int64
		err = tx.NewRaw(`SELECT c.release_revision FROM publication_namespace_claim c
			JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
			WHERE c.id=? AND c.epoch=? AND r.position_id=? AND r.generation=?`,
			claim.ID, attempt.Epoch, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("recheck publication namespace release revision: %w", err)
		}
		if revision == claim.ReleaseRevision {
			return false, fmt.Errorf("uninstalled namespace claim changed before its release: %w", ErrPublicationAdmissionConflict)
		}
		claim.ReleaseRevision = revision
	}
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
		FROM publication_automatic_album WHERE apply_operation_id=?`, grant.ApplyOperationID).
		Scan(ctx, &row.ApplyOperationID, &row.Delivery, &row.OutputEpoch, &row.ReleaseID, &row.Scope, &row.LocalLayout)
	var positions []automaticAlbumScopePosition
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	switch {
	case missing:
		row.ApplyOperationID, row.Delivery, row.OutputEpoch, row.ReleaseID = grant.ApplyOperationID, uuid.New(), grant.OutputEpoch, grant.ReleaseID
		// A retired grant already settled its other positions. In particular,
		// a manual sibling stays blocked rather than preempting this handback.
		var blocked []uuid.UUID
		if err := tx.NewRaw(`SELECT position_id FROM automatic_publication_outcome
			WHERE apply_operation_id=? AND output_epoch=? AND release_id=? AND state='blocked'
				AND reason NOT IN (?,?)`, row.ApplyOperationID, row.OutputEpoch, row.ReleaseID,
			ScanPipelineAutomaticAlbumManualSourceRequired, ScanPipelineAutomaticAlbumManualLyricsRequired).Scan(ctx, &blocked); err != nil {
			return err
		}
		failed := make(map[uuid.UUID]bool, len(blocked))
		for _, position := range blocked {
			failed[position] = true
		}
		for _, position := range grant.Scope {
			slot := automaticAlbumScopePosition{PublicationAutoAlbumPosition: position}
			if position.PositionID != scope.PositionID {
				slot.Prerequisites = &automaticAlbumPrerequisites{CurrentData: true, Done: true, Failed: failed[position.PositionID]}
			}
			positions = append(positions, slot)
		}
	default:
		if row.OutputEpoch != grant.OutputEpoch || row.ReleaseID != grant.ReleaseID ||
			!sameCurrentFirstLocalLayout(row.LocalLayout, grant.LocalLayout) ||
			json.Unmarshal(row.Scope, &positions) != nil || len(positions) != len(grant.Scope) {
			return ErrPublicationAdmissionConflict
		}
		if err := readAutomaticAlbumPositions(ctx, tx, &row, positions); err != nil {
			return err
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
		rawScope, err := json.Marshal(grant.Scope)
		if err != nil {
			return err
		}
		var layout any
		if len(grant.LocalLayout) > 0 {
			layout = string(grant.LocalLayout)
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO publication_automatic_album
			(apply_operation_id,output_epoch,release_id,scope,local_layout,album_delivery) VALUES (?,?,?,?::jsonb,?::jsonb,?)
			ON CONFLICT (apply_operation_id) DO NOTHING`, row.ApplyOperationID, row.OutputEpoch, row.ReleaseID, string(rawScope), layout, row.Delivery)
		if err != nil {
			return fmt.Errorf("restore current first dispatch grant: %w", err)
		}
		if err := requireRowsAffected(result, 1, "restore current first dispatch grant"); err != nil {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		for _, position := range positions {
			if p := position.Prerequisites; p != nil {
				if err := insertAutomaticAlbumPosition(ctx, tx, &row, position.PositionID, 0, true, p.Failed); err != nil {
					return err
				}
			}
		}
	} else {
		if _, err := tx.NewRaw(`DELETE FROM publication_automatic_album_position
			WHERE apply_operation_id=? AND position_id=? AND album_delivery=?`, row.ApplyOperationID, scope.PositionID, row.Delivery).Exec(ctx); err != nil {
			return fmt.Errorf("rearm current first position: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM publication_automatic_album_legacy_position
			WHERE apply_operation_id=? AND album_delivery=?`, row.ApplyOperationID, row.Delivery).Exec(ctx); err != nil {
			return fmt.Errorf("retire legacy automatic album handoff: %w", err)
		}
	}
	live, err := readPublicationAutoAlbum(ctx, automaticAlbumReadSnapshot{tx}, row.ApplyOperationID, row.Delivery)
	if err != nil && !errors.Is(err, ErrMatchingTargetNeedsRefresh) {
		return err
	}
	if live == nil && err == nil {
		// A revoked grant has no successor. Retain the old attempt's scan
		// edge, and derive the completed album summary from settled siblings.
		failed := false
		for _, position := range positions {
			failed = failed || position.Prerequisites != nil && position.Prerequisites.Failed
		}
		return closeAutomaticAlbumPositionsTx(ctx, tx, &row, failed)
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
