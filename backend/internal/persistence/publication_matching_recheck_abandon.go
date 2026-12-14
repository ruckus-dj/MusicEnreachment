package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type MatchingRecheckAbandonmentPreview struct {
	Revision  string                               `json:"revision"`
	Positions []MatchingRecheckAbandonmentPosition `json:"positions"`
}

type MatchingRecheckAbandonmentPosition struct {
	OperationID  uuid.UUID `json:"operation_id"`
	RelativePath string    `json:"relative_path"`
	Committed    bool      `json:"committed"`
}

type MatchingRecheckAbandonmentPredecessor struct {
	Current          TrackPublication
	NamespaceClaimID uuid.UUID
	AbsentTargetPath string
}

type matchingRecheckAbandonment struct {
	preview      MatchingRecheckAbandonmentPreview
	recheckID    uuid.UUID
	outputRoot   string
	endpoints    []matchingRecheckPublicationEndpoints
	predecessors []MatchingRecheckAbandonmentPredecessor
	pending      []publicationMatchingRecheckMember
	deliveries   []matchingRecheckAbandonmentDelivery
	recheckRow   string
	memberRows   string
}

func (repository *SetupManagerRepository) PreviewMatchingRecheckAbandonment(ctx context.Context, operationID uuid.UUID) (MatchingRecheckAbandonmentPreview, error) {
	scope, err := repository.previewMatchingRecheckAbandonment(ctx, operationID)
	return scope.preview, err
}

func (repository *SetupManagerRepository) previewMatchingRecheckAbandonment(ctx context.Context, operationID uuid.UUID) (matchingRecheckAbandonment, error) {
	var scope matchingRecheckAbandonment
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		scope, err = readMatchingRecheckAbandonment(ctx, tx, operationID)
		return err
	})
	return scope, err
}

// AbandonMatchingRecheckPublications closes a failed recheck without native
// mutation or re-arming it. The scope fence covers every member, and verify
// must prove all unfinished predecessors still match their installed bytes.
func (repository *SetupManagerRepository) AbandonMatchingRecheckPublications(
	ctx context.Context, operationID uuid.UUID, revision string,
	acquire AcquireMatchingRecheckPublicationScope,
	verify func(context.Context, string, []MatchingRecheckAbandonmentPredecessor) error,
) error {
	if operationID == uuid.Nil || !validSHA256(revision) || acquire == nil || verify == nil {
		return ErrPublicationAdmissionConflict
	}
	expected, err := repository.previewMatchingRecheckAbandonment(ctx, operationID)
	if err != nil {
		return err
	}
	if expected.preview.Revision != revision {
		return ErrPublicationAdmissionConflict
	}
	unlock, err := acquire(ctx, matchingRecheckWriterEndpoints(expected.endpoints))
	if err != nil {
		return fmt.Errorf("lock matching recheck abandonment: %w", err)
	}
	defer unlock()
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		scope, err := readMatchingRecheckAbandonment(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if scope.preview.Revision != revision {
			return ErrPublicationAdmissionConflict
		}
		if err := verify(ctx, scope.outputRoot, scope.predecessors); err != nil {
			return fmt.Errorf("verify unchanged matching recheck output: %w", err)
		}
		scope, err = readMatchingRecheckAbandonment(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if scope.preview.Revision != revision {
			return ErrPublicationAdmissionConflict
		}
		for i, member := range scope.pending {
			if err := releaseMatchingRecheckAbandonedAttempt(ctx, tx, member, scope.deliveries[i]); err != nil {
				return err
			}
		}
		removed, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck
			WHERE id=? AND to_jsonb(matching_local_recheck)=?::jsonb AND `+matchingRecheckActiveEpoch+` AND `+publicationRecheckWithoutInstall+`
			AND (SELECT jsonb_agg(to_jsonb(m) ORDER BY m.operation_id) FROM matching_local_recheck_publication m
				WHERE m.recheck_id=matching_local_recheck.id)=?::jsonb`,
			scope.recheckID, scope.recheckRow, scope.pending[0].OutputEpoch, scope.memberRows)
		if err != nil {
			return fmt.Errorf("close abandoned matching recheck: %w", err)
		}
		if removed != 1 {
			return ErrPublicationAdmissionConflict
		}
		for i, member := range scope.pending {
			if err := deleteMatchingRecheckAbandonedOperation(ctx, tx, member, scope.deliveries[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func readMatchingRecheckAbandonment(ctx context.Context, tx bun.Tx, operationID uuid.UUID) (matchingRecheckAbandonment, error) {
	var scope matchingRecheckAbandonment
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
		return scope, fmt.Errorf("read matching recheck abandonment epoch: %w", err)
	}
	recheckQuery := `SELECT recheck.id,to_jsonb(recheck)::text,
		(SELECT jsonb_agg(to_jsonb(m) ORDER BY m.operation_id) FROM matching_local_recheck_publication m
			WHERE m.recheck_id=recheck.id)::text
		FROM matching_local_recheck recheck
		JOIN matching_local_recheck_publication member ON member.recheck_id=recheck.id
		WHERE member.operation_id=? AND member.committed_at IS NULL AND recheck.state='publishing'`
	if err := tx.NewRaw(recheckQuery, operationID).Scan(ctx, &scope.recheckID, &scope.recheckRow, &scope.memberRows); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return scope, ErrPublicationAdmissionConflict
		}
		return scope, fmt.Errorf("read matching recheck to abandon: %w", err)
	}
	_, outputRoot, _, err := readRuntimeRoots(ctx, tx)
	if err != nil {
		return scope, err
	}
	scope.outputRoot = outputRoot
	var members []publicationMatchingRecheckMember
	if err := tx.NewRaw(`SELECT m.* FROM jsonb_populate_recordset(NULL::matching_local_recheck_publication,?::jsonb) m
		ORDER BY m.operation_id`, scope.memberRows).Scan(ctx, &members); err != nil {
		return scope, fmt.Errorf("read matching recheck abandonment members: %w", err)
	}
	scope.endpoints, err = readMatchingRecheckPublicationEndpoints(ctx, tx, members)
	if err != nil {
		return scope, err
	}
	hasCommitted := false
	for i, member := range members {
		if member.OutputEpoch != epoch || member.PredecessorPositionID == nil || member.PredecessorGeneration == nil || member.PredecessorClaimID == nil {
			return scope, ErrPublicationAdmissionConflict
		}
		var witness matchingRecheckPublicationPredecessorWitness
		if err := decodeStrictJSON(member.PredecessorSnapshot, &witness); err != nil ||
			witness.Version != 1 || witness.PositionID != *member.PredecessorPositionID || witness.OutputEpoch != epoch ||
			witness.Generation != *member.PredecessorGeneration || witness.NamespaceClaimID != *member.PredecessorClaimID ||
			witness.RelativePath != witness.Current.RelativePath || witness.Current.Generation != witness.Generation {
			return scope, ErrPublicationAdmissionConflict
		}
		scope.preview.Positions = append(scope.preview.Positions, MatchingRecheckAbandonmentPosition{
			OperationID: member.OperationID, RelativePath: witness.RelativePath, Committed: member.CommittedAt != nil,
		})
		if member.CommittedAt != nil {
			hasCommitted = true
			continue
		}
		endpoints := scope.endpoints[i]
		// Native verification is read-only, but abandonment releases the
		// unfinished member's namespace and attempt authority. Do not exempt
		// even that member's own permit: it first needs install recovery.
		if err := readPublicationInstallEndpointConflictsTx(
			ctx, tx, epoch, uuid.Nil,
			endpoints.Predecessor.installEndpoint(), endpoints.Target.installEndpoint(),
		); err != nil {
			return scope, fmt.Errorf("check matching recheck abandonment native install custody: %w", err)
		}
		var current TrackPublication
		if err := tx.NewSelect().Model(&current).Where("position_id=?", witness.PositionID).Scan(ctx); err != nil {
			return scope, fmt.Errorf("read matching recheck abandonment predecessor: %w", err)
		}
		if !publicationCurrentMatchesWitnessFileVersion(current, witness.Current, epoch) {
			return scope, ErrPublicationAdmissionConflict
		}
		var claim uuid.UUID
		claimQuery := `SELECT c.id FROM publication_namespace_claim c JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
			WHERE c.id=? AND c.epoch=? AND c.node_kind='file' AND c.owner_position_id=? AND c.relative_path=?
			AND r.position_id=? AND r.generation=?`
		if err := tx.NewRaw(claimQuery, witness.NamespaceClaimID, epoch, witness.PositionID,
			witness.RelativePath, witness.PositionID, witness.Generation).Scan(ctx, &claim); err != nil {
			return scope, fmt.Errorf("read matching recheck abandonment predecessor claim: %w", err)
		}
		delivery, err := readMatchingRecheckAbandonmentDelivery(ctx, tx, member, false)
		if err != nil {
			return scope, err
		}
		pred := MatchingRecheckAbandonmentPredecessor{Current: current, NamespaceClaimID: claim}
		if !member.SamePath {
			var manifest struct {
				Version int                        `json:"version"`
				Nodes   []PublicationNamespaceNode `json:"nodes"`
			}
			if decodeStrictJSON(delivery.Attempt.NamespaceManifest, &manifest) != nil ||
				manifest.Version != 1 || validatePublicationManifest(manifest.Nodes) != nil {
				return scope, ErrPublicationAdmissionConflict
			}
			for _, node := range manifest.Nodes {
				if node.NodeKind == "file" {
					target := scope.endpoints[i].Target
					if pred.AbsentTargetPath != "" || node.RelativePath == witness.RelativePath ||
						node.RelativePath != target.RelativePath || node.CanonicalKey != target.CanonicalKey {
						return scope, ErrPublicationAdmissionConflict
					}
					pred.AbsentTargetPath = node.RelativePath
				}
			}
			if pred.AbsentTargetPath == "" {
				return scope, ErrPublicationAdmissionConflict
			}
		}
		delivery.TargetClaimID = endpoints.Target.ClaimID
		scope.deliveries = append(scope.deliveries, delivery)
		scope.pending = append(scope.pending, member)
		scope.predecessors = append(scope.predecessors, pred)
	}
	if !hasCommitted || len(scope.pending) == 0 {
		return scope, ErrPublicationAdmissionConflict
	}
	encoded, err := json.Marshal(struct {
		Recheck    string
		Root       string
		Members    []publicationMatchingRecheckMember
		Endpoints  []matchingRecheckPublicationEndpoints
		Deliveries []matchingRecheckAbandonmentDelivery
	}{scope.recheckRow, outputRoot, members, scope.endpoints, scope.deliveries})
	if err != nil {
		return scope, fmt.Errorf("encode matching recheck abandonment revision: %w", err)
	}
	hash := sha256.Sum256(encoded)
	scope.preview.Revision = hex.EncodeToString(hash[:])
	return scope, nil
}

type matchingRecheckAbandonmentDelivery struct {
	Attempt          TrackPublicationAttempt
	OperationAttempt int
	JobID            int64
	Claims           []PublicationExecutionClaim
	AttemptRow       string
	OperationRow     string
	ClaimRows        string
	TargetClaimID    uuid.UUID
}

func readMatchingRecheckAbandonmentDelivery(ctx context.Context, tx bun.Tx, member publicationMatchingRecheckMember, _ bool) (matchingRecheckAbandonmentDelivery, error) {
	var delivery matchingRecheckAbandonmentDelivery
	var operation Operation
	if err := tx.NewRaw(`SELECT to_jsonb(a)::text,to_jsonb(o)::text,
		COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.application_attempt) FROM publication_execution_claim c
			WHERE c.operation_id=o.id),'[]'::jsonb)::text
		FROM track_publication_attempt a JOIN operation o ON o.id=a.operation_id WHERE o.id=?`, member.OperationID).
		Scan(ctx, &delivery.AttemptRow, &delivery.OperationRow, &delivery.ClaimRows); err != nil {
		return delivery, fmt.Errorf("observe abandoned matching recheck delivery: %w", matchingRetirementConflict(err))
	}
	if err := tx.NewRaw(`SELECT * FROM jsonb_populate_record(NULL::track_publication_attempt,?::jsonb)`, delivery.AttemptRow).
		Scan(ctx, &delivery.Attempt); err != nil {
		return delivery, fmt.Errorf("read abandoned matching recheck attempt: %w", err)
	}
	if err := tx.NewRaw(`SELECT * FROM jsonb_populate_record(NULL::operation,?::jsonb)`, delivery.OperationRow).Scan(ctx, &operation); err != nil {
		return delivery, fmt.Errorf("read abandoned matching recheck operation: %w", err)
	}
	attempt := delivery.Attempt
	if attempt.PositionID != member.PositionID || attempt.Epoch != member.OutputEpoch ||
		attempt.CandidateGeneration != member.CandidateGeneration || operation.Kind != "publish_track_v1" ||
		operation.State != "failed" || operation.FinishedAt == nil || operation.RiverJobID == nil {
		return delivery, ErrPublicationAdmissionConflict
	}
	var jobs []struct {
		ID          int64      `bun:"id"`
		Kind        string     `bun:"kind"`
		Attempt     int        `bun:"attempt"`
		State       string     `bun:"state"`
		Matches     bool       `bun:"matches"`
		FinalizedAt *time.Time `bun:"finalized_at"`
	}
	jobQuery := `SELECT id,kind,attempt,state,finalized_at,
			(kind IN (?,?) AND args->>'operation_id'=?) IS TRUE AS matches FROM river_job
		WHERE id=? OR (kind IN (?,?) AND args->>'operation_id'=?) ORDER BY id`
	if err := tx.NewRaw(jobQuery,
		(publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind(), member.OperationID.String(),
		*operation.RiverJobID, (publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind(), member.OperationID.String()).Scan(ctx, &jobs); err != nil {
		return delivery, fmt.Errorf("read abandoned matching recheck jobs: %w", err)
	}
	var jobAttempt int
	var foundJob bool
	var assetPreinstall bool
	for _, job := range jobs {
		if !job.Matches || job.FinalizedAt == nil || (job.State != "completed" && job.State != "cancelled" && job.State != "discarded") {
			return delivery, ErrPublicationAdmissionConflict
		}
		if job.ID == *operation.RiverJobID {
			foundJob = true
			jobAttempt = job.Attempt
			assetPreinstall = job.Kind == (publication.AssetsArgs{}).Kind()
		}
	}
	delivery.JobID = *operation.RiverJobID
	if err := tx.NewRaw(`SELECT c.* FROM jsonb_populate_recordset(NULL::publication_execution_claim,?::jsonb) c
		ORDER BY c.application_attempt`, delivery.ClaimRows).Scan(ctx, &delivery.Claims); err != nil {
		return delivery, fmt.Errorf("read abandoned matching recheck claims: %w", err)
	}
	quiescent := false
	for _, claim := range delivery.Claims {
		if claim.State != "quiescent" || claim.Epoch != attempt.Epoch {
			return delivery, ErrPublicationAdmissionConflict
		}
		if claim.ApplicationAttempt == operation.Attempt && claim.RiverJobID == delivery.JobID &&
			(claim.RiverAttempt == jobAttempt || !foundJob && claim.RiverAttempt > 0) {
			quiescent = true
		}
	}
	// A terminal asset delivery whose worker never installed anything is a
	// pre-install attempt even when River already counted an attempt.
	if !quiescent && (len(delivery.Claims) != 0 || attempt.Phase != "queued" || operation.StartedAt != nil ||
		jobAttempt != 0 && !assetPreinstall) {
		return delivery, ErrPublicationAdmissionConflict
	}
	// A pruned job cannot be redelivered. The failed operation plus its exact
	// returned claim (or provably untouched queued attempt) still prove native
	// quiescence; a present matching job must have been proven terminal above.
	delivery.OperationAttempt = operation.Attempt
	return delivery, nil
}

func releaseMatchingRecheckAbandonedAttempt(ctx context.Context, tx bun.Tx, member publicationMatchingRecheckMember, delivery matchingRecheckAbandonmentDelivery) error {
	result, err := tx.NewRaw(`WITH released AS (
		DELETE FROM track_publication_attempt WHERE operation_id=? AND to_jsonb(track_publication_attempt)=?::jsonb
			AND `+publicationAttemptWithoutInstall+`
		RETURNING position_id
	) `+advanceReleasedOwnersSQL, member.OperationID, delivery.AttemptRow).Exec(ctx)
	if err != nil {
		return fmt.Errorf("release abandoned matching recheck attempt: %w", err)
	}
	if err := requireRowsAffected(result, 1, "release abandoned matching recheck attempt"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}

	var released []uuid.UUID
	if err := tx.NewRaw(`DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
		WHERE c.id=r.namespace_claim_id AND c.epoch=? AND r.position_id=? AND r.generation=?
		RETURNING r.namespace_claim_id`, member.OutputEpoch, member.PositionID, member.CandidateGeneration).
		Scan(ctx, &released); err != nil {
		return fmt.Errorf("release abandoned matching recheck candidate reservations: %w", err)
	}
	if !slices.Contains(released, delivery.TargetClaimID) {
		return ErrPublicationAdmissionConflict
	}
	if !member.SamePath {
		result, err := tx.NewRaw(`DELETE FROM publication_namespace_claim c
			WHERE c.id=? AND c.epoch=? AND c.owner_position_id=? AND c.node_kind='file'
			AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
			AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids))`,
			delivery.TargetClaimID, member.OutputEpoch, member.PositionID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("release unused matching destination claim: %w", err)
		}
		if err := requireRowsAffected(result, 1, "release unused matching destination claim"); err != nil {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
	}
	for _, query := range []string{
		releasePublicationHoldSQL,
		`DELETE FROM operation_tool_read_hold WHERE operation_id=?`,
	} {
		if _, err := tx.NewRaw(query, member.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("retire abandoned matching recheck attempt: %w", err)
		}
	}
	result, err = tx.NewRaw(`DELETE FROM publication_execution_claim c USING
		jsonb_populate_recordset(NULL::publication_execution_claim,?::jsonb) expected
		WHERE c.operation_id=? AND c.application_attempt=expected.application_attempt
			AND c.state='quiescent' AND to_jsonb(c)=to_jsonb(expected)`,
		delivery.ClaimRows, member.OperationID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("release abandoned matching recheck claims: %w", err)
	}
	if err := requireRowsAffected(result, int64(len(delivery.Claims)), "release abandoned matching recheck claims"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return nil
}

func deleteMatchingRecheckAbandonedOperation(ctx context.Context, tx bun.Tx, member publicationMatchingRecheckMember, delivery matchingRecheckAbandonmentDelivery) error {
	var removed uuid.UUID
	err := tx.NewRaw(operationWriteReturningSQL(`DELETE FROM operation
		WHERE id=? AND state='failed' AND to_jsonb(operation)=?::jsonb
			AND NOT EXISTS (SELECT 1 FROM publication_execution_claim c WHERE c.operation_id=operation.id)
			AND NOT EXISTS (SELECT 1 FROM river_job job WHERE (job.id=operation.river_job_id
				OR (job.kind IN (?,?) AND job.args->>'operation_id'=operation.id::text))
				AND (job.finalized_at IS NULL OR job.state NOT IN ('completed','cancelled','discarded')))`,
		`id`, `id`), member.OperationID, delivery.OperationRow,
		(publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind()).Scan(ctx, &removed)
	if err != nil {
		return fmt.Errorf("retire abandoned matching recheck operation: %w", matchingRetirementConflict(err))
	}
	return NotifyPublicationReconciliationPosition(ctx, tx, member.OutputEpoch, member.PositionID)
}
