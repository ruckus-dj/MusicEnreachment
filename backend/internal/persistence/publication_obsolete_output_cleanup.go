package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const (
	ObsoletePublicationOutputCleanupOperationKind = "obsolete_publication_output_cleanup_v1"
	ObsoletePublicationOutputCleanupJobKind       = "obsolete_publication_output_cleanup_v1"
)

// ObsoletePublicationOutputCleanupJobArgs deliberately carries no cleanup
// authority; the worker must reload it by operation ID.
type ObsoletePublicationOutputCleanupJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

// lockPublicationObsoleteOutputAbsentTx validates absence authority while
// retaining the old claim and reservation locks through result settlement.
func lockPublicationObsoleteOutputAbsentTx(ctx context.Context, tx bun.Tx, proof PublicationObsoleteOutputAbsent) error {
	if proof.Epoch == uuid.Nil || proof.PositionID == uuid.Nil || proof.Generation == uuid.Nil ||
		proof.NamespaceClaimID == uuid.Nil || proof.RelativePath == "" {
		return errors.New("invalid output absence authority")
	}
	var activeEpoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &activeEpoch); err != nil {
		return fmt.Errorf("lock namespace epoch: %w", err)
	}
	if activeEpoch != proof.Epoch {
		return errors.New("namespace epoch changed")
	}
	var currentGeneration uuid.UUID
	err := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=? FOR UPDATE`, proof.PositionID).Scan(ctx, &currentGeneration)
	if err != nil {
		return fmt.Errorf("lock current publication: %w", err)
	}
	if currentGeneration == proof.Generation {
		return errors.New("output is still current")
	}
	var claim PublicationNamespaceClaim
	if err := tx.NewSelect().Model(&claim).Where("id=? AND epoch=? AND relative_path=? AND node_kind='file' AND owner_position_id=?", proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID).For("UPDATE").Scan(ctx); err != nil {
		return fmt.Errorf("lock namespace claim: %w", err)
	}
	var reservation PublicationNamespaceReservation
	if err := tx.NewSelect().Model(&reservation).Where("namespace_claim_id=? AND position_id=? AND generation=?", proof.NamespaceClaimID, proof.PositionID, proof.Generation).For("UPDATE").Scan(ctx); err != nil {
		return fmt.Errorf("lock old reservation: %w", err)
	}
	if err := checkPublicationInstallEndpointConflictsTx(
		ctx, tx, proof.Epoch, uuid.Nil,
		publicationInstallEndpoint{PositionID: proof.PositionID, CanonicalKey: claim.CanonicalKey, RelativePath: proof.RelativePath},
	); err != nil {
		return fmt.Errorf("check native install custody: %w", err)
	}
	var cleanupExists bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM obsolete_publication_output_cleanup
		WHERE namespace_claim_id=?
	)`, proof.NamespaceClaimID).Scan(ctx, &cleanupExists); err != nil {
		return fmt.Errorf("check existing cleanup authority: %w", err)
	}
	if cleanupExists {
		return errors.New("cleanup authority already exists")
	}
	var protected bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_namespace_reservation r
		JOIN track_publication p ON p.position_id=r.position_id AND p.epoch=? AND p.generation=r.generation
		WHERE r.namespace_claim_id=?
		UNION ALL
		SELECT 1 FROM publication_namespace_reservation r
		JOIN track_publication_attempt a ON a.position_id=r.position_id AND a.epoch=? AND a.candidate_generation=r.generation
		WHERE r.namespace_claim_id=?
		UNION ALL
		SELECT 1 FROM publication_root_abandonment archived
		WHERE archived.epoch=? AND ?=ANY(archived.namespace_claim_ids)
		UNION ALL
		SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=? AND NOT (r.position_id=? AND r.generation=?)
	)`, proof.Epoch, proof.NamespaceClaimID, proof.Epoch, proof.NamespaceClaimID,
		proof.Epoch, proof.NamespaceClaimID, proof.NamespaceClaimID, proof.PositionID, proof.Generation).Scan(ctx, &protected); err != nil {
		return fmt.Errorf("check namespace consumers: %w", err)
	}
	if protected {
		return errors.New("namespace still has a live consumer")
	}
	return nil
}

// deletePublicationObsoleteOutputAbsentClaimTx retires only the exact old file
// claim, and only after its reservation and publication attempt were consumed.
func deletePublicationObsoleteOutputAbsentClaimTx(ctx context.Context, tx bun.Tx, proof PublicationObsoleteOutputAbsent) error {
	result, err := tx.NewRaw(`DELETE FROM publication_namespace_claim c
		WHERE c.id=? AND c.epoch=? AND c.relative_path=? AND c.node_kind='file' AND c.owner_position_id=?
		AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)
		AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
		AND NOT EXISTS (
			SELECT 1 FROM publication_root_abandonment a
			WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids)
		)`, proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete unreferenced file claim: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted file claim: %w", err)
	}
	if deleted != 1 {
		return errors.New("file claim remains referenced or no longer matches")
	}
	return nil
}

func (ObsoletePublicationOutputCleanupJobArgs) Kind() string {
	return ObsoletePublicationOutputCleanupJobKind
}

// InsertOpts routes obsolete output cleanup deliveries to the maintenance pool
// so filesystem removal does not compete with ordinary publication work.
func (ObsoletePublicationOutputCleanupJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MaintenanceQueue}
}

// AdmitObsoletePublicationOutputCleanupTx creates the operation, live cleanup
// authority, and River job atomically in the caller's transaction. The caller
// must hold the output-admission gate and pass an args factory that encodes only
// operationID.
func (repository *SetupManagerRepository) AdmitObsoletePublicationOutputCleanupTx(
	ctx context.Context,
	tx bun.Tx,
	request ObsoletePublicationOutputCleanupAdmission,
	client RiverInserter,
	argsFactory func(uuid.UUID) river.JobArgs,
	options *river.InsertOpts,
) (*Operation, error) {
	if client == nil || argsFactory == nil {
		return nil, errors.New("admit obsolete publication output cleanup: River client and args factory are required")
	}
	if request.Epoch == uuid.Nil || request.PositionID == uuid.Nil || request.Generation == uuid.Nil ||
		request.NamespaceClaimID == uuid.Nil || request.RelativePath == "" || request.NativePath == "" ||
		request.FileSize < 0 || request.ModifiedAt.IsZero() {
		return nil, errors.New("admit obsolete publication output cleanup: invalid output authority")
	}
	if !frozenPublicationRelativePath(request.RelativePath) || !filepath.IsAbs(request.NativePath) ||
		filepath.Clean(request.NativePath) != request.NativePath {
		return nil, errors.New("admit obsolete publication output cleanup: invalid path")
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: lock output admission gate: %w", err)
	}
	var activeEpoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &activeEpoch); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: lock namespace epoch: %w", err)
	}
	if activeEpoch != request.Epoch {
		return nil, errors.New("admit obsolete publication output cleanup: namespace epoch changed")
	}
	// Match install admission's position fence even when a new candidate
	// uses a different path. The retired position need not still exist.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, request.PositionID); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: lock retired position: %w", err)
	}
	var currentGeneration uuid.UUID
	err := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=? FOR UPDATE`, request.PositionID).Scan(ctx, &currentGeneration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: lock current publication: %w", err)
	}
	if err == nil && currentGeneration == request.Generation {
		return nil, errors.New("admit obsolete publication output cleanup: output is still current")
	}
	var claim PublicationNamespaceClaim
	if err := tx.NewSelect().Model(&claim).Where("id=? AND epoch=? AND relative_path=? AND node_kind='file' AND owner_position_id=?", request.NamespaceClaimID, request.Epoch, request.RelativePath, request.PositionID).For("UPDATE").Scan(ctx); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: lock namespace claim: %w", err)
	}
	var reservation PublicationNamespaceReservation
	if err := tx.NewSelect().Model(&reservation).Where("namespace_claim_id=? AND position_id=? AND generation=?", request.NamespaceClaimID, request.PositionID, request.Generation).For("UPDATE").Scan(ctx); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: lock old reservation: %w", err)
	}
	if err := checkPublicationInstallEndpointConflictsTx(
		ctx, tx, request.Epoch, uuid.Nil,
		publicationInstallEndpoint{PositionID: request.PositionID, CanonicalKey: claim.CanonicalKey, RelativePath: request.RelativePath},
	); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: check native install custody: %w", err)
	}
	var protected bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_namespace_reservation r
		JOIN track_publication p ON p.position_id=r.position_id AND p.epoch=? AND p.generation=r.generation
		WHERE r.namespace_claim_id=?
		UNION ALL
		SELECT 1 FROM publication_namespace_reservation r
		JOIN track_publication_attempt a ON a.position_id=r.position_id AND a.epoch=? AND a.candidate_generation=r.generation
		WHERE r.namespace_claim_id=?
		UNION ALL
		SELECT 1 FROM publication_root_abandonment archived
		WHERE archived.epoch=? AND ?=ANY(archived.namespace_claim_ids)
		UNION ALL
		SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=? AND NOT (r.position_id=? AND r.generation=?)
	)`, request.Epoch, request.NamespaceClaimID, request.Epoch, request.NamespaceClaimID, request.Epoch, request.NamespaceClaimID, request.NamespaceClaimID, request.PositionID, request.Generation).Scan(ctx, &protected); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: check namespace consumers: %w", err)
	}
	if protected {
		return nil, errors.New("admit obsolete publication output cleanup: namespace still has a live consumer")
	}
	operationID := uuid.New()
	args := argsFactory(operationID)
	if args == nil || args.Kind() != ObsoletePublicationOutputCleanupJobKind {
		return nil, errors.New("admit obsolete publication output cleanup: invalid job kind")
	}
	encodedArgs, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: encode job args: %w", err)
	}
	var fields map[string]json.RawMessage
	var encodedOperationID uuid.UUID
	if json.Unmarshal(encodedArgs, &fields) != nil || len(fields) != 1 || json.Unmarshal(fields["operation_id"], &encodedOperationID) != nil || encodedOperationID != operationID {
		return nil, errors.New("admit obsolete publication output cleanup: job args must contain only the operation ID")
	}
	input, err := json.Marshal(struct {
		OperationID uuid.UUID `json:"operation_id"`
	}{OperationID: operationID})
	if err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: encode operation snapshot: %w", err)
	}
	operation := &Operation{ID: operationID, Kind: ObsoletePublicationOutputCleanupOperationKind, State: "queued", Stage: "queued", InputSnapshot: input, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := repository.CreateOperationWith(ctx, tx, operation); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: create operation: %w", err)
	}
	row := &ObsoletePublicationOutputCleanup{
		OperationID: operationID, Epoch: request.Epoch, PositionID: request.PositionID,
		Generation: request.Generation, RelativePath: request.RelativePath, NativePath: request.NativePath,
		NamespaceClaimID: request.NamespaceClaimID, FileSize: request.FileSize,
		ModifiedAt: request.ModifiedAt.UTC(), State: "queued",
	}
	if _, err := tx.NewInsert().Model(row).Exec(ctx); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: create authority: %w", err)
	}
	result, err := client.InsertTx(ctx, tx.Tx, args, options)
	if err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: insert River job: %w", err)
	}
	if result == nil || result.Job == nil || result.Job.ID <= 0 {
		return nil, errors.New("admit obsolete publication output cleanup: River job identity is missing")
	}
	operation.RiverJobID = &result.Job.ID
	if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("river_job_id").WherePK()); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: bind River job: %w", err)
	}
	return operation, nil
}
