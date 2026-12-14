package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
}

func (repository *SetupManagerRepository) PreviewMatchingRecheckAbandonment(ctx context.Context, operationID uuid.UUID) (MatchingRecheckAbandonmentPreview, error) {
	scope, err := repository.previewMatchingRecheckAbandonment(ctx, operationID)
	return scope.preview, err
}

func (repository *SetupManagerRepository) previewMatchingRecheckAbandonment(ctx context.Context, operationID uuid.UUID) (matchingRecheckAbandonment, error) {
	var scope matchingRecheckAbandonment
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		scope, err = readMatchingRecheckAbandonment(ctx, tx, operationID, false)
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
		scope, err := readMatchingRecheckAbandonment(ctx, tx, operationID, true)
		if err != nil {
			return err
		}
		if scope.preview.Revision != revision {
			return ErrPublicationAdmissionConflict
		}
		if err := verify(ctx, scope.outputRoot, scope.predecessors); err != nil {
			return fmt.Errorf("verify unchanged matching recheck output: %w", err)
		}
		removed, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck
			WHERE id=? AND state='publishing' AND `+publicationRecheckWithoutInstall, scope.recheckID)
		if err != nil {
			return fmt.Errorf("close abandoned matching recheck: %w", err)
		}
		if removed != 1 {
			return ErrPublicationAdmissionConflict
		}
		for _, member := range scope.pending {
			if err := retireMatchingRecheckAbandonedAttempt(ctx, tx, member); err != nil {
				return err
			}
		}
		return nil
	})
}

func readMatchingRecheckAbandonment(ctx context.Context, tx bun.Tx, operationID uuid.UUID, lock bool) (matchingRecheckAbandonment, error) {
	var scope matchingRecheckAbandonment
	epochQuery := `SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`
	if lock {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return scope, err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return scope, err
		}
		epochQuery += ` FOR SHARE`
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(epochQuery).Scan(ctx, &epoch); err != nil {
		return scope, fmt.Errorf("read matching recheck abandonment epoch: %w", err)
	}
	recheckQuery := `SELECT recheck.id FROM matching_local_recheck recheck
		JOIN matching_local_recheck_publication member ON member.recheck_id=recheck.id
		WHERE member.operation_id=? AND member.committed_at IS NULL AND recheck.state='publishing'`
	if err := tx.NewRaw(recheckQuery, operationID).Scan(ctx, &scope.recheckID); err != nil {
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
	memberQuery := `SELECT * FROM matching_local_recheck_publication WHERE recheck_id=? ORDER BY operation_id`
	if err := tx.NewRaw(memberQuery, scope.recheckID).Scan(ctx, &members); err != nil {
		return scope, fmt.Errorf("read matching recheck abandonment members: %w", err)
	}
	if lock {
		// An installer owns both positions before its delivery and receipt
		// rows. Discover here without taking receipt/recheck locks, then
		// revalidate membership after taking the same ordered position set.
		var positions []uuid.UUID
		for _, member := range members {
			if member.OutputEpoch != epoch || member.PredecessorPositionID == nil {
				return scope, ErrPublicationAdmissionConflict
			}
			positions = append(positions, member.PositionID)
			if member.CommittedAt == nil || !member.SamePath {
				// A committed same-path predecessor has already been
				// retired, and its empty position may have been deleted.
				positions = append(positions, *member.PredecessorPositionID)
			}
		}
		if err := lockMatchingRecheckRetirementPositions(ctx, tx, positions); err != nil {
			return scope, err
		}
		var confirmedID uuid.UUID
		if err := tx.NewRaw(recheckQuery+` FOR UPDATE OF recheck`, operationID).Scan(ctx, &confirmedID); err != nil {
			return scope, matchingRetirementConflict(err)
		}
		var confirmed []publicationMatchingRecheckMember
		if err := tx.NewRaw(memberQuery+` FOR UPDATE`, scope.recheckID).Scan(ctx, &confirmed); err != nil {
			return scope, fmt.Errorf("lock matching recheck abandonment members: %w", err)
		}
		if confirmedID != scope.recheckID || !reflect.DeepEqual(members, confirmed) {
			return scope, ErrPublicationAdmissionConflict
		}
	}
	scope.endpoints, err = readMatchingRecheckPublicationEndpoints(ctx, tx, members)
	if err != nil {
		return scope, err
	}
	var deliveries []matchingRecheckAbandonmentDelivery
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
		if lock {
			var claims []uuid.UUID
			if err := tx.NewRaw(`SELECT id FROM publication_namespace_claim WHERE epoch=? AND id IN (?,?)
				ORDER BY canonical_key COLLATE "C" FOR UPDATE`,
				epoch, endpoints.Predecessor.ClaimID, endpoints.Target.ClaimID).Scan(ctx, &claims); err != nil {
				return scope, fmt.Errorf("lock matching recheck abandonment endpoint claims: %w", err)
			}
			claimCount := 2
			if member.SamePath {
				claimCount = 1
			}
			if len(claims) != claimCount {
				return scope, ErrPublicationAdmissionConflict
			}
		}
		// Native verification is read-only, but abandonment releases the
		// unfinished member's namespace and attempt authority. Do not exempt
		// even that member's own permit: it first needs install recovery.
		if err := checkPublicationInstallEndpointConflictsTx(
			ctx, tx, epoch, uuid.Nil,
			endpoints.Predecessor.installEndpoint(), endpoints.Target.installEndpoint(),
		); err != nil {
			return scope, fmt.Errorf("check matching recheck abandonment native install custody: %w", err)
		}
		var current TrackPublication
		predecessor := tx.NewSelect().Model(&current).Where("position_id=?", witness.PositionID)
		if lock {
			predecessor.For("UPDATE")
		}
		if err := predecessor.Scan(ctx); err != nil {
			return scope, fmt.Errorf("read matching recheck abandonment predecessor: %w", err)
		}
		if !publicationCurrentMatchesWitnessFileVersion(current, witness.Current, epoch) {
			return scope, ErrPublicationAdmissionConflict
		}
		var claim uuid.UUID
		claimQuery := `SELECT c.id FROM publication_namespace_claim c JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
			WHERE c.id=? AND c.epoch=? AND c.node_kind='file' AND c.owner_position_id=? AND c.relative_path=?
			AND r.position_id=? AND r.generation=?`
		if lock {
			claimQuery += ` FOR UPDATE OF c,r`
		}
		if err := tx.NewRaw(claimQuery, witness.NamespaceClaimID, epoch, witness.PositionID,
			witness.RelativePath, witness.PositionID, witness.Generation).Scan(ctx, &claim); err != nil {
			return scope, fmt.Errorf("read matching recheck abandonment predecessor claim: %w", err)
		}
		delivery, err := readMatchingRecheckAbandonmentDelivery(ctx, tx, member, lock)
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
		deliveries = append(deliveries, delivery)
		scope.pending = append(scope.pending, member)
		scope.predecessors = append(scope.predecessors, pred)
	}
	if !hasCommitted || len(scope.pending) == 0 {
		return scope, ErrPublicationAdmissionConflict
	}
	encoded, err := json.Marshal(struct {
		RecheckID  uuid.UUID
		Root       string
		Members    []publicationMatchingRecheckMember
		Endpoints  []matchingRecheckPublicationEndpoints
		Deliveries []matchingRecheckAbandonmentDelivery
	}{scope.recheckID, outputRoot, members, scope.endpoints, deliveries})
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
}

func readMatchingRecheckAbandonmentDelivery(ctx context.Context, tx bun.Tx, member publicationMatchingRecheckMember, lock bool) (matchingRecheckAbandonmentDelivery, error) {
	var delivery matchingRecheckAbandonmentDelivery
	var operation Operation
	attemptQuery := tx.NewSelect().Model(&delivery.Attempt).Where("operation_id=?", member.OperationID)
	operationQuery := tx.NewSelect().Model(&operation).Where("id=?", member.OperationID)
	if lock {
		attemptQuery.For("UPDATE")
		operationQuery.For("UPDATE")
	}
	if err := attemptQuery.Scan(ctx); err != nil {
		return delivery, fmt.Errorf("read abandoned matching recheck attempt: %w", err)
	}
	if err := operationQuery.Scan(ctx); err != nil {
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
	if lock {
		jobQuery += ` FOR UPDATE`
	}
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
	claimsQuery := tx.NewSelect().Model(&delivery.Claims).Where("operation_id=?", member.OperationID).Order("application_attempt")
	if lock {
		claimsQuery.For("UPDATE")
	}
	if err := claimsQuery.Scan(ctx); err != nil {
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

func retireMatchingRecheckAbandonedAttempt(ctx context.Context, tx bun.Tx, member publicationMatchingRecheckMember) error {
	var fileClaim uuid.UUID
	if !member.SamePath {
		err := tx.NewRaw(`SELECT c.id FROM publication_namespace_claim c JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
			WHERE c.epoch=? AND c.owner_position_id=? AND c.node_kind='file' AND r.position_id=? AND r.generation=? FOR UPDATE OF c`,
			member.OutputEpoch, member.PositionID, member.PositionID, member.CandidateGeneration).Scan(ctx, &fileClaim)
		if err != nil {
			return fmt.Errorf("lock abandoned matching destination claim: %w", err)
		}
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
		WHERE c.id=r.namespace_claim_id AND c.epoch=? AND r.position_id=? AND r.generation=?`,
		member.OutputEpoch, member.PositionID, member.CandidateGeneration).Exec(ctx); err != nil {
		return fmt.Errorf("release abandoned matching recheck candidate reservations: %w", err)
	}
	if fileClaim != uuid.Nil {
		if _, err := tx.NewRaw(`DELETE FROM publication_namespace_claim c WHERE c.id=?
			AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
			AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids))`,
			fileClaim).Exec(ctx); err != nil {
			return fmt.Errorf("release unused matching destination claim: %w", err)
		}
	}
	for _, query := range []string{
		releasePublicationHoldSQL,
		`DELETE FROM operation_tool_read_hold WHERE operation_id=?`,
		`DELETE FROM publication_execution_claim WHERE operation_id=?`,
		releasePublicationAttemptSQL,
		operationWriteSQL(`DELETE FROM operation WHERE id=? AND state='failed'`),
	} {
		if _, err := tx.NewRaw(query, member.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("retire abandoned matching recheck attempt: %w", err)
		}
	}
	return NotifyPublicationReconciliationPosition(ctx, tx, member.OutputEpoch, member.PositionID)
}
