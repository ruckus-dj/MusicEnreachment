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

// The write uses the same claim, reservation, and endpoint authority for both
// cleanup and absence. A cleanup insertion retains the reservation through
// its foreign key; absence consumes it instead.
const obsoletePublicationOutputClaimMatch = `c.id=? AND c.epoch=? AND c.relative_path=?
	AND c.node_kind='file' AND c.owner_position_id=?`

const obsoletePublicationOutputUnprotected = `
	AND EXISTS (SELECT 1 FROM publication_namespace_state n WHERE n.singleton AND n.output_epoch=c.epoch)
	AND NOT EXISTS (SELECT 1 FROM output_reset_journal WHERE state<>'finished')
	AND NOT EXISTS (
		SELECT 1 FROM track_publication p WHERE p.position_id=r.position_id AND p.generation=r.generation
	)
	AND NOT EXISTS (
		SELECT 1 FROM track_publication_attempt a
		WHERE a.position_id=r.position_id AND a.epoch=c.epoch AND a.candidate_generation=r.generation
	)
	AND NOT EXISTS (
		SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids)
	)
	AND NOT EXISTS (
		SELECT 1 FROM publication_namespace_reservation other
		WHERE other.namespace_claim_id=c.id AND (other.position_id,other.generation)<>(r.position_id,r.generation)
	)`

const obsoletePublicationOutputWithoutInstall = `NOT EXISTS (
	SELECT 1 FROM publication_install_endpoint e
	WHERE e.epoch=c.epoch AND (
		(e.endpoint_kind='position' AND e.endpoint_digest=sha256(convert_to(c.owner_position_id::text,'UTF8'))
			AND e.endpoint_value=c.owner_position_id::text)
		OR (e.endpoint_kind='canonical' AND e.endpoint_digest=sha256(convert_to(c.canonical_key,'UTF8'))
			AND e.endpoint_value=c.canonical_key)
		OR (e.endpoint_kind='path' AND e.endpoint_digest=sha256(convert_to(c.relative_path,'UTF8'))
			AND e.endpoint_value=c.relative_path))
)`

func obsoletePublicationOutputWriteConflict(ctx context.Context, tx bun.Tx, proof PublicationObsoleteOutputAbsent) error {
	var key string
	err := tx.NewRaw(`SELECT c.canonical_key FROM publication_namespace_claim c WHERE `+obsoletePublicationOutputClaimMatch,
		proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID).Scan(ctx, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("read obsolete file claim: %w", err)
	}
	if err := readPublicationInstallEndpointConflictsTx(ctx, tx, proof.Epoch, uuid.Nil,
		publicationInstallEndpoint{PositionID: proof.PositionID, CanonicalKey: key, RelativePath: proof.RelativePath}); err != nil {
		return fmt.Errorf("check native install custody: %w", err)
	}
	return ErrPublicationAdmissionConflict
}

// lockPublicationObsoleteOutputAbsentTx consumes the exact old reservation.
// Settlement retires the claim later in this transaction, after its attempt
// is consumed. A failure at either step rolls back both changes.
func lockPublicationObsoleteOutputAbsentTx(ctx context.Context, tx bun.Tx, proof PublicationObsoleteOutputAbsent) error {
	if proof.Epoch == uuid.Nil || proof.PositionID == uuid.Nil || proof.Generation == uuid.Nil ||
		proof.NamespaceClaimID == uuid.Nil || proof.RelativePath == "" {
		return errors.New("invalid output absence authority")
	}
	var deleted uuid.UUID
	err := tx.NewRaw(`DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
		WHERE `+obsoletePublicationOutputClaimMatch+` AND r.namespace_claim_id=c.id
		AND r.position_id=c.owner_position_id AND r.generation=?`+obsoletePublicationOutputUnprotected+`
		AND EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=r.position_id)
		AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
		AND `+obsoletePublicationOutputWithoutInstall+` RETURNING r.namespace_claim_id`,
		proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID, proof.Generation).Scan(ctx, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return obsoletePublicationOutputWriteConflict(ctx, tx, proof)
	}
	if err != nil {
		return fmt.Errorf("consume absent output reservation: %w", err)
	}
	return nil
}

// deletePublicationObsoleteOutputAbsentClaimTx retires only the exact old file
// claim, and only after its reservation and publication attempt were consumed.
func deletePublicationObsoleteOutputAbsentClaimTx(ctx context.Context, tx bun.Tx, proof PublicationObsoleteOutputAbsent) error {
	result, err := tx.NewRaw(`DELETE FROM publication_namespace_claim c
		WHERE `+obsoletePublicationOutputClaimMatch+`
		AND EXISTS (SELECT 1 FROM publication_namespace_state n WHERE n.singleton AND n.output_epoch=c.epoch)
		AND NOT EXISTS (SELECT 1 FROM output_reset_journal WHERE state<>'finished')
		AND EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=c.owner_position_id AND p.generation<>?)
		AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)
		AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
		AND NOT EXISTS (
			SELECT 1 FROM publication_root_abandonment a
			WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids)
		)
		AND `+obsoletePublicationOutputWithoutInstall,
		proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID, proof.Generation).Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete unreferenced file claim: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted file claim: %w", err)
	}
	if deleted != 1 {
		return fmt.Errorf("file claim remains referenced or no longer matches: %w", obsoletePublicationOutputWriteConflict(ctx, tx, proof))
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
// must roll back on error and pass an args factory that encodes only operationID.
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
	now := time.Now().UTC()
	operation := &Operation{ID: operationID, Kind: ObsoletePublicationOutputCleanupOperationKind, State: "queued", Stage: "queued", Attempt: 1, InputSnapshot: input, CreatedAt: now, UpdatedAt: now}
	if err := insertOperation(ctx, tx, operation); err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: create operation: %w", err)
	}
	proof := PublicationObsoleteOutputAbsent{
		Epoch: request.Epoch, PositionID: request.PositionID, Generation: request.Generation,
		NamespaceClaimID: request.NamespaceClaimID, RelativePath: request.RelativePath,
	}
	var admitted uuid.UUID
	err = tx.NewRaw(`INSERT INTO obsolete_publication_output_cleanup
		(operation_id,epoch,position_id,generation,relative_path,native_path,namespace_claim_id,file_size,modified_at,state)
		SELECT ?,c.epoch,r.position_id,r.generation,c.relative_path,?,c.id,?,?,'queued'
		FROM publication_namespace_claim c JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE `+obsoletePublicationOutputClaimMatch+` AND r.position_id=c.owner_position_id AND r.generation=?`+
		obsoletePublicationOutputUnprotected+` AND `+obsoletePublicationOutputWithoutInstall+`
		ON CONFLICT (namespace_claim_id) DO NOTHING RETURNING operation_id`,
		operationID, request.NativePath, request.FileSize, request.ModifiedAt.UTC(),
		proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID, proof.Generation).Scan(ctx, &admitted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: create authority: %w", obsoletePublicationOutputWriteConflict(ctx, tx, proof))
	}
	if err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: create authority: %w", err)
	}
	result, err := client.InsertTx(ctx, tx.Tx, args, options)
	if err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: insert River job: %w", err)
	}
	if result == nil || result.Job == nil || result.Job.ID <= 0 {
		return nil, errors.New("admit obsolete publication output cleanup: River job identity is missing")
	}
	// Recheck after the authority insert and River call: either can wait, so
	// their statement snapshots cannot authorize binding a stale delivery.
	var bound uuid.UUID
	err = tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET river_job_id=?
		WHERE id=? AND kind=? AND state='queued' AND stage='queued' AND attempt=1 AND river_job_id IS NULL
		AND EXISTS (
			SELECT 1 FROM river_job j WHERE j.id=? AND j.kind=operation.kind
			AND j.args=operation.input_snapshot
		)
		AND EXISTS (
			SELECT 1 FROM obsolete_publication_output_cleanup o
			JOIN publication_namespace_claim c ON c.id=o.namespace_claim_id
			JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id AND r.position_id=o.position_id AND r.generation=o.generation
			WHERE o.operation_id=operation.id AND o.state='queued' AND `+obsoletePublicationOutputClaimMatch+`
			AND r.position_id=c.owner_position_id AND r.generation=?`+obsoletePublicationOutputUnprotected+`
			AND `+obsoletePublicationOutputWithoutInstall+`
		)`, "id", "id"), result.Job.ID, operationID, operation.Kind, result.Job.ID,
		proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID, proof.Generation).Scan(ctx, &bound)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: bind River job: %w", obsoletePublicationOutputWriteConflict(ctx, tx, proof))
	}
	if err != nil {
		return nil, fmt.Errorf("admit obsolete publication output cleanup: bind River job: %w", err)
	}
	operation.RiverJobID = &result.Job.ID
	return operation, nil
}
