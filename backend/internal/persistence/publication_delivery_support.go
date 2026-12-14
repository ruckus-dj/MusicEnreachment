package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationSourceHoldForDelivery returns the source hold already
// owned by this live delivery. It never creates or replaces source ownership.
func (repository *SetupManagerRepository) PublicationSourceHoldForDelivery(ctx context.Context, guard PublicationDeliveryGuard) (uuid.UUID, bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return uuid.Nil, false, err
	}
	var holdUUID uuid.UUID
	valid := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, "publication source hold", true)
		if err != nil || snapshot == nil {
			return err
		}
		err = tx.NewRaw(`SELECT hold_uuid FROM publication_source_hold WHERE operation_id=? AND application_attempt=? AND river_job_id=?`, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID).Scan(ctx, &holdUUID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("publication source hold: read existing hold: %w", err)
		}
		valid = true
		return nil
	})
	if err != nil {
		return uuid.Nil, false, err
	}
	return holdUUID, valid, nil
}

// GuardedPublicationDeliveryDiagnostic stores a caller-supplied safe error
// only while the exact delivery is executing. It leaves operation state and
// all delivery provenance untouched.
func (repository *SetupManagerRepository) GuardedPublicationDeliveryDiagnostic(ctx context.Context, guard PublicationDeliveryGuard, safeError string) (bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	if strings.TrimSpace(safeError) == "" {
		return false, errors.New("publication delivery diagnostic must not be empty")
	}
	const action = "add publication delivery diagnostic"
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, action, true)
		if err != nil {
			return err
		}
		if snapshot == nil {
			return errPublicationDeliveryChanged
		}
		args := append([]any{safeError, guard.OperationID, snapshot.operationRow}, snapshot.auxiliaryWriteScopeArgs()...)
		err = snapshot.scanWrite(ctx, tx, "update operation", operationWriteReturningSQL(
			`UPDATE operation SET safe_error=?, updated_at=now()
			 WHERE id=? AND to_jsonb(operation)=?::jsonb AND `+publicationDeliveryAuxiliaryWriteScope,
			`operation.id,to_jsonb(operation)::text AS witness`, `witness`), &snapshot.operationRow, args...)
		if err != nil {
			return err
		}
		return snapshot.checkAuxiliaryWriteScope(ctx, tx, "", nil)
	})
	if errors.Is(err, errPublicationDeliveryChanged) {
		return false, nil
	}
	return err == nil, err
}

// Auxiliary writes don't transition the attempt, River execution, or claim.
// Check the observed witnesses in the actual mutation, then again with a fresh
// snapshot in case that mutation waited while any of those authorities changed.
const publicationDeliveryAuxiliaryWriteScope = `EXISTS (
	SELECT 1 FROM track_publication_attempt a
	JOIN release_track position ON position.id=a.position_id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=a.epoch
	JOIN operation o ON o.id=a.operation_id
	JOIN river_job j ON j.id=o.river_job_id
	JOIN publication_execution_claim c ON c.operation_id=o.id AND c.application_attempt=o.attempt
	LEFT JOIN track_publication p ON p.position_id=a.position_id
	LEFT JOIN publication_ordinary_install_permit ordinary ON ordinary.position_id=a.position_id
	LEFT JOIN publication_prepared_install_permit prepared ON prepared.position_id=a.position_id
	WHERE a.operation_id=? AND to_jsonb(a)=?::jsonb AND to_jsonb(o)=?::jsonb
	AND to_jsonb(c)=?::jsonb
	AND j.id=? AND j.kind=? AND j.state='running' AND j.queue=? AND j.attempt=?
	AND j.attempted_at IS NOT DISTINCT FROM ? AND j.args=?::jsonb
	AND j.metadata->'melotrove_publication_delivery' IS NOT DISTINCT FROM ?::jsonb
	AND p.generation IS NOT DISTINCT FROM ?
	AND to_jsonb(ordinary) IS NOT DISTINCT FROM ?::jsonb
	AND to_jsonb(prepared) IS NOT DISTINCT FROM ?::jsonb)`

func (s *publicationDeliverySnapshot) auxiliaryWriteScopeArgs() []any {
	g := s.guard
	return []any{g.OperationID, s.attemptRow, s.operationRow, s.claimRow,
		g.RiverJobID, (publication.TrackArgs{}).Kind(), s.Queue, g.RiverAttempt, s.attemptedAt, s.riverArgs, s.riverMarker,
		s.generation, s.ordinaryRow, s.preparedRow}
}

func (s *publicationDeliverySnapshot) checkAuxiliaryWriteScope(ctx context.Context, tx bun.Tx, extraPredicate string, extraArgs []any) error {
	var valid bool
	if err := tx.NewRaw(`SELECT `+publicationDeliveryAuxiliaryWriteScope+extraPredicate,
		append(s.auxiliaryWriteScopeArgs(), extraArgs...)...).Scan(ctx, &valid); err != nil {
		return fmt.Errorf("%s: check write scope: %w", s.action, err)
	}
	if !valid {
		return errPublicationDeliveryChanged
	}
	return nil
}
