package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// PublicationSourceCleanupDeliveryGuard identifies one retained cleanup
// delivery. Acquiring this identity claim is not authorization to start source
// removal or to unlink anything.
type PublicationSourceCleanupDeliveryGuard struct {
	OperationID        uuid.UUID
	ApplicationAttempt int
	RiverJobID         int64
	RiverAttempt       int
	ClaimUUID          uuid.UUID
	BootUUID           uuid.UUID
	DeliveryToken      string
	Epoch              uuid.UUID
	PositionID         uuid.UUID
}

// The delivery witness is an optimistic comparison, not a reservation. Every
// destructive transition has to check its own target row as well as this scope.
const publicationSourceCleanupDeliveryWitnessSQL = `jsonb_build_object(
	'operation', to_jsonb(o),
	'job', (SELECT jsonb_build_array(j.id,j.kind,j.queue,j.state,j.attempt,j.attempted_at,j.args) FROM river_job j WHERE j.id=o.river_job_id),
	'claims', COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.application_attempt) FROM publication_execution_claim c WHERE c.operation_id=o.id),'[]'::jsonb),
	'items', COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id) FROM source_cleanup_item i WHERE i.operation_id=o.id),'[]'::jsonb),
	'owners', COALESCE((SELECT jsonb_agg(to_jsonb(s) ORDER BY s.item_id) FROM source_cleanup_owner s WHERE s.operation_id=o.id),'[]'::jsonb)
)`

func readPublicationSourceCleanupDeliveryWitness(ctx context.Context, tx bun.Tx, id uuid.UUID) (string, error) {
	var witness string
	err := tx.NewRaw(`SELECT (`+publicationSourceCleanupDeliveryWitnessSQL+`)::text FROM operation o WHERE o.id=?`, id).Scan(ctx, &witness)
	return witness, err
}

var errStalePublicationSourceCleanupWrite = errors.New("publication source cleanup authority changed")

func expectPublicationSourceCleanupWrite(result sql.Result, expected int64) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != expected {
		return errStalePublicationSourceCleanupWrite
	}
	return nil
}

// Claim insertion and terminal settlement write different tables. Use SSI for
// these DB-only transactions so that a claim cannot slip between a terminal
// worker's empty-claim observation and its release of an unstarted reservation.
func runPublicationSourceCleanupDeliveryTx(ctx context.Context, db *bun.DB, fn func(context.Context, bun.Tx) error) error {
	var err error
	for range 3 {
		err = db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}, fn)
		if deliverydiagnostic.SQLStateOf(err) != "40001" {
			return err
		}
	}
	return err
}

// ClaimPublicationSourceCleanupDelivery retains the identity of one admitted
// cleanup delivery. The legacy "executing" state here records delivery
// ownership only; this method performs no cleanup execution or state transition.
func (repository *SetupManagerRepository) ClaimPublicationSourceCleanupDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard) (PublicationDeliveryClaimOutcome, error) {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil {
		return PublicationDeliveryBlocked, errors.New("invalid publication source cleanup delivery guard")
	}
	outcome := PublicationDeliveryBlocked
	err := runPublicationSourceCleanupDeliveryTx(ctx, repository.db, func(ctx context.Context, tx bun.Tx) error {
		outcome = PublicationDeliveryBlocked
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: acquire output admission: %w", err)
		}
		var epoch uuid.UUID
		// Output admission excludes the only epoch writer (reset).
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication source cleanup delivery: read namespace epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}
		witness, err := readPublicationSourceCleanupDeliveryWitness(ctx, tx, guard.OperationID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: read delivery witness: %w", err)
		}
		op := new(Operation)
		if err := tx.NewSelect().Model(op).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication source cleanup delivery: read operation: %w", err)
		}
		if op.Kind != "cleanup_publication_sources_v1" || op.State != "queued" || op.Attempt != guard.ApplicationAttempt || op.RiverJobID == nil || *op.RiverJobID != guard.RiverJobID {
			return nil
		}
		var summary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(op.InputSnapshot, &summary); err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: decode operation snapshot: %w", err)
		}
		if summary.Version != 1 || summary.PositionID != guard.PositionID || summary.OutputEpoch != guard.Epoch {
			return nil
		}
		var items []SourceCleanupItem
		if err := tx.NewSelect().Model(&items).Where("operation_id=?", guard.OperationID).Order("id ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim publication source cleanup delivery: read items: %w", err)
		}
		if len(items) == 0 {
			return nil
		}
		for _, item := range items {
			if item.State != "queued" || item.OperationID != guard.OperationID || item.PositionID != guard.PositionID || item.Epoch != guard.Epoch {
				return nil
			}
		}
		var owners []SourceCleanupOwner
		if err := tx.NewSelect().Model(&owners).Where("operation_id=?", guard.OperationID).Order("item_id ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim publication source cleanup delivery: read owners: %w", err)
		}
		if len(owners) != len(items) {
			return nil
		}
		itemIDs := make(map[uuid.UUID]struct{}, len(items))
		for _, item := range items {
			itemIDs[item.ID] = struct{}{}
		}
		for _, owner := range owners {
			if _, ok := itemIDs[owner.ItemID]; !ok || owner.OperationID != guard.OperationID || owner.ApplicationAttempt != guard.ApplicationAttempt || owner.RiverJobID != guard.RiverJobID || owner.OwnerUUID == uuid.Nil || owner.SourceRootID == uuid.Nil || owner.SourceLocationID == uuid.Nil || owner.WorkID == uuid.Nil {
				return nil
			}
		}
		var riverKind, riverState, riverQueue string
		var riverAttempt int
		var riverAttemptedAt *time.Time
		var riverArgs []byte
		if err := tx.NewRaw(`SELECT kind,state,queue,attempt,attempted_at,args FROM river_job WHERE id=?`, guard.RiverJobID).
			Scan(ctx, &riverKind, &riverState, &riverQueue, &riverAttempt, &riverAttemptedAt, &riverArgs); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication source cleanup delivery: read River job: %w", err)
		}
		var args struct {
			OperationID uuid.UUID `json:"operation_id"`
		}
		if err := decodeStrictJSON(riverArgs, &args); err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: decode River args: %w", err)
		}
		if riverKind != "cleanup_publication_sources_v1" || riverState != "running" || riverAttempt != guard.RiverAttempt ||
			args.OperationID != guard.OperationID || !publicationSourceCleanupStampMatches(ctx, guard, riverQueue, riverAttemptedAt) {
			return nil
		}
		var setting string
		err = tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_remove_sources'`).Scan(ctx, &setting)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: read publication_remove_sources: %w", err)
		}
		enabled, err := strconv.ParseBool(setting)
		if err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: parse publication_remove_sources: %w", err)
		}
		if !enabled {
			return nil
		}
		var existing []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&existing).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim publication source cleanup delivery: read claims: %w", err)
		}
		if len(existing) != 0 {
			if len(existing) == 1 && publicationSourceCleanupClaimMatches(existing[0], guard) && existing[0].State == "executing" &&
				publicationSourceCleanupClaimStampMatches(ctx, existing[0]) {
				outcome = PublicationDeliveryAlreadyOwned
			}
			return nil
		}
		result, err := tx.NewRaw(`INSERT INTO publication_execution_claim
			(operation_id,application_attempt,river_job_id,river_attempt,river_attempted_at,claim_uuid,boot_uuid,delivery_token,epoch,state)
			SELECT o.id,o.attempt,o.river_job_id,?,?,?,?,?,?,'executing' FROM operation o
			WHERE o.id=? AND o.kind='cleanup_publication_sources_v1' AND o.state='queued'
			AND o.attempt=? AND o.river_job_id=? AND (`+publicationSourceCleanupDeliveryWitnessSQL+`)=?::jsonb
			AND EXISTS (SELECT 1 FROM app_setting WHERE setting_name='publication_remove_sources' AND setting_value=?)
			ON CONFLICT (operation_id,application_attempt) DO NOTHING`,
			guard.RiverAttempt, riverAttemptedAt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch,
			guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, witness, setting).Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim publication source cleanup delivery: insert claim: %w", err)
		}
		if err := expectPublicationSourceCleanupWrite(result, 1); err != nil {
			return err
		}
		outcome = PublicationDeliveryAcquired
		return nil
	})
	if errors.Is(err, errStalePublicationSourceCleanupWrite) {
		return PublicationDeliveryBlocked, nil
	}
	if err != nil {
		return PublicationDeliveryBlocked, err
	}
	return outcome, nil
}

func publicationSourceCleanupStampMatches(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, queue string, attemptedAt *time.Time) bool {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	// Middleware stamps production deliveries. Direct repository callers may
	// have no stamp; the original guard still applies to them.
	return !tracked || stamp.Valid() && stamp.JobID == guard.RiverJobID && stamp.Attempt == guard.RiverAttempt &&
		queue == MaintenanceQueue && samePublicationExecutionTime(attemptedAt, &stamp.AttemptedAt)
}

func publicationSourceCleanupClaimStampMatches(ctx context.Context, claim PublicationExecutionClaim) bool {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	return !tracked || samePublicationExecutionTime(claim.RiverAttemptedAt, &stamp.AttemptedAt)
}

func publicationSourceCleanupClaimMatches(claim PublicationExecutionClaim, guard PublicationSourceCleanupDeliveryGuard) bool {
	return claim.OperationID == guard.OperationID && claim.ApplicationAttempt == guard.ApplicationAttempt && claim.RiverJobID == guard.RiverJobID && claim.RiverAttempt == guard.RiverAttempt && claim.ClaimUUID == guard.ClaimUUID && claim.BootUUID == guard.BootUUID && claim.DeliveryToken == guard.DeliveryToken && claim.Epoch == guard.Epoch
}
