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

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func matchingRecheckProviderTagContractDigest(input PublicationInputs) (string, error) {
	// Worker start may select a new tool installation, but may not change the
	// admitted tag projection or any of its file and audio witnesses.
	input.Tools = nil
	raw, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("encode matching recheck provider-tag contract: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func matchingRecheckProviderTagMarker(input PublicationInputs) *uuid.UUID {
	if input.ProviderTags == nil {
		return nil
	}
	return input.ProviderTags.MatchingRecheckID
}

// matchingRecheckProviderTagWitness binds both the original and the effective
// contract to the immutable receipt. It is also required for post-rename
// settlement, which does not recheck editable local inputs.
func matchingRecheckProviderTagWitness(
	attempt *TrackPublicationAttempt, member *publicationMatchingRecheckMember, admitted, effective PublicationInputs,
) (matchingRecheckPublicationPredecessorWitness, error) {
	var witness matchingRecheckPublicationPredecessorWitness
	marker := matchingRecheckProviderTagMarker(admitted)
	if marker == nil || member == nil || member.RecheckID != *marker ||
		member.OperationID != attempt.OperationID || member.OutputEpoch != attempt.Epoch ||
		member.PositionID != attempt.PositionID || member.CandidateGeneration != attempt.CandidateGeneration ||
		member.CommittedAt != nil || !member.SamePath || member.CandidatePayloadSHA256 != nil ||
		member.PredecessorPositionID == nil || *member.PredecessorPositionID != attempt.PositionID ||
		member.PredecessorClaimID == nil || *member.PredecessorClaimID == uuid.Nil ||
		member.PredecessorGeneration == nil || *member.PredecessorGeneration == uuid.Nil ||
		attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != *member.PredecessorGeneration {
		return witness, fmt.Errorf("matching recheck provider-tag receipt does not match the attempt: %w", ErrPublicationAdmissionConflict)
	}
	if err := decodeStrictJSON(member.PredecessorSnapshot, &witness); err != nil ||
		witness.Version != 1 || witness.PositionID != member.PositionID || witness.OutputEpoch != member.OutputEpoch ||
		witness.Generation != *member.PredecessorGeneration || witness.NamespaceClaimID != *member.PredecessorClaimID ||
		!validSHA256(witness.LocalProtectionDigest) || !validSHA256(witness.ProviderTagContractDigest) {
		return witness, fmt.Errorf("invalid matching recheck provider-tag witness: %w", ErrPublicationAdmissionConflict)
	}
	for _, input := range []PublicationInputs{admitted, effective} {
		if !validProviderTagRewrite(input) || input.ProviderTags.Refresh != nil ||
			witness.Generation != input.ProviderTags.Current.Generation ||
			witness.RelativePath != input.ProviderTags.Current.RelativePath ||
			!reflect.DeepEqual(witness.Current, input.ProviderTags.Current) {
			return witness, fmt.Errorf("matching recheck provider-tag CURRENT differs from receipt: %w", ErrPublicationAdmissionConflict)
		}
		digest, err := matchingRecheckProviderTagContractDigest(input)
		if err != nil {
			return witness, err
		}
		if witness.ProviderTagContractDigest != digest {
			return witness, fmt.Errorf("matching recheck provider-tag projection differs from receipt: %w", ErrPublicationAdmissionConflict)
		}
	}
	return witness, nil
}

// validateMatchingRecheckProviderTagAuthority checks the receipt using only
// observation reads; callers still take their existing delivery, namespace,
// CURRENT and file guards. An absent receipt is ordinary only for an unmarked
// attempt, and an unbound receipt never grants the alternate authority.
func validateMatchingRecheckProviderTagAuthority(
	ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, release uuid.UUID,
	admitted, effective PublicationInputs, current *TrackPublication, checkLocalProtection bool,
) (bool, error) {
	var member publicationMatchingRecheckMember
	err := tx.NewRaw(`SELECT * FROM matching_local_recheck_publication WHERE operation_id=?`,
		attempt.OperationID).Scan(ctx, &member)
	if errors.Is(err, sql.ErrNoRows) && matchingRecheckProviderTagMarker(admitted) == nil &&
		matchingRecheckProviderTagMarker(effective) == nil {
		return false, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true, fmt.Errorf("matching recheck provider-tag receipt is missing: %w", ErrPublicationAdmissionConflict)
	}
	if err != nil {
		return true, fmt.Errorf("read matching recheck provider-tag receipt: %w", err)
	}
	witness, err := matchingRecheckProviderTagWitness(attempt, &member, admitted, effective)
	if err != nil {
		return true, err
	}
	var live bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_local_recheck recheck
		JOIN publication_namespace_claim c ON c.id=?
		JOIN publication_namespace_reservation previous ON previous.namespace_claim_id=c.id
		JOIN publication_namespace_reservation candidate ON candidate.namespace_claim_id=c.id
		WHERE recheck.id=? AND recheck.state='publishing'
		  AND c.epoch=? AND c.node_kind='file' AND c.owner_position_id=? AND c.relative_path=?
		  AND previous.position_id=? AND previous.generation=?
		  AND candidate.position_id=? AND candidate.generation=?)`,
		witness.NamespaceClaimID, member.RecheckID, witness.OutputEpoch, witness.PositionID, witness.RelativePath,
		witness.PositionID, witness.Generation, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &live); err != nil {
		return true, fmt.Errorf("read matching recheck provider-tag predecessor claim: %w", err)
	}
	if !live {
		return true, fmt.Errorf("matching recheck provider-tag predecessor claim is no longer live: %w", ErrPublicationAdmissionConflict)
	}
	if current == nil {
		current = new(TrackPublication)
		err := tx.NewSelect().Model(current).Where("position_id=?", attempt.PositionID).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return true, ErrPublicationAdmissionConflict
		}
		if err != nil {
			return true, fmt.Errorf("read matching recheck provider-tag CURRENT: %w", err)
		}
	}
	if !providerTagCurrent(*current, effective, attempt.Epoch) {
		return true, fmt.Errorf("matching recheck provider-tag CURRENT changed: %w", ErrPublicationAdmissionConflict)
	}
	if !checkLocalProtection {
		return true, nil
	}
	return true, validateMatchingRecheckProviderTagProtection(ctx, tx, release, attempt.PositionID, witness)
}

func validateMatchingRecheckProviderTagProtection(
	ctx context.Context, tx bun.Tx, release, position uuid.UUID, witness matchingRecheckPublicationPredecessorWitness,
) error {
	protection, err := readMatchingRecheckProtection(ctx, tx, release, position)
	if err != nil {
		return fmt.Errorf("validate matching recheck provider-tag protection: %w", err)
	}
	if protection != witness.LocalProtectionDigest {
		return fmt.Errorf("matching recheck provider-tag local protection changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}

// At permit issuance, recheck local protection under the existing publication
// locks. Settlement of already-recorded native work instead proves the frozen
// projection and uses the caller's exact file/permit and predecessor checks.
func validateMatchingRecheckProviderTagSettlement(
	ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, member *publicationMatchingRecheckMember,
	effective PublicationInputs, checkLocalProtection bool,
) error {
	if attempt.IntentKind != "rewrite" {
		return nil
	}
	admitted, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return fmt.Errorf("read admitted matching recheck provider-tag contract: %w", err)
	}
	if matchingRecheckProviderTagMarker(admitted) == nil && matchingRecheckProviderTagMarker(effective) == nil {
		return nil
	}
	witness, err := matchingRecheckProviderTagWitness(attempt, member, admitted, effective)
	if err != nil || !checkLocalProtection {
		return err
	}
	var releaseID uuid.UUID
	if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, attempt.PositionID).Scan(ctx, &releaseID); err != nil {
		return fmt.Errorf("read matching recheck provider-tag release: %w", err)
	}
	return validateMatchingRecheckProviderTagProtection(ctx, tx, releaseID, attempt.PositionID, witness)
}
