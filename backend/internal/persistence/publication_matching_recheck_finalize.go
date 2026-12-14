package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// ErrMatchingRecheckMovedOutputPending means the exact receipt set still needs
// proof before it can be finalized.
var ErrMatchingRecheckMovedOutputPending = errors.New("matching recheck moved output proof is pending")

// matchingRecheckMovedOutput is one committed different-path publication and
// the predecessor CURRENT its receipt froze at admission. Retain records the
// protected case: the CURRENT stays and only the membership is closed.
type matchingRecheckMovedOutput struct {
	member             publicationMatchingRecheckMember
	current            TrackPublication
	retain             bool
	destination        TrackPublication
	destinationClaimID uuid.UUID
}

// matchingRecheckMovedCleanup is one moved receipt decided by complete success.
// A nil proof keeps the predecessor CURRENT and its associations; only the
// recheck receipt and source veto are released.
type matchingRecheckMovedCleanup struct {
	member  publicationMatchingRecheckMember
	current TrackPublication
	proof   *ObsoletePublicationOutputCleanupAdmission
}

type matchingRecheckMovedScope struct {
	members   []publicationMatchingRecheckMember
	endpoints []matchingRecheckPublicationEndpoints
}

func readMatchingRecheckMovedScope(ctx context.Context, tx bun.Tx, recheckID, epoch uuid.UUID, lock bool) (matchingRecheckMovedScope, error) {
	var scope matchingRecheckMovedScope
	var id uuid.UUID
	recheckQuery := `SELECT r.id FROM matching_local_recheck r
		JOIN publication_namespace_state ns ON ns.singleton=true AND ns.output_epoch=?
		WHERE r.id=? AND r.state='publishing'`
	memberQuery := `SELECT * FROM matching_local_recheck_publication WHERE recheck_id=? ORDER BY operation_id`
	if lock {
		recheckQuery += ` FOR UPDATE OF r`
		memberQuery += ` FOR UPDATE`
	}
	if err := tx.NewRaw(recheckQuery, epoch, recheckID).Scan(ctx, &id); err != nil {
		return scope, matchingRecheckPublicationScopeError("read publishing recheck", err)
	}
	if err := tx.NewRaw(memberQuery, recheckID).Scan(ctx, &scope.members); err != nil {
		return scope, fmt.Errorf("read matching recheck moved receipts: %w", err)
	}
	hasMove := false
	for _, member := range scope.members {
		if member.CommittedAt == nil || member.OutputEpoch != epoch {
			return scope, ErrPublicationAdmissionConflict
		}
		hasMove = hasMove || !member.SamePath
	}
	if !hasMove {
		return scope, ErrPublicationAdmissionConflict
	}
	var err error
	scope.endpoints, err = readMatchingRecheckPublicationEndpoints(ctx, tx, scope.members)
	return scope, err
}

func (repository *SetupManagerRepository) finalizeMatchingRecheckMovedOutputs(
	ctx context.Context,
	recheckID uuid.UUID,
	expectedEpoch uuid.UUID,
	acquire AcquireMatchingRecheckPublicationScope,
	capture func(context.Context, string, TrackPublication, uuid.UUID) (*ObsoletePublicationOutputCleanupAdmission, error),
) error {
	var scope matchingRecheckMovedScope
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		scope, err = readMatchingRecheckMovedScope(ctx, tx, recheckID, expectedEpoch, false)
		return err
	})
	if errors.Is(err, ErrPublicationAdmissionConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock, err := acquire(ctx, matchingRecheckWriterEndpoints(scope.endpoints))
	if err != nil {
		return fmt.Errorf("lock matching recheck moved outputs: %w", err)
	}
	defer unlock()
	outputs, err := repository.readMatchingRecheckMovedOutputs(ctx, recheckID, expectedEpoch, scope)
	if err != nil {
		return fmt.Errorf("read committed moved outputs: %w", err)
	}
	if len(outputs) == 0 {
		return nil
	}
	if repository.riverInserter == nil {
		return errors.New("finalize matching recheck moved outputs: River inserter is unavailable")
	}
	proofs := make([]*ObsoletePublicationOutputCleanupAdmission, len(outputs))
	for index, output := range outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if output.retain {
			// Protection was already proved in the preflight. The locked
			// transaction re-checks it; a flip to retireable without a proof is
			// only pending for this tick.
			continue
		}
		// The callback must re-prove the CURRENT bytes natively and return only
		// frozen authority for this exact predecessor target.
		proof, err := capture(ctx, output.current.RelativePath, output.current, *output.member.PredecessorClaimID)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A missing, drifted or otherwise unprovable output is pending, not a
			// cleanup decision: keep CURRENT and try again on a later tick.
			return nil
		}
		if proof == nil {
			return nil
		}
		destinationProof, err := capture(ctx, output.destination.RelativePath, output.destination, output.destinationClaimID)
		if err != nil || destinationProof == nil {
			return ctx.Err()
		}
		proofs[index] = proof
	}
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return repository.finalizeMatchingRecheckMovedOutputsTx(ctx, tx, recheckID, expectedEpoch, scope, outputs, proofs)
	})
	if errors.Is(err, ErrOrdinaryPublicationInstallPending) || errors.Is(err, ErrPreparedPublicationInstallPending) {
		return errors.Join(ErrMatchingRecheckMovedOutputPending, err)
	}
	if errors.Is(err, ErrPublicationAdmissionConflict) {
		// Drift keeps the predecessor CURRENT and the obligation pending.
		return nil
	}
	return err
}

// FinalizeMatchingRecheckMovedOutputSet finalizes only the captured recheck and
// epoch. A stale delivery is harmless and cannot authorize a newer output set.
func (repository *SetupManagerRepository) FinalizeMatchingRecheckMovedOutputSet(
	ctx context.Context,
	recheckID, epoch uuid.UUID,
	acquire AcquireMatchingRecheckPublicationScope,
	capture func(context.Context, string, TrackPublication, uuid.UUID) (*ObsoletePublicationOutputCleanupAdmission, error),
) error {
	if repository == nil || repository.db == nil || acquire == nil || capture == nil {
		return errors.New("finalize matching recheck moved output set: repository, scope fence and capture are required")
	}
	if recheckID == uuid.Nil || epoch == uuid.Nil {
		return errors.New("finalize matching recheck moved output set: recheck and epoch are required")
	}
	if err := repository.finalizeMatchingRecheckMovedOutputs(ctx, recheckID, epoch, acquire, capture); err != nil {
		return err
	}
	var pending bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_local_recheck r
		JOIN publication_namespace_state ns ON ns.singleton=true AND ns.output_epoch=?
		WHERE r.id=? AND r.state='publishing'
			AND EXISTS (SELECT 1 FROM matching_local_recheck_publication p
				WHERE p.recheck_id=r.id AND p.output_epoch=? AND NOT p.same_path AND p.committed_at IS NOT NULL)
			AND NOT EXISTS (SELECT 1 FROM matching_local_recheck_publication p
				WHERE p.recheck_id=r.id AND (p.output_epoch<>? OR p.committed_at IS NULL))
	)`, epoch, recheckID, epoch, epoch).Scan(ctx, &pending)
	if err != nil {
		return fmt.Errorf("check matching recheck moved output pending: %w", err)
	}
	if pending {
		return ErrMatchingRecheckMovedOutputPending
	}
	return nil
}

// readMatchingRecheckMovedOutputs freezes the proof inputs under the endpoint
// fence without holding database row locks during native proof.
func (repository *SetupManagerRepository) readMatchingRecheckMovedOutputs(ctx context.Context, recheckID, epoch uuid.UUID, expected matchingRecheckMovedScope) ([]matchingRecheckMovedOutput, error) {
	var outputs []matchingRecheckMovedOutput
	skip := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		scope, err := readMatchingRecheckMovedScope(ctx, tx, recheckID, epoch, false)
		if errors.Is(err, ErrPublicationAdmissionConflict) {
			skip = true
			return nil
		}
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(scope, expected) {
			skip = true
			return nil
		}
		for i, member := range scope.members {
			if member.SamePath {
				continue
			}
			var current TrackPublication
			err := tx.NewSelect().Model(&current).Where("position_id=?", *member.PredecessorPositionID).Scan(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				skip = true
				return nil
			}
			if err != nil {
				return err
			}
			if !matchingRecheckMovedMemberMatchesCurrent(member, current) {
				skip = true
				return nil
			}
			// Decide protection before requiring native proof: a protected
			// predecessor is a definitive retention, so an unprovable output must
			// not keep its membership pending forever. The locked transaction
			// repeats this decision under the gates.
			retire, err := matchingRecheckPredecessorCanRetireTx(ctx, tx, &member, current)
			if err != nil {
				if errors.Is(err, ErrPublicationAdmissionConflict) {
					skip = true
					return nil
				}
				return err
			}
			output := matchingRecheckMovedOutput{member: member, current: current, retain: !retire}
			if retire {
				err := tx.NewSelect().Model(&output.destination).Where("position_id=? AND epoch=? AND generation=?",
					member.PositionID, member.OutputEpoch, member.CandidateGeneration).Scan(ctx)
				if errors.Is(err, sql.ErrNoRows) {
					skip = true
					return nil
				}
				if err != nil {
					return err
				}
				endpoint := scope.endpoints[i].Target
				if output.destination.RelativePath != endpoint.RelativePath {
					skip = true
					return nil
				}
				output.destinationClaimID = endpoint.ClaimID
			}
			outputs = append(outputs, output)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if skip {
		return nil, nil
	}
	return outputs, nil
}

// matchingRecheckMovedMemberMatchesCurrent recognizes only the exact
// cross-position receipt and the predecessor witness it froze at admission.
func matchingRecheckMovedMemberMatchesCurrent(member publicationMatchingRecheckMember, current TrackPublication) bool {
	if member.SamePath || member.CommittedAt == nil || member.PredecessorPositionID == nil ||
		member.PredecessorGeneration == nil || member.PredecessorClaimID == nil ||
		member.PositionID == uuid.Nil || member.PositionID == *member.PredecessorPositionID {
		return false
	}
	var witness matchingRecheckPublicationPredecessorWitness
	if decodeStrictJSON(member.PredecessorSnapshot, &witness) != nil || witness.Version != 1 ||
		witness.PositionID != *member.PredecessorPositionID || witness.Generation != *member.PredecessorGeneration ||
		witness.OutputEpoch != member.OutputEpoch || witness.NamespaceClaimID != *member.PredecessorClaimID ||
		witness.Current.RelativePath != witness.RelativePath || witness.Current.Generation != witness.Generation {
		return false
	}
	return current.PositionID == witness.PositionID && current.Epoch == witness.OutputEpoch &&
		current.Generation == witness.Generation && current.RelativePath == witness.RelativePath &&
		publicationCurrentMatchesWitnessFileVersion(current, witness.Current, witness.OutputEpoch)
}

func (repository *SetupManagerRepository) finalizeMatchingRecheckMovedOutputsTx(
	ctx context.Context,
	tx bun.Tx,
	recheckID uuid.UUID,
	expectedEpoch uuid.UUID,
	scope matchingRecheckMovedScope,
	expected []matchingRecheckMovedOutput,
	proofs []*ObsoletePublicationOutputCleanupAdmission,
) error {
	if len(expected) == 0 || len(expected) != len(proofs) {
		return ErrPublicationAdmissionConflict
	}
	proofByOperation := make(map[uuid.UUID]*ObsoletePublicationOutputCleanupAdmission, len(expected))
	expectedByOperation := make(map[uuid.UUID]matchingRecheckMovedOutput, len(expected))
	for index, output := range expected {
		if output.member.OperationID == uuid.Nil {
			return ErrPublicationAdmissionConflict
		}
		if _, exists := proofByOperation[output.member.OperationID]; exists {
			return ErrPublicationAdmissionConflict
		}
		proofByOperation[output.member.OperationID] = proofs[index]
		expectedByOperation[output.member.OperationID] = output
	}

	// Lock order: shared output admission, exact incumbent sources, output
	// epoch, and the affected predecessor/destination endpoints.
	// The retired predecessor output still belongs to the current output epoch.
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return fmt.Errorf("finalize matching recheck moved outputs: lock output admission gate: %w", err)
	}
	if err := lockMatchingRecheckRetirementSources(ctx, tx, recheckID); err != nil {
		return fmt.Errorf("finalize matching recheck moved outputs: guard incumbent sources: %w", err)
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &epoch); err != nil {
		return fmt.Errorf("finalize matching recheck moved outputs: lock output epoch: %w", err)
	}
	if epoch != expectedEpoch {
		return ErrPublicationAdmissionConflict
	}
	var positions []uuid.UUID
	for _, member := range scope.members {
		if member.SamePath {
			continue
		}
		if member.PredecessorPositionID == nil {
			return ErrPublicationAdmissionConflict
		}
		positions = append(positions, *member.PredecessorPositionID, member.PositionID)
	}
	if err := lockMatchingRecheckRetirementPositions(ctx, tx, positions); err != nil {
		return err
	}

	currentScope, err := readMatchingRecheckMovedScope(ctx, tx, recheckID, epoch, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(scope, currentScope) {
		return ErrPublicationAdmissionConflict
	}

	plan := make([]matchingRecheckMovedCleanup, 0, len(expected))
	for index := range currentScope.members {
		member := &currentScope.members[index]
		if member.SamePath {
			continue
		}
		proof, exists := proofByOperation[member.OperationID]
		if !exists || member.CommittedAt == nil || member.SamePath || member.OutputEpoch != epoch {
			return ErrPublicationAdmissionConflict
		}
		current, witness, err := lockMatchingRecheckMovedCurrentWith(ctx, tx, member, publicationCurrentMatchesWitnessFileVersion)
		if err != nil {
			return err
		}
		retire, err := matchingRecheckPredecessorCanRetireTx(ctx, tx, member, current)
		if err != nil {
			return err
		}
		if !retire {
			// Definitive no-retirement on complete success.
			plan = append(plan, matchingRecheckMovedCleanup{member: *member, current: current})
			continue
		}
		if proof == nil {
			// Protection changed since the preflight proved it safe, so this tick
			// has no native evidence. Keep CURRENT and retry with proof next tick.
			return ErrPublicationAdmissionConflict
		}
		if err := validateMatchingRecheckMovedOutputProof(member, current, witness, proof); err != nil {
			return err
		}
		if err := lockMatchingRecheckMovedDestinationTx(ctx, tx, member, current, expectedByOperation[member.OperationID]); err != nil {
			return err
		}
		endpoints := currentScope.endpoints[index]
		if err := checkPublicationInstallEndpointConflictsTx(
			ctx, tx, epoch, uuid.Nil,
			endpoints.Predecessor.installEndpoint(), endpoints.Target.installEndpoint(),
		); err != nil {
			return fmt.Errorf("finalize matching recheck moved outputs: check native install custody: %w", err)
		}
		plan = append(plan, matchingRecheckMovedCleanup{member: *member, current: current, proof: proof})
	}

	// Every receipt of the recheck passed the complete-success proof. A proved
	// receipt retires its exact predecessor publication, owned associations and
	// output cleanup authority; a protected receipt keeps CURRENT untouched.
	for _, cleanup := range plan {
		if cleanup.proof == nil {
			continue
		}
		if err := removeMatchingRecheckPredecessorCurrentTx(ctx, tx, cleanup.current); err != nil {
			return err
		}
		// The association helper is authorized only after
		// matchingRecheckPredecessorCanRetireTx attested the exact owned sources,
		// no manual authority, no shared track and no live shared recheck.
		if err := retireMatchingRecheckMovedAssociationTx(ctx, tx, &cleanup.member, cleanup.current); err != nil {
			return err
		}
		if _, err := repository.AdmitObsoletePublicationOutputCleanupTx(ctx, tx, *cleanup.proof, repository.riverInserter,
			func(id uuid.UUID) river.JobArgs { return ObsoletePublicationOutputCleanupJobArgs{OperationID: id} }, nil); err != nil {
			return fmt.Errorf("finalize matching recheck moved outputs: %w", err)
		}
	}
	// All moved receipts are consumed by this decision; the existing close path
	// then releases the recheck and its source veto exactly once, for both
	// retired and protected predecessors.
	removed, err := tx.NewRaw(`DELETE FROM matching_local_recheck_publication
		WHERE recheck_id=? AND NOT same_path AND `+publicationMemberWithoutInstall, recheckID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("finalize matching recheck moved outputs: consume moved receipts: %w", err)
	}
	if err := requireRowsAffected(removed, int64(len(plan)), "consume moved matching receipts"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	if err := closeMatchingRecheckAfterPublicationReceiptsTx(ctx, tx, recheckID); err != nil {
		return err
	}
	return nil
}

// validateMatchingRecheckMovedOutputProof requires the native evidence returned
// by capture to describe the exact predecessor CURRENT and claim, including the
// frozen file version.
func validateMatchingRecheckMovedOutputProof(
	member *publicationMatchingRecheckMember,
	current TrackPublication,
	witness matchingRecheckPublicationPredecessorWitness,
	proof *ObsoletePublicationOutputCleanupAdmission,
) error {
	if member.SamePath || member.PredecessorPositionID == nil || member.PredecessorGeneration == nil ||
		member.PredecessorClaimID == nil || proof == nil {
		return ErrPublicationAdmissionConflict
	}
	if current.PositionID != *member.PredecessorPositionID || current.Epoch != member.OutputEpoch ||
		current.Generation != *member.PredecessorGeneration || current.RelativePath != witness.RelativePath {
		return ErrPublicationAdmissionConflict
	}
	ownership := witness.Current.Ownership
	if ownership.SizeBytes == nil || *ownership.SizeBytes < 0 || ownership.MTime == nil {
		return ErrPublicationAdmissionConflict
	}
	if proof.Epoch != current.Epoch || proof.PositionID != current.PositionID ||
		proof.Generation != current.Generation || proof.NamespaceClaimID != *member.PredecessorClaimID ||
		proof.RelativePath != current.RelativePath || !filepath.IsAbs(proof.NativePath) ||
		proof.FileSize != *ownership.SizeBytes || proof.ModifiedAt.UnixMicro() != *ownership.MTime {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// lockMatchingRecheckMovedDestinationTx requires the committed publication that
// moved the member to remain the destination CURRENT. If it was replaced or
// removed, retiring the old output could discard the only remaining copy.
func lockMatchingRecheckMovedDestinationTx(
	ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember, predecessor TrackPublication, checked matchingRecheckMovedOutput,
) error {
	var destination TrackPublication
	err := tx.NewSelect().Model(&destination).Where("position_id=?", member.PositionID).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("lock matching recheck moved destination: %w", err)
	}
	var expectedOwnership PublicationCurrentOwnership
	if destination.PositionID != member.PositionID || destination.Epoch != member.OutputEpoch ||
		destination.Generation != member.CandidateGeneration || destination.RelativePath == "" ||
		destination.RelativePath == predecessor.RelativePath || destination.RelativePath != checked.destination.RelativePath ||
		decodeStrictJSON(checked.destination.Ownership, &expectedOwnership) != nil || expectedOwnership.Version != PublicationCurrentOwnershipVersion ||
		!matchesRegisteredPublicationVersion(destination.Ownership, expectedOwnership.Identity) {
		return ErrPublicationAdmissionConflict
	}
	claimID, err := matchingRecheckMovedDestinationClaim(ctx, tx, destination)
	if errors.Is(err, sql.ErrNoRows) || err == nil && claimID != checked.destinationClaimID {
		return ErrPublicationAdmissionConflict
	}
	return err
}

func matchingRecheckMovedDestinationClaim(ctx context.Context, tx bun.Tx, destination TrackPublication) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.NewRaw(`SELECT c.id FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.owner_position_id=? AND c.epoch=? AND c.relative_path=? AND c.node_kind='file'
			AND r.position_id=? AND r.generation=? FOR UPDATE OF c,r`, destination.PositionID, destination.Epoch,
		destination.RelativePath, destination.PositionID, destination.Generation).Scan(ctx, &id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("read matching recheck destination file claim: %w", err)
	}
	return id, err
}
