package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func readPublicationStartSettings(ctx context.Context, tx bun.Tx) (output, tools, activeID, format string, err error) {
	err = tx.NewRaw(`SELECT
		COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='output_directory'),''),
		COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='tools_directory'),''),
		COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='active_ffmpeg_installation_id'),''),
		COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='publication_format'),'')`).
		Scan(ctx, &output, &tools, &activeID, &format)
	return
}

func checkPublicationStartTools(ctx context.Context, tx bun.Tx, output, tools string, selections []SourceAnalysisToolSelection, format string) error {
	if err := validateFrozenPublicationTools(selections); err != nil {
		return err
	}
	liveOutput, liveTools, active, liveFormat, err := readPublicationStartSettings(ctx, tx)
	if err != nil {
		return err
	}
	id := selections[0].InstallationID
	activeID, err := uuid.Parse(active)
	if err != nil {
		return ErrPublicationAdmissionConflict
	}
	if filepath.Clean(liveOutput) != output || filepath.Clean(liveTools) != tools ||
		activeID != id || format != "" && liveFormat != format {
		return ErrPublicationAdmissionConflict
	}
	var installation ToolInstallation
	if err := tx.NewSelect().Model(&installation).Where("id=?", id).Scan(ctx); err != nil {
		return err
	}
	return validatePublicationInstallation(&installation, selections)
}

func publicationStartSnapshotOptions() *sql.TxOptions {
	return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
}

func readPublicationStartDelivery(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, action string) (*publicationDeliverySnapshot, error) {
	s, err := readLivePublicationDelivery(ctx, tx, guard, action, true)
	if err != nil || s == nil {
		return s, err
	}
	if s.ordinaryRow != nil || s.preparedRow != nil {
		return nil, ErrPublicationAdmissionConflict
	}
	return s, nil
}

// Check read-only route, claim and permit witnesses using a fresh statement
// after the attempt write. In particular a permit or a new River execution
// that committed while the attempt write waited must invalidate that write.
func checkPublicationStartDelivery(ctx context.Context, tx bun.Tx, s *publicationDeliverySnapshot) error {
	current, err := readPublicationStartDelivery(ctx, tx, s.guard, s.action)
	if err != nil {
		return err
	}
	if current == nil || current.attemptRow != s.attemptRow || current.operationRow != s.operationRow ||
		!sameOptionalString(current.claimRow, s.claimRow) || !sameOptionalString(current.riverMarker, s.riverMarker) ||
		current.riverArgs != s.riverArgs || current.Queue != s.Queue || !samePublicationExecutionTime(current.attemptedAt, s.attemptedAt) {
		return errPublicationDeliveryChanged
	}
	return nil
}

func savePublicationStartReceipt(ctx context.Context, tx bun.Tx, s *publicationDeliverySnapshot, column string, receipt any) error {
	// Each caller supplies a constant column name. Never rewrite another
	// delivery's candidate, or any of the other attempt receipts.
	set := column + `=?::jsonb`
	attempt := publicationHandoffAttempt{TrackPublicationAttempt: s.Attempt, Receipt: s.attemptRow}
	if err := updatePublicationHandoffAttempt(ctx, tx, s.guard, &attempt, set, string(mustPublicationJSON(receipt))); err != nil {
		if errors.Is(err, errPublicationHandoffSuperseded) {
			return errPublicationDeliveryChanged
		}
		return err
	}
	s.attemptRow = attempt.Receipt
	return checkPublicationStartDelivery(ctx, tx, s)
}

func samePublicationStartPlanningLibrary(left, right FirstPublicationAdmissionSnapshot) bool {
	if left.Context == nil || right.Context == nil {
		return left.Context == right.Context
	}
	a, b := *left.Context, *right.Context
	// The planner produces a path within an already admitted namespace.
	// Unrelated claims neither alter that plan nor authorize a different
	// destination; the exact candidate reservation is checked separately.
	a.NamespaceClaims, b.NamespaceClaims = nil, nil
	if a.Library != nil && b.Library != nil {
		aLibrary, bLibrary := *a.Library, *b.Library
		aLibrary.AbandonedNamespaceClaims, bLibrary.AbandonedNamespaceClaims = nil, nil
		a.Library, b.Library = &aLibrary, &bLibrary
	}
	left.Context, right.Context = &a, &b
	return reflect.DeepEqual(left, right)
}

func readPublicationStartToolHold(ctx context.Context, tx bun.Tx, operationID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.NewRaw(`SELECT installation_id FROM operation_tool_read_hold WHERE operation_id=?`, operationID).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	return id, err
}

func pinPublicationStartTools(ctx context.Context, tx bun.Tx, operationID, observed uuid.UUID, tools []SourceAnalysisToolSelection) error {
	if err := validateFrozenPublicationTools(tools); err != nil {
		return err
	}
	id := tools[0].InstallationID
	if observed == id {
		held, err := readPublicationStartToolHold(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if held != id {
			return ErrPublicationAdmissionConflict
		}
		return nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE operation_tool_read_hold SET installation_id=?
		WHERE operation_id=? AND installation_id=?`, id, operationID, observed)
	if err != nil {
		return fmt.Errorf("pin current publication tools: %w", err)
	}
	if err := requireRowsAffected(result, 1, "pin current publication tools"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return validateSourceAnalysisOwnership(ctx, tx, operationID)
}

func finishPublicationStart(ctx context.Context, tx bun.Tx, s *publicationDeliverySnapshot,
	hold *PublicationSourceHold, toolHold uuid.UUID, state, stage string, safeError any,
) error {
	// Holds reference the attempt with a restrictive foreign key. Retire
	// only the observed hold; every subsequent miss rolls the deletion back.
	if hold != nil && !publicationHandoffHoldOwned(hold, s.guard) {
		return ErrPublicationAdmissionConflict
	}
	if err := deletePublicationHandoffHold(ctx, tx, hold); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `WITH released AS (
		DELETE FROM track_publication_attempt WHERE operation_id=? AND to_jsonb(track_publication_attempt)=?::jsonb
		AND `+publicationAttemptWithoutInstall+` RETURNING position_id) `+advanceReleasedOwnersSQL,
		s.guard.OperationID, s.attemptRow)
	if err != nil {
		return err
	}
	if err := requireRowsAffected(result, 1, "retire publication preparation attempt"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	if err := s.writeOperation(ctx, tx, `state=?,stage=?,safe_error=?,finished_at=now(),updated_at=now(),tools_read_required=false`,
		state, stage, safeError); err != nil {
		return err
	}
	if err := s.writeRiver(ctx, tx, stage); err != nil {
		return err
	}
	if err := s.deleteClaim(ctx, tx); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `DELETE FROM operation_tool_read_hold WHERE operation_id=? AND installation_id=?`,
		s.guard.OperationID, toolHold)
	if err != nil {
		return err
	}
	if err := requireRowsAffected(result, 1, "retire publication preparation tool hold"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	var live bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_namespace_state WHERE singleton AND output_epoch=?)
		AND EXISTS (SELECT 1 FROM release_track WHERE id=?)
		AND (SELECT generation FROM track_publication WHERE position_id=?) IS NOT DISTINCT FROM ?::uuid
		AND NOT EXISTS (SELECT 1 FROM publication_ordinary_install_permit WHERE operation_id=?)
		AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=?)`,
		s.guard.Epoch, s.guard.ExpectedPositionID, s.guard.ExpectedPositionID, s.generation, s.guard.OperationID, s.guard.OperationID).
		Scan(ctx, &live); err != nil {
		return err
	}
	if !live {
		return ErrPublicationAdmissionConflict
	}
	if err := validateSourceAnalysisOwnership(ctx, tx, s.guard.OperationID); err != nil {
		return err
	}
	return validatePublicationOperationOwnership(ctx, tx, s.guard.OperationID)
}
