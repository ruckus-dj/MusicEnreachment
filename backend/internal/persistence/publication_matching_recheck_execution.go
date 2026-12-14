package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// InstallMatchingRecheckSamePath is the legacy exact-receipt path. It takes
// the short native mutation and read-back callback under the same gates and
// transaction as settlement. The callback must not read the repository or
// current settings.
func (repository *SetupManagerRepository) InstallMatchingRecheckSamePath(
	ctx context.Context, guard PublicationDeliveryGuard, relativePath string,
	install func() (PublicationResult, error),
) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	if install == nil || !frozenPublicationRelativePath(relativePath) {
		return ErrPublicationAdmissionConflict
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockPublicationSourceCleanupPolicy(ctx, tx, true); err != nil {
			return err
		}
		if err := lockMatchingRecheckOperationRetirement(ctx, tx, guard.OperationID, guard.Epoch); err != nil {
			return err
		}
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "install matching recheck publication")
		if err != nil || !live {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		if pending, err := readOrdinaryPublicationInstall(ctx, tx, guard); err != nil {
			return err
		} else if pending != nil {
			return ErrOrdinaryPublicationInstallPending
		}
		member, err := lockPublicationMatchingRecheckMemberTx(ctx, tx, attempt)
		if err != nil || member == nil {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		if !validSHA256(matchingRecheckMoveCandidateDigest(attempt, member)) {
			return ErrPublicationAdmissionConflict
		}
		if err := validateMatchingRecheckNamespaceReplacementTx(ctx, tx, attempt, member, relativePath); err != nil {
			return err
		}
		var witness matchingRecheckPublicationPredecessorWitness
		if err := decodeStrictJSON(member.PredecessorSnapshot, &witness); err != nil {
			return ErrPublicationAdmissionConflict
		}
		var release uuid.UUID
		if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, attempt.PositionID).Scan(ctx, &release); err != nil {
			return err
		}
		if err := validateMatchingRecheckMoveProtection(ctx, tx, release, attempt.PositionID, witness); err != nil {
			return err
		}
		var manifest struct {
			Version int                        `json:"version"`
			Nodes   []PublicationNamespaceNode `json:"nodes"`
		}
		if decodeStrictJSON(attempt.NamespaceManifest, &manifest) != nil || manifest.Version != 1 || validatePublicationManifest(manifest.Nodes) != nil {
			return ErrPublicationAdmissionConflict
		}
		target := ""
		for _, node := range manifest.Nodes {
			if node.NodeKind != "file" {
				continue
			}
			if target != "" || node.RelativePath != relativePath {
				return ErrPublicationAdmissionConflict
			}
			target = node.CanonicalKey
		}
		if target == "" {
			return ErrPublicationAdmissionConflict
		}
		if err := validatePublicationTargetNamespace(ctx, tx, attempt, target, relativePath); err != nil {
			return err
		}
		// Same-path matching moves install through this transaction instead of the
		// ordinary freshness path. Fence the frozen cover selection before the
		// native mutation and again immediately before settlement; the exact
		// cover row is held through commit.
		coverCurrent, err := firstAudioCoverSelectionCurrent(ctx, tx, attempt.OperationID)
		if err != nil {
			return err
		}
		if !coverCurrent {
			return ErrPublicationAdmissionConflict
		}
		result, err := install()
		if err != nil {
			return err
		}
		coverCurrent, err = firstAudioCoverSelectionCurrent(ctx, tx, attempt.OperationID)
		if err != nil {
			return err
		}
		if !coverCurrent {
			return ErrPublicationAdmissionConflict
		}
		committed, err := repository.commitPublicationResultTx(ctx, tx, guard, result, nil)
		if err != nil || !committed {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		return nil
	})
}

// MatchingRecheckPublicationMoveInput is the guarded predecessor of a
// cross-position publication. It is not sufficient namespace authority by
// itself; the installer must also prove the native target identity.
type MatchingRecheckPublicationMoveInput struct {
	SamePath               bool
	PredecessorPositionID  uuid.UUID
	Current                PublicationCurrentWitness
	CandidatePayloadSHA256 string
}

func (input MatchingRecheckPublicationMoveInput) ValidateQuality(observation PublicationStageObservation) error {
	actual, ok := publicationAudioFactsFromObservation(observation.ActualAudio)
	if !ok || publication.CompareQuality(qualityCandidateFromPersisted(actual), qualityCandidateFromPersisted(input.Current.AudioFacts)) == publication.QualityWorse {
		return fmt.Errorf("matching recheck replacement would reduce publication quality: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}

func (repository *SetupManagerRepository) ReadMatchingRecheckPublicationMoveInput(
	ctx context.Context, guard PublicationDeliveryGuard,
) (*MatchingRecheckPublicationMoveInput, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, err
	}
	var result *MatchingRecheckPublicationMoveInput
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, member, err := lockMatchingRecheckMoveDelivery(ctx, tx, guard, "read matching move publication")
		if err != nil {
			return err
		}
		input, err := DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil {
			return err
		}
		if input.Audio != nil && input.Audio.MatchingRecheckID != nil &&
			(member == nil || !matchingRecheckMoveContract(attempt, input, member)) {
			return ErrPublicationAdmissionConflict
		}
		if member == nil {
			return nil
		}
		if member.PredecessorPositionID == nil {
			return ErrPublicationAdmissionConflict
		}
		if *member.PredecessorPositionID == member.PositionID {
			return nil
		}
		witness, err := lockMatchingRecheckMoveClaims(ctx, tx, attempt, member, "")
		if err != nil {
			return err
		}
		result = &MatchingRecheckPublicationMoveInput{SamePath: member.SamePath, PredecessorPositionID: *member.PredecessorPositionID, Current: witness.Current}
		if member.CandidatePayloadSHA256 != nil {
			result.CandidatePayloadSHA256 = *member.CandidatePayloadSHA256
		}
		return nil
	})
	return result, err
}

// RecordMatchingRecheckMoveCandidate fences inspection-only recovery to the
// exact prepared bytes of a cross-position install. An occupied destination
// rejected before RenameNoReplace must never be adopted on a later delivery.
// An empty digest clears the proof after an explicit no-replace collision.
func (repository *SetupManagerRepository) RecordMatchingRecheckMoveCandidate(
	ctx context.Context, guard PublicationDeliveryGuard, relativePath, digest string,
) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	if !frozenPublicationRelativePath(relativePath) || (digest != "" && !validSHA256(digest)) {
		return ErrPublicationAdmissionConflict
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, member, err := lockMatchingRecheckMoveDelivery(ctx, tx, guard, "record matching move candidate")
		if err != nil {
			return err
		}
		if member == nil || member.PredecessorPositionID == nil || *member.PredecessorPositionID == member.PositionID {
			return ErrPublicationAdmissionConflict
		}
		if _, err := lockMatchingRecheckMoveClaims(ctx, tx, attempt, member, relativePath); err != nil {
			return err
		}
		result, err := tx.NewRaw(`UPDATE matching_local_recheck_publication SET candidate_payload_sha256=NULLIF(?,'')
			WHERE operation_id=? AND committed_at IS NULL AND `+publicationMemberWithoutInstall, digest, member.OperationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("record matching move candidate: %w", err)
		}
		if err := requireRowsAffected(result, 1, "record matching move candidate"); err != nil {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		return nil
	})
}

// The initial member only selects the endpoints; it grants no authority.
// Match retirement's epoch -> sorted positions order before taking delivery
// or receipt rows. Reading and recording candidate evidence do not retire a
// source, so they don't need retirement's source and catalog locks.
func lockMatchingRecheckMoveDelivery(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, action string) (*TrackPublicationAttempt, *publicationMatchingRecheckMember, error) {
	expected, err := readMatchingRecheckNamespaceMember(ctx, tx, guard.OperationID)
	if err != nil {
		return nil, nil, err
	}
	if expected != nil && expected.PredecessorPositionID != nil && *expected.PredecessorPositionID != expected.PositionID {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return nil, nil, err
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`).Scan(ctx, &epoch); err != nil {
			return nil, nil, err
		}
		if epoch != guard.Epoch || expected.OutputEpoch != epoch || expected.PositionID != guard.ExpectedPositionID ||
			expected.CandidateGeneration != guard.CandidateGeneration || expected.CommittedAt != nil {
			return nil, nil, ErrPublicationAdmissionConflict
		}
		var endpoints []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id IN (?,?) ORDER BY id FOR UPDATE NOWAIT`,
			*expected.PredecessorPositionID, expected.PositionID).Scan(ctx, &endpoints); err != nil {
			return nil, nil, fmt.Errorf("%s: lock matching move endpoints: %w", action, matchingRetirementConflict(err))
		}
		if len(endpoints) != 2 {
			return nil, nil, ErrPublicationAdmissionConflict
		}
	}
	attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, action)
	if err != nil || !live {
		return nil, nil, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	member, err := lockPublicationMatchingRecheckMemberTx(ctx, tx, attempt)
	if err != nil {
		return nil, nil, err
	}
	baseline := member
	if member != nil {
		copy := *member
		copy.CandidatePayloadSHA256 = nil // The initial selector did not read this mutable proof.
		baseline = &copy
	}
	if !reflect.DeepEqual(expected, baseline) {
		return nil, nil, fmt.Errorf("%s: matching move receipt changed: %w", action, ErrPublicationAdmissionConflict)
	}
	return attempt, member, nil
}

func lockMatchingRecheckMoveClaims(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, member *publicationMatchingRecheckMember, relativePath string) (matchingRecheckPublicationPredecessorWitness, error) {
	if member.CommittedAt != nil || member.PositionID != attempt.PositionID ||
		member.OutputEpoch != attempt.Epoch || member.CandidateGeneration != attempt.CandidateGeneration ||
		attempt.ExpectedGeneration != nil || attempt.IntentKind != "audio" {
		return matchingRecheckPublicationPredecessorWitness{}, ErrPublicationAdmissionConflict
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err != nil || relativePath != "" && target.RelativePath != relativePath {
		return matchingRecheckPublicationPredecessorWitness{}, ErrPublicationAdmissionConflict
	}
	_, witness, err := lockMatchingRecheckMovedCurrentTx(ctx, tx, member)
	if err != nil {
		return witness, err
	}
	if (target.RelativePath == witness.RelativePath) != member.SamePath {
		return witness, ErrPublicationAdmissionConflict
	}
	owner := attempt.PositionID
	if member.SamePath {
		owner = witness.PositionID
	}
	var claim uuid.UUID
	digest := sha256.Sum256([]byte(target.CanonicalKey))
	err = tx.NewRaw(`SELECT c.id FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.epoch=? AND c.key_digest=? AND c.canonical_key=? AND c.relative_path=?
			AND c.node_kind='file' AND c.owner_position_id=? AND r.position_id=? AND r.generation=?
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
			AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids))
		FOR UPDATE OF c,r NOWAIT`, attempt.Epoch, digest[:],
		target.CanonicalKey, target.RelativePath, owner, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &claim)
	if errors.Is(err, sql.ErrNoRows) || err == nil && member.SamePath && claim != witness.NamespaceClaimID {
		return witness, ErrPublicationAdmissionConflict
	}
	if err != nil {
		return witness, fmt.Errorf("lock matching move destination claim: %w", matchingRetirementConflict(err))
	}
	return witness, nil
}
