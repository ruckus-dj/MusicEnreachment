package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationResult is the read-back of the artifact that was actually
// installed. It is evidence for the current projection, not a journal entry.
type PublicationResult struct {
	Observation                   PublicationStageObservation
	InstalledOwnership            PublicationCurrentOwnership
	PreservedAudioSHA256          string
	InitialLyrics                 *PublicationInitialLyricsProjection
	CoverEmbedding                *PublicationCoverEmbeddingProjection
	SourceRepublishOptionalResult *PublicationSourceRepublishOptionalResult
	ObsoleteOutputCleanup         *ObsoletePublicationOutputCleanupAdmission
	ObsoleteOutputAbsent          *PublicationObsoleteOutputAbsent
	// PreparedCandidateRecovery allows read-only settlement of an
	// already-moved receipt. The callback verifies the reserved file version.
	PreparedCandidateRecovery bool `json:"-"`
	// RecordedNativeRecovery identifies read-only settlement of an exact
	// previously recorded ordinary candidate, not permission to rename.
	RecordedNativeRecovery bool `json:"-"`
}

// audioUpgradeObservationEligible checks only the frozen witness and candidate
// projection. The caller must independently verify the live CURRENT witness.
func audioUpgradeObservationEligible(input PublicationInputs, observation PublicationStageObservation) bool {
	if !validAudioUpgradeExecution(input) {
		return false
	}
	var metadata PublicationCommitMetadata
	if strictMetadata(observation.ActualMetadata, &metadata) != nil ||
		!sameJSONValue(mustPublicationJSON(metadata.Tags), mustPublicationJSON(input.DesiredTags)) {
		return false
	}
	assets, err := DecodePublicationAssetOutcomes(observation.ActualAssets)
	if err != nil || !sameJSONValue(mustPublicationJSON(assets), mustPublicationJSON(input.AudioUpgrade.Current.Assets)) {
		return false
	}
	actualFacts, ok := publicationAudioFactsFromObservation(observation.ActualAudio)
	return ok && automaticAudioUpgradeQualityBetter(actualFacts, input.AudioUpgrade.Current.AudioFacts)
}

// PublicationObsoleteOutputAbsent is transient proof that a source-republish
// replaced CURRENT at a different path where its old output is definitely absent.
type PublicationObsoleteOutputAbsent struct {
	Epoch            uuid.UUID
	PositionID       uuid.UUID
	Generation       uuid.UUID
	NamespaceClaimID uuid.UUID
	RelativePath     string
}

// CommitPublicationResult installs the actual output projection and consumes
// the live publication delivery in one database transaction. It performs no I/O.
func (repository *SetupManagerRepository) CommitPublicationResult(ctx context.Context, guard PublicationDeliveryGuard, result PublicationResult) (bool, error) {
	var committed bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		committed, err = repository.commitPublicationResultTx(ctx, tx, guard, result, nil)
		return err
	})
	return committed && err == nil, err
}

type ordinaryPublicationInstall struct {
	input                           PublicationInputs
	replaceInspectedSourceRepublish bool
	begin                           bool
	finishToken                     uuid.UUID
	record                          *ordinaryPublicationInstallRecord
}

func (repository *SetupManagerRepository) commitPublicationResultTx(
	ctx context.Context,
	tx bun.Tx,
	guard PublicationDeliveryGuard,
	result PublicationResult,
	prepared *preparedPublicationInstall,
) (bool, error) {
	return repository.settlePublicationResultTx(ctx, tx, guard, result, prepared, nil)
}

func (repository *SetupManagerRepository) settlePublicationResultTx(
	ctx context.Context,
	tx bun.Tx,
	guard PublicationDeliveryGuard,
	result PublicationResult,
	prepared *preparedPublicationInstall,
	ordinary *ordinaryPublicationInstall,
) (bool, error) {
	orderedOrdinaryInstall := ordinary != nil && ordinary.finishToken != uuid.Nil
	newOrdinaryInstall := ordinary != nil && !orderedOrdinaryInstall
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	if !orderedOrdinaryInstall && (!validPublicationStageObservation(result.Observation) || !validInstalledPublicationOwnership(result.InstalledOwnership)) {
		return false, errors.New("commit publication result: invalid installed projection")
	}
	if result.PreservedAudioSHA256 != "" && !validSHA256(result.PreservedAudioSHA256) {
		return false, errors.New("commit publication result: invalid preserved audio proof")
	}
	if result.PreparedCandidateRecovery && prepared == nil {
		return false, errors.New("commit publication result: prepared recovery requires guarded installation")
	}
	committed := false
	err := func() error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "commit publication result", true)
		if err != nil || delivery == nil {
			return err
		}
		attempt, claim := &delivery.Attempt, delivery.Claim
		var matchingMove bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_local_recheck_publication
			WHERE operation_id=? AND predecessor_position_id<>position_id)`, guard.OperationID).Scan(ctx, &matchingMove); err != nil {
			return fmt.Errorf("commit publication result: identify matching move: %w", err)
		}
		// Once the exact prepared file version has already been renamed, provider
		// changes cannot undo that filesystem mutation. The callback must
		// recheck the prepared version without performing a new rename.
		if !orderedOrdinaryInstall && !result.PreparedCandidateRecovery && !result.RecordedNativeRecovery {
			if err := readProviderTagDeliveryAuthority(ctx, tx, guard); err != nil {
				return err
			}
		}
		record, err := readOrdinaryPublicationInstall(ctx, tx, guard)
		if err != nil {
			return err
		}
		if orderedOrdinaryInstall {
			if record == nil || record.Receipt.Token != ordinary.finishToken {
				return ErrOrdinaryPublicationInstallPending
			}
			ordinary.record = record
			ordinary.replaceInspectedSourceRepublish = record.Receipt.ReplaceInspectedSourceRepublish
			result = record.Receipt.Result
		} else if record != nil {
			return ErrOrdinaryPublicationInstallPending
		}
		if claim.State != "executing" || attempt.Phase != "preparing" && attempt.Phase != "staged" && attempt.Phase != "validated" && attempt.Phase != "exposing" {
			if claim.State == "executing" {
				input, decodeErr := DecodePublicationInputs(attempt.FrozenInputs)
				if decodeErr == nil && input.Version == PublicationSourceRepublishInputsVersion {
					return errors.New("commit publication result: source-republish attempt is not in a committable phase")
				}
			}
			return nil
		}
		input, err := publicationExecutionInputs(attempt)
		if attempt.CurrentFirstScope != nil && (attempt.PreparedCandidate == nil || prepared == nil) {
			return errors.New("current first publication requires guarded prepared installation")
		}
		v4Inputs := err == nil && input.Version == PublicationSourceRepublishInputsVersion
		providerTags := err == nil && validProviderTagRewrite(input)
		providerRefresh := providerTags && input.ProviderTags.Refresh != nil
		if result.PreparedCandidateRecovery && attempt.PreparedCandidate == nil {
			return errors.New("commit publication result: prepared recovery requires a prepared candidate")
		}
		if providerTags && input.ProviderTags.Refresh != nil && (attempt.PreparedCandidate == nil || prepared == nil) {
			return errors.New("commit publication result: provider refresh requires guarded prepared installation")
		}
		if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget && !v4Inputs {
			return errors.New("commit publication result: interruption recovery requires v4 frozen inputs")
		}
		if err != nil {
			return nil
		}
		var permitInputs string
		if input.ProviderTags != nil || input.SourceRepublish != nil {
			frozen, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil || frozen.metadataSource() != input.metadataSource() {
				return ErrPublicationAdmissionConflict
			}
		}
		var holds publicationResultHolds
		if newOrdinaryInstall || prepared != nil && prepared.begin && !prepared.recovering {
			permitInputs, err = readInstallInputs(ctx, tx, attempt, input)
			if err != nil {
				return err
			}
		} else if prepared == nil || !prepared.begin {
			if err := holds.observe(ctx, tx, guard); err != nil {
				return err
			}
		}
		if result.RecordedNativeRecovery && (attempt.ExecutionStart == nil || attempt.ExecutionStart.NativeResult == nil ||
			attempt.PreparedCandidate != nil || !samePublicationPreparedResult(*attempt.ExecutionStart.NativeResult, result)) {
			return ErrPublicationAdmissionConflict
		}
		// Live source authority fences a new rename. Recovery settles only
		// the result verified against the already-installed file.
		if input.Audio != nil && newOrdinaryInstall {
			if err := checkApprovedPublicationSourceAssociation(ctx, tx, attempt.PositionID, *input.Audio); err != nil {
				return err
			}
		}
		if ordinary != nil && (attempt.PreparedCandidate != nil ||
			newOrdinaryInstall && !sameJSONValue(mustPublicationJSON(input), mustPublicationJSON(ordinary.input))) {
			return nil
		}
		if v4Inputs && !validSourceRepublishPreparation(input) {
			return errors.New("commit publication result: source-republish contract is not eligible for typed result settlement")
		}
		sourceRepublish := v4Inputs && validSourceRepublishPreparation(input)
		if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget && !sourceRepublish {
			return errors.New("commit publication result: interruption recovery requires a valid source-republish contract")
		}
		if sourceRepublish && input.IntentKind != attempt.IntentKind {
			return errors.New("commit publication result: source-republish intent differs from attempt")
		}
		if (!input.SupportsExecution() && !validManualLyricsRewrite(input) && !validAudioUpgradeExecution(input) && !providerTags && !sourceRepublish) || input.IntentKind != attempt.IntentKind {
			return nil
		}
		if attempt.PreparedCandidate != nil || prepared != nil {
			if attempt.PreparedCandidate == nil {
				return errors.New("commit publication result: guarded installation requires a prepared candidate")
			}
			if prepared == nil {
				return errors.New("commit publication result: prepared candidate cannot be settled without guarded installation")
			}
			if err := validatePublicationPreparedCandidateForCommit(attempt.PreparedCandidate, attempt, input, result); err != nil {
				return fmt.Errorf("commit publication result: %w", err)
			}
			if err := prepared.read(ctx, tx, guard, attempt, result); err != nil {
				return err
			}
			if prepared.begin && !result.PreparedCandidateRecovery && attempt.ExecutionStart != nil && input.AudioUpgrade != nil {
				var format string
				if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_format'`).Scan(ctx, &format); err != nil {
					return err
				}
				if format != string(input.Format) {
					return nil
				}
			}
			current, err := checkPreparedPublicationCandidateCurrentTx(ctx, tx, attempt, guard, input, result.PreparedCandidateRecovery, prepared.ordered)
			if err != nil {
				return err
			}
			if !current {
				return nil
			}
			// The guarded candidate check above validates ExecutionStart without
			// locking. Take the album before any dependent permit writes.
			if prepared.begin && !prepared.recovering && providerRefresh && !input.ProviderTags.localReview() &&
				input.ProviderTags.Refresh.MetadataRequestID != uuid.Nil {
				var album uuid.UUID
				if err := tx.NewRaw(`SELECT id FROM local_release WHERE id=? FOR SHARE`, attempt.ExecutionStart.ReleaseID).Scan(ctx, &album); err != nil {
					return fmt.Errorf("lock metadata source album: %w", err)
				}
			}
		}
		member, err := lockPublicationMatchingRecheckMemberTx(ctx, tx, attempt)
		if err != nil {
			return err
		}
		if attempt.IntentKind == "audio" && attempt.ExpectedGeneration == nil {
			frozen, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil {
				return err
			}
			if frozen.MetadataSource != input.MetadataSource {
				return ErrPublicationAdmissionConflict
			}
			if frozen.Audio != nil && frozen.Audio.MatchingRecheckID != nil &&
				(!matchingMove || member == nil || !matchingRecheckMoveContract(attempt, frozen, member) ||
					!matchingRecheckMoveContract(attempt, input, member)) {
				return ErrPublicationAdmissionConflict
			}
		}
		if err := validateMatchingRecheckProviderTagSettlement(ctx, tx, attempt, member, input, newOrdinaryInstall); err != nil {
			return err
		}
		if newOrdinaryInstall {
			if err := recordOrdinaryInstallCandidates(ctx, tx, attempt, member, result, delivery); err != nil {
				return err
			}
		}
		if ordinary != nil && attempt.ExecutionStart != nil && (attempt.ExecutionStart.NativeResult == nil ||
			!samePublicationPreparedResult(*attempt.ExecutionStart.NativeResult, result)) {
			return ErrPublicationAdmissionConflict
		}
		if member != nil && !matchingMove {
			if err := member.validateSettlement(ctx, tx, attempt, input); err != nil {
				return err
			}
		}
		if sourceRepublish && (result.PreservedAudioSHA256 != "" || result.InitialLyrics != nil || result.CoverEmbedding != nil) {
			return errors.New("commit publication result: source-republish projections must be derived from frozen inputs and actual output")
		}
		if input.AudioUpgrade != nil {
			if result.InitialLyrics != nil || result.CoverEmbedding != nil {
				return errors.New("commit publication result: audio upgrade must retain current cover and lyrics evidence")
			}
			if !orderedOrdinaryInstall && !result.PreparedCandidateRecovery && !result.RecordedNativeRecovery {
				if err := validateReceiptPublicationDeliverySource(ctx, tx, guard, input); err != nil {
					return err
				}
			}
		}
		if sourceRepublish && result.SourceRepublishOptionalResult == nil {
			return errors.New("commit publication result: source-republish optional result receipt is required")
		}
		if !sourceRepublish && result.SourceRepublishOptionalResult != nil {
			return errors.New("commit publication result: source-republish optional result receipt is only valid for v4 inputs")
		}
		if providerTags {
			if result.PreservedAudioSHA256 != input.ProviderTags.AudioPayloadSHA256 || result.InitialLyrics != nil || result.CoverEmbedding != nil {
				return nil
			}
		} else if input.AutomaticLyricsRetry != nil {
			if ordinary == nil || attempt.ExecutionStart == nil || !validSHA256(result.PreservedAudioSHA256) ||
				result.CoverEmbedding != nil || result.InitialLyrics == nil || result.InitialLyrics.LookupKey == "" ||
				result.InitialLyrics.AuthorityMetadataRevision != input.AutomaticLyricsRetry.ExpectedMetadataRevision {
				return ErrPublicationAdmissionConflict
			}
		} else if result.PreservedAudioSHA256 != "" {
			return nil
		}
		observation := result.Observation.Clone()
		if sourceRepublish && input.SourceRepublish.OutputRoot != "" &&
			(attempt.SourceRepublishStart == nil ||
				!sameJSONValue(mustPublicationJSON(result.InstalledOwnership.Identity), mustPublicationJSON(attempt.SourceRepublishStart.Candidate))) {
			return errors.New("commit publication result: source-republish candidate does not match installation evidence")
		}
		target, targetErr := publicationResultFileNode(attempt.NamespaceManifest, observation.RelativePath)
		if observation.QualityPolicyVersion != input.QualityPolicyVersion || targetErr != nil {
			if sourceRepublish {
				return errors.New("commit publication result: source-republish observation does not match its frozen policy or namespace")
			}
			return nil
		}
		if ordinary != nil {
			identity := result.InstalledOwnership.Identity
			if !sameOptionalInt64(observation.Ownership.ExpectedSize, identity.SizeBytes) ||
				!sameOptionalInt64(observation.Ownership.ExpectedMTime, identity.MTime) ||
				observation.PayloadSHA256 != identity.SHA256 {
				return ErrPublicationAdmissionConflict
			}
			if err := checkPublicationRewriteNamespace(ctx, tx, attempt, observation.RelativePath); err != nil {
				return fmt.Errorf("commit ordinary publication: validate target namespace: %w", err)
			}
			var abandoned bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_root_abandonment a
				JOIN publication_namespace_claim c ON c.id=ANY(a.namespace_claim_ids)
				WHERE c.epoch=? AND c.relative_path=? AND NOT EXISTS (
					SELECT 1 FROM track_publication p JOIN publication_namespace_reservation r
					ON r.position_id=p.position_id AND r.generation=p.generation
					WHERE p.position_id=a.position_id AND p.epoch=a.epoch
					AND r.namespace_claim_id=c.id))`, attempt.Epoch, observation.RelativePath).Scan(ctx, &abandoned); err != nil {
				return err
			}
			if abandoned {
				return ErrPublicationAdmissionConflict
			}
			if newOrdinaryInstall && input.Audio != nil {
				var hold PublicationSourceHold
				if err := tx.NewSelect().Model(&hold).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil {
					return fmt.Errorf("commit ordinary publication: read source hold: %w", err)
				}
				if hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
					hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(hold, *input.Audio) {
					return ErrPublicationAdmissionConflict
				}
				live, err := checkPreparedPublicationSourceTx(ctx, tx, guard, input, hold, false)
				if err != nil || !live {
					return errors.Join(err, ErrPublicationAdmissionConflict)
				}
			}
			if newOrdinaryInstall && attempt.ManualRewriteStart != nil {
				fresh, live, err := currentManualRewriteInputs(ctx, tx, attempt, input)
				if err != nil || !live || !sameJSONValue(mustPublicationJSON(fresh), mustPublicationJSON(input)) {
					return errors.Join(err, ErrPublicationAdmissionConflict)
				}
			}
			if sourceRepublish {
				if _, err := checkSourceRepublishAttemptNamespace(ctx, tx, attempt, input); err != nil {
					return err
				}
				if newOrdinaryInstall && attempt.SourceRepublishStart != nil {
					current, err := loadCurrentSourceRepublishPlan(ctx, tx, attempt, guard)
					if err != nil || !sameCurrentSourceRepublishPlan(attempt.SourceRepublishStart, current) {
						return errors.Join(err, ErrPublicationAdmissionConflict)
					}
				}
			}
			if ordinary.replaceInspectedSourceRepublish {
				if !sourceRepublish || attempt.ResumeMode != PublicationResumeModeInspectSourceRepublishTarget {
					return ErrPublicationAdmissionConflict
				}
				// Both permit transactions validate the newly prepared result
				// without persisting a change to the original recovery mode.
				fresh := *attempt
				fresh.ResumeMode = PublicationResumeModePrepare
				attempt = &fresh
			} else if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget {
				return ErrPublicationAdmissionConflict
			}
		}
		var movedPrevious, matchingPredecessor *TrackPublication
		var retireMovedAssociation bool
		if matchingMove {
			if member == nil {
				return ErrPublicationAdmissionConflict
			}
			predecessor, witness, err := lockMatchingRecheckMovedCurrentTx(ctx, tx, member)
			if err != nil {
				return err
			}
			if err := validateMatchingRecheckMovedResult(attempt, input, member, predecessor, witness, observation); err != nil {
				return err
			}
			if newOrdinaryInstall {
				if err := validateFreshMatchingRecheckMove(ctx, tx, attempt, input, member, witness); err != nil {
					return err
				}
			}
			matchingPredecessor = &predecessor
			if member.SamePath {
				if ordinary != nil {
					if err := checkMatchingReplacementScope(ctx, tx, attempt, member, observation.RelativePath, orderedOrdinaryInstall); err != nil {
						return err
					}
				}
				retire, err := matchingRecheckPredecessorCanRetireTx(ctx, tx, member, predecessor)
				if err != nil {
					return err
				}
				if !retire && !orderedOrdinaryInstall {
					return ErrPublicationAdmissionConflict
				}
				// The permit proves the file moved, not that an association
				// subsequently protected by a user may still be removed.
				retireMovedAssociation = retire
				movedPrevious = &predecessor
			}
		}
		var previous *TrackPublication
		if attempt.ExpectedGeneration != nil {
			var current TrackPublication
			if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					if sourceRepublish {
						return errors.New("commit publication result: source-republish CURRENT is missing")
					}
					return nil
				}
				return fmt.Errorf("commit publication result: read current publication: %w", err)
			}
			if current.Generation != *attempt.ExpectedGeneration {
				if sourceRepublish {
					return fmt.Errorf("commit publication result: source-republish CURRENT generation changed: %w", ErrPublicationAdmissionConflict)
				}
				return nil
			}
			if ordinary != nil && input.Rewrite != nil && !publicationRewriteMatchesCurrent(current, attempt.Epoch, *input.Rewrite) {
				return nil
			}
			if sourceRepublish {
				var authority PositionSourceAuthority
				if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
					return fmt.Errorf("commit publication result: read source-republish authority: %w", err)
				}
				if !sourceRepublishCurrent(current, authority, input, attempt.Epoch) {
					return fmt.Errorf("commit publication result: source-republish CURRENT or baseline authority changed: %w", ErrPublicationAdmissionConflict)
				}
				if !orderedOrdinaryInstall && attempt.SourceRepublishStart != nil && !isCurrentSourceRepublishRecovery(attempt) {
					live, err := readCurrentSourceRepublishAssociation(ctx, tx, attempt, input)
					if err != nil || !live {
						return errors.Join(err, ErrPublicationAdmissionConflict)
					}
				}
			}
			if validAudioUpgradeExecution(input) {
				var authority PositionSourceAuthority
				if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return nil
					}
					return fmt.Errorf("commit publication result: read current source authority: %w", err)
				}
				if !audioUpgradeCurrent(current, authority, input, attempt.Epoch) {
					return nil
				}
			}
			if start := attempt.ManualRewriteStart; start != nil &&
				!sameJSONValue(mustPublicationJSON(result.InstalledOwnership.Identity), mustPublicationJSON(start.Candidate)) {
				return nil
			}
			if !orderedOrdinaryInstall && input.ManualLyrics != nil && !manualLyricsResultCurrent(ctx, tx, attempt.PositionID, *input.ManualLyrics, current) {
				return nil
			}
			if providerTags && !providerTagResultCurrent(current, observation, input, attempt.PreparedLyrics) {
				return nil
			}
			previous = &current
		} else {
			if sourceRepublish {
				return errors.New("commit publication result: source-republish requires an existing CURRENT generation")
			}
			var existing uuid.UUID
			err := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, attempt.PositionID).Scan(ctx, &existing)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("commit publication result: check current publication: %w", err)
			}
		}
		predecessor := previous
		if matchingPredecessor != nil {
			predecessor = matchingPredecessor
		}
		endpoint := publicationInstallEndpoint{PositionID: attempt.PositionID, CanonicalKey: target.CanonicalKey, RelativePath: target.RelativePath}
		endpoints := []publicationInstallEndpoint{endpoint}
		var scope publicationInstallScope
		var ownPermit uuid.UUID
		if ordinary != nil || prepared != nil {
			var root string
			if ordinary != nil {
				root = ordinary.record.Receipt.OutputRoot
			} else {
				root = attempt.PreparedCandidate.OutputPath
			}
			scope, err = loadPublicationInstallScope(ctx, tx, attempt, endpoint, input, predecessor, root)
			if err != nil {
				return err
			}
			if scope.Predecessor != nil {
				endpoints = append(endpoints, scope.Predecessor.publicationInstallEndpoint)
			}
			if orderedOrdinaryInstall || prepared != nil && prepared.existing {
				ownPermit = attempt.OperationID
			}
		} else if predecessor != nil {
			old := publicationInstallPredecessor{
				publicationInstallEndpoint: publicationInstallEndpoint{
					PositionID: predecessor.PositionID, RelativePath: predecessor.RelativePath,
				},
			}
			if err := readPublicationInstallPredecessorClaim(ctx, tx, predecessor, &old); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			endpoints = append(endpoints, old.publicationInstallEndpoint)
		}
		if err := readPublicationInstallEndpointConflictsTx(ctx, tx, attempt.Epoch, ownPermit, endpoints...); err != nil {
			return err
		}
		if ordinary != nil {
			if !ordinary.record.matchesPredecessor(scope) {
				return ErrPublicationAdmissionConflict
			}
			if orderedOrdinaryInstall && !sameJSONValue(mustPublicationJSON(ordinary.record.Scope), mustPublicationJSON(scope)) {
				return ErrOrdinaryPublicationInstallPending
			}
		}
		if prepared != nil {
			if err := prepared.checkScope(ctx, tx, attempt.OperationID, scope); err != nil {
				return err
			}
		}
		if scope.Predecessor != nil {
			if absent := result.ObsoleteOutputAbsent; absent != nil && absent.NamespaceClaimID != scope.Predecessor.ClaimID {
				return ErrPublicationAdmissionConflict
			}
			if cleanup := result.ObsoleteOutputCleanup; cleanup != nil &&
				(cleanup.NamespaceClaimID != scope.Predecessor.ClaimID ||
					cleanup.NativePath != filepath.Join(scope.Root, filepath.FromSlash(scope.Predecessor.RelativePath))) {
				return ErrPublicationAdmissionConflict
			}
		}
		pathChanged := previous != nil && previous.RelativePath != observation.RelativePath
		if result.ObsoleteOutputAbsent != nil {
			if result.ObsoleteOutputCleanup != nil || !validAbsentObsoleteOutputProof(result.ObsoleteOutputAbsent, sourceRepublish, previous, attempt, observation.RelativePath) {
				return errors.New("commit publication result: invalid obsolete output absence proof")
			}
		} else if err := validateObsoletePublicationOutputCleanup(result.ObsoleteOutputCleanup, previous, attempt, observation.RelativePath); err != nil {
			return err
		}
		if pathChanged && result.ObsoleteOutputCleanup == nil && result.ObsoleteOutputAbsent == nil {
			return errors.New("commit publication result: superseded output cleanup or absence proof is required")
		}
		if (prepared != nil || ordinary != nil) && (input.AudioUpgrade != nil || providerTags && input.ProviderTags.Refresh != nil) && pathChanged {
			if result.ObsoleteOutputCleanup == nil {
				return errors.New("commit publication result: prepared rewrite requires obsolete output cleanup")
			}
			if repository.riverInserter == nil {
				return errors.New("commit publication result: River inserter is unavailable for obsolete output cleanup")
			}
			if err := checkPreparedUpgradeCleanupProofTx(ctx, tx, *result.ObsoleteOutputCleanup); err != nil {
				return fmt.Errorf("commit publication result: validate upgrade cleanup authority: %w", err)
			}
		}
		if !orderedOrdinaryInstall && input.ManualCover != nil && !manualCoverResultCurrent(ctx, tx, attempt.PositionID, *input.ManualCover) {
			return nil
		}
		orderedPreparedInstall := prepared != nil && prepared.ordered
		settlingRecordedResult := result.RecordedNativeRecovery
		if !orderedPreparedInstall && !orderedOrdinaryInstall && !settlingRecordedResult &&
			input.Audio != nil && !sourceRepublish && input.AudioUpgrade == nil && attempt.CurrentFirstScope == nil {
			// A new install must still match the selected cover.
			var receipt PublicationAttemptCoverInput
			var err error
			if start := attempt.ExecutionStart; start != nil && start.Cover != nil {
				receipt = PublicationAttemptCoverInput{ReleaseID: start.ReleaseID, State: start.Cover.State, Generation: start.Cover.Generation}
			} else {
				receipt, err = readFirstAudioCoverChoice(ctx, tx, attempt.OperationID)
			}
			if err == nil {
				current, err := checkFirstAudioCoverSelection(ctx, tx, receipt)
				if err != nil {
					return fmt.Errorf("commit publication result: validate first-audio cover selection: %w", err)
				}
				if !current {
					return fmt.Errorf("commit publication result: first-audio cover changed: %w", ErrPublicationAdmissionConflict)
				}
			} else if ordinary != nil || !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("commit publication result: read first-audio cover selection: %w", err)
			}
		}
		if newOrdinaryInstall && input.InitialLyrics != nil && !matchingMove {
			current, err := validatePublicationLyricsCurrentAuthority(ctx, tx, attempt.PositionID,
				input.InitialLyrics.ExpectedMetadataRevision, input.InitialLyrics.Desired)
			if err != nil || !current {
				return errors.Join(err, ErrPublicationAdmissionConflict)
			}
		}
		assets, err := DecodePublicationAssetOutcomes(observation.ActualAssets)
		if err != nil {
			return fmt.Errorf("commit publication result: decode current assets: %w", err)
		}
		if retry := input.AutomaticLyricsRetry; retry != nil {
			var actual PublicationCommitMetadata
			if previous == nil || observation.RelativePath != input.Rewrite.RelativePath ||
				!samePublicationCoverOutcome(retry.CurrentAssets.Cover, assets.Cover) ||
				strictMetadata(observation.ActualMetadata, &actual) != nil || actual.Version != 1 ||
				!sameJSONValue(mustPublicationJSON(TagsWithoutLyrics(actual.Tags)), mustPublicationJSON(input.DesiredTags)) ||
				!sameRewriteAudioFacts(*previous, observation) {
				return ErrPublicationAdmissionConflict
			}
		}
		var sourceLyricsProjection *PublicationInitialLyricsProjection
		var sourceCoverProjection *PublicationCoverEmbeddingProjection
		if sourceRepublish && orderedOrdinaryInstall {
			sourceLyricsProjection, sourceCoverProjection = ordinary.record.SourceLyrics, ordinary.record.SourceCover
		} else if sourceRepublish {
			sourceLyricsProjection, sourceCoverProjection, err = validateSourceRepublishResultTx(ctx, tx, attempt, input, observation, result.InstalledOwnership, *result.SourceRepublishOptionalResult)
			if err != nil {
				return fmt.Errorf("commit publication result: validate source-republish result: %w", err)
			}
		}
		if validAudioUpgradeExecution(input) {
			if previous == nil || !audioUpgradeObservationEligible(input, observation) {
				return nil
			}
		}
		if input.ManualCover != nil {
			if previous == nil || result.CoverEmbedding == nil {
				return errors.New("commit publication result: cover rewrite requires current publication and cover outcome")
			}
			var beforeMetadata, afterMetadata PublicationCommitMetadata
			if err := strictMetadata(previous.ActualMetadata, &beforeMetadata); err != nil {
				return err
			}
			if err := strictMetadata(observation.ActualMetadata, &afterMetadata); err != nil {
				return err
			}
			beforeAssets, err := DecodePublicationAssetOutcomes(previous.ActualAssets)
			if err != nil {
				return err
			}
			beforeTags, _ := json.Marshal(beforeMetadata.Tags)
			afterTags, _ := json.Marshal(afterMetadata.Tags)
			if string(beforeTags) != string(afterTags) || !samePublicationLyricsOutcome(beforeAssets.Lyrics, assets.Lyrics) {
				return errors.New("commit publication result: cover rewrite changed published metadata or lyrics")
			}
		}
		upgrade := prepared != nil && validAudioUpgradeExecution(input)
		if prepared != nil && attempt.PreparedCandidate != nil && !samePreparedResultForInput(input, attempt.PreparedCandidate.Result, result) {
			return fmt.Errorf("commit publication result: result does not match the prepared candidate receipt: %w", ErrPublicationAdmissionConflict)
		}
		publication := TrackPublication{
			PositionID: attempt.PositionID, Epoch: attempt.Epoch, Generation: attempt.CandidateGeneration,
			RelativePath: observation.RelativePath, Ownership: mustPublicationJSON(result.InstalledOwnership),
			ActualAudio: observation.ActualAudio, ActualMetadata: observation.ActualMetadata, ActualAssets: observation.ActualAssets,
			MatchingConfidence:   attempt.MatchingConfidence,
			QualityPolicyVersion: observation.QualityPolicyVersion,
		}
		publication.SourceSHA256, publication.SourceProbeResultID, err = publicationResultSource(ctx, tx, input, previous)
		if err != nil {
			return err
		}
		// Rewrites keep the original filename for matching when TITLE is absent.
		if input.Rewrite != nil {
			publication.SourceFilename = previous.SourceFilename
		} else {
			publication.SourceFilename = filepath.Base(input.Audio.RelativePath)
		}
		cover := result.CoverEmbedding
		if sourceRepublish {
			cover = sourceCoverProjection
		}
		// Ordered installs have already checked the exact frozen receipt
		// before issuing the permit. Later selections apply to a new generation.
		if cover != nil && !sourceRepublish && !orderedPreparedInstall && !orderedOrdinaryInstall {
			var receipt PublicationAttemptCoverInput
			var err error
			if attempt.CurrentFirstScope != nil {
				receipt, err = currentFirstStartCover(ctx, tx, attempt, false)
			} else if start := attempt.ExecutionStart; start != nil && start.Cover != nil {
				receipt, err = publicationStartCover(ctx, tx, attempt, start.ReleaseID, *start.Cover, false)
			} else {
				receipt, err = scanPublicationAttemptCoverInput(ctx, tx, attempt.OperationID)
			}
			if err != nil {
				return fmt.Errorf("commit publication result: read frozen cover receipt: %w", err)
			}
			if receipt.Derivative.State == "" && receipt.TransformVersion > 0 && cover.Outcome == "verified" {
				receipt.Derivative, err = readPublicationCoverDerivativeVersion(ctx, tx, receipt.SHA256, receipt.TransformVersion, false)
				if err != nil {
					return fmt.Errorf("commit publication result: read frozen cover derivative: %w", err)
				}
			}
			if !validPublicationCoverEmbeddingForReceipt(*cover, receipt, attempt, assets) {
				return errors.New("commit publication result: cover embedding does not match frozen receipt")
			}
		} else if cover != nil && (cover.Generation != attempt.CandidateGeneration || cover.Validate() != nil) {
			return errors.New("commit publication result: invalid cover projection")
		}
		if cover != nil {
			publication.CoverEmbedding = mustPublicationJSON(*cover)
		} else if !sourceRepublish && previous != nil && len(previous.CoverEmbedding) != 0 {
			projection, err := decodePublicationCoverEmbeddingProjection(previous.CoverEmbedding)
			if err != nil {
				return fmt.Errorf("commit publication result: decode current cover embedding: %w", err)
			}
			if projection.Generation != previous.Generation {
				return errors.New("commit publication result: stale cover projection")
			}
			previousAssets, err := DecodePublicationAssetOutcomes(previous.ActualAssets)
			if err != nil {
				return fmt.Errorf("commit publication result: decode previous publication assets: %w", err)
			}
			if upgrade || samePublicationCoverOutcome(previousAssets.Cover, assets.Cover) {
				projection.Generation = attempt.CandidateGeneration
				publication.CoverEmbedding = mustPublicationJSON(projection)
			}
		}
		if sourceRepublish {
			if sourceLyricsProjection != nil {
				sourceLyricsProjection.retainSourceRepublishKey(input.SourceRepublish, previous)
				if !validPublicationInitialLyricsProjection(*sourceLyricsProjection, attempt.CandidateGeneration) {
					return errors.New("commit publication result: invalid source republish lyrics summary")
				}
				publication.InitialLyrics = mustPublicationJSON(*sourceLyricsProjection)
			}
		} else if input.checkProviderLyrics() && attempt.PreparedLyrics == nil {
			return ErrPublicationAdmissionConflict
		} else if input.checkProviderLyrics() && !attempt.PreparedLyrics.KeepCurrent {
			receipt := attempt.PreparedLyrics
			projection := PublicationInitialLyricsProjection{Version: PublicationInitialLyricsVersion, Generation: attempt.CandidateGeneration,
				Source: receipt.Source, LookupKey: receipt.LookupKey, SHA256: receipt.SHA256, ResolutionWarningCode: receipt.WarningCode,
				Outcome: PublicationInitialLyricsNotRequested, AuthorityState: "absent", Authority: "automatic", AuthorityProvenance: "source_metadata"}
			if receipt.Lyrics != "" {
				projection.Outcome = PublicationOptionalLyricsExactRoundTrip
			}
			if !validPublicationInitialLyricsProjection(projection, attempt.CandidateGeneration) || assets.Lyrics.SHA256 != receipt.SHA256 {
				return ErrPublicationAdmissionConflict
			}
			publication.InitialLyrics = mustPublicationJSON(projection)
		} else if result.InitialLyrics != nil {
			projection := *result.InitialLyrics
			projection.Generation = attempt.CandidateGeneration
			if !validPublicationInitialLyricsProjection(projection, attempt.CandidateGeneration) {
				return errors.New("commit publication result: invalid lyrics summary")
			}
			if projection.LookupKey != "" {
				receipt := attempt.PreparedLyrics
				if attempt.CurrentFirstStart != nil {
					receipt = &attempt.CurrentFirstStart.Lyrics
				}
				if receipt == nil || receipt.LookupKey != projection.LookupKey || receipt.Source != projection.Source ||
					receipt.SHA256 != projection.SHA256 || receipt.WarningCode != projection.ResolutionWarningCode ||
					assets.Lyrics.SHA256 != projection.SHA256 {
					return errors.New("commit publication result: lyrics summary does not match acquisition")
				}
			}
			publication.InitialLyrics = mustPublicationJSON(projection)
		} else if previous != nil && len(previous.InitialLyrics) != 0 && input.AutomaticLyricsRetry == nil &&
			(upgrade || input.ManualLyrics == nil && (!plainTagOnlyRewrite(input) || plainRewriteLyricsUnchanged(*previous, observation, assets))) {
			var projection PublicationInitialLyricsProjection
			if err := decodeStrictJSON(previous.InitialLyrics, &projection); err != nil || !validPublicationInitialLyricsProjection(projection, previous.Generation) {
				return errors.New("commit publication result: invalid current lyrics summary")
			}
			projection.Generation = attempt.CandidateGeneration
			if input.checkProviderLyrics() && attempt.PreparedLyrics.WarningCode != "" {
				projection.retainLyricsWithWarning(attempt.PreparedLyrics.WarningCode)
			}
			publication.InitialLyrics = mustPublicationJSON(projection)
		} else if projection := guardedAbsentLyricsWarning(input, previous, attempt, assets.Lyrics); projection != nil {
			publication.InitialLyrics = mustPublicationJSON(*projection)
		}
		// Complete database validation before crossing the filesystem boundary.
		// A mismatched receipt or invalid metadata must not attempt a rename.
		if prepared != nil && prepared.begin {
			if err := prepared.admit(ctx, tx, guard, attempt, result, scope, delivery); err != nil {
				return err
			}
			if err := checkInstallInputs(ctx, tx, attempt, input, permitInputs); err != nil {
				return err
			}
			if providerRefresh && !prepared.recovering && input.ProviderTags.Refresh.MetadataRequestID != uuid.Nil {
				if err := lockMetadataGuard(ctx, tx, attempt, input); err != nil {
					return err
				}
			}
			if input.ProviderTags.localReview() && !prepared.recovering {
				if err := checkLocalReviewAuthority(ctx, tx, attempt.ExecutionStart.ReleaseID, attempt.PositionID, attempt.Epoch, input, true); err != nil {
					return err
				}
			}
			committed = true // only the permit is written in Begin
			return nil
		}
		if ordinary != nil && ordinary.begin {
			if pathChanged && result.ObsoleteOutputCleanup != nil && repository.riverInserter == nil {
				return errors.New("commit publication result: River inserter is unavailable for obsolete output cleanup")
			}
			if input.ManualLyrics != nil {
				if _, _, err := validatePublicationResultLyrics(observation, *input.ManualLyrics); err != nil {
					return err
				}
			}
			ordinary.record.SourceLyrics, ordinary.record.SourceCover = sourceLyricsProjection, sourceCoverProjection
			ordinary.record.Scope = scope
			if err := ordinary.record.admit(ctx, tx, guard, delivery); err != nil {
				return err
			}
			if err := checkInstallInputs(ctx, tx, attempt, input, permitInputs); err != nil {
				return err
			}
			committed = true
			return nil
		}
		if orderedOrdinaryInstall {
			// Remove the exact fence inside the same transaction as settlement.
			// Any failed write restores it, including on an ambiguous commit.
			if err := ordinary.record.consume(ctx, tx, guard); err != nil {
				return err
			}
		} else if prepared != nil {
			// Its CURRENT fence must also come down before the projection write.
			if err := prepared.consume(ctx, tx, guard, attempt, result, scope); err != nil {
				return err
			}
		}
		// Local projection depends on the outgoing CURRENT. Settle its scope
		// in this transaction before replacing that witness.
		if input.ProviderTags.localReview() {
			if err := settleLocalReviewTx(ctx, tx, attempt, input); err != nil {
				return fmt.Errorf("commit publication result: settle Local review: %w", err)
			}
		}
		publication.recordMetadataSource(input, previous)
		publication.ValidatedAt = time.Now().UTC()
		var searchChanges publicationSearchChanges
		if attempt.ExpectedGeneration == nil {
			if movedPrevious != nil {
				if err := searchChanges.removeMatchingRecheckPredecessorCurrentTx(ctx, tx, *movedPrevious); err != nil {
					return err
				}
				if err := transferMatchingRecheckFileClaimTx(ctx, tx, *member, *movedPrevious); err != nil {
					return err
				}
				if retireMovedAssociation {
					if err := retireMatchingRecheckMovedAssociationTx(ctx, tx, member, *movedPrevious); err != nil {
						return err
					}
				}
			}
			res, err := tx.NewInsert().Model(&publication).On("CONFLICT (position_id) DO NOTHING").Exec(ctx)
			if err != nil {
				return fmt.Errorf("commit publication result: insert current publication: %w", err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return errors.Join(ErrPublicationAdmissionConflict, err)
			}
		} else {
			res, err := tx.NewUpdate().Model(&publication).
				Column("epoch", "generation", "source_sha256", "source_probe_result_id", "source_filename", "relative_path", "ownership", "actual_audio", "actual_metadata", "actual_assets",
					"metadata_provider_id", "metadata_release_id", "metadata_track_id",
					"initial_lyrics", "cover_embedding", "matching_confidence", "quality_policy_version", "validated_at").
				Where("position_id=? AND epoch=? AND generation=?", attempt.PositionID, attempt.Epoch, *attempt.ExpectedGeneration).
				Where("relative_path=? AND ownership=?::jsonb", previous.RelativePath, string(previous.Ownership)).
				Where("source_sha256 IS NOT DISTINCT FROM ?", previous.SourceSHA256).
				Where("source_probe_result_id IS NOT DISTINCT FROM ?", previous.SourceProbeResultID).
				Where("COALESCE(metadata_provider_id,?)=? AND COALESCE(metadata_release_id,?)=? AND COALESCE(metadata_track_id,?)=?",
					uuid.Nil, previous.MetadataProviderID, uuid.Nil, previous.MetadataReleaseID, uuid.Nil, previous.MetadataTrackID).
				Where(publicationCurrentWithoutInstall).Exec(ctx)
			if err != nil {
				return fmt.Errorf("commit publication result: replace current publication: %w", err)
			}
			rows, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("commit publication result: count current publication update: %w", err)
			}
			if rows != 1 {
				return fmt.Errorf("commit publication result: CURRENT changed: %w", ErrPublicationAdmissionConflict)
			}
			var request uuid.UUID
			if providerRefresh {
				request = input.ProviderTags.Refresh.MetadataRequestID
			}
			if err := retireMetadataSourceGuard(ctx, tx, attempt.Epoch, attempt.PositionID, *attempt.ExpectedGeneration, request); err != nil {
				return err
			}
		}
		if err := advancePublicationCurrent(ctx, tx, attempt.PositionID); err != nil {
			return err
		}
		if previous == nil || !bytes.Equal(previous.SourceSHA256, publication.SourceSHA256) {
			searchChanges = append(searchChanges, attempt.PositionID)
		}
		if err := searchChanges.resetReviewedArtists(ctx, tx); err != nil {
			return err
		}
		if previous != nil {
			next := publication
			if sourceRepublish {
				frozen := input.SourceRepublish.SourceAuthority
				updatedAuthority := PositionSourceAuthority{
					PositionID: attempt.PositionID, Mode: frozen.Mode, Revision: uuid.New(),
					PublicationEpoch: next.Epoch, PublicationGeneration: next.Generation,
					SourceLocationID: input.Audio.LocationID, MediaVariantID: input.Audio.MediaVariantID,
				}
				updated, err := compareAndSetPositionSourceAuthorityTx(ctx, tx, &frozen.Revision, updatedAuthority)
				if err != nil {
					return fmt.Errorf("commit publication result: replace source-republish authority: %w", err)
				}
				if !updated {
					return fmt.Errorf("commit publication result: source-republish authority revision changed: %w", ErrPublicationAdmissionConflict)
				}
			} else if validAudioUpgradeExecution(input) {
				var authority PositionSourceAuthority
				if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
					return fmt.Errorf("commit publication result: read source authority for audio upgrade: %w", err)
				}
				actualFacts, ok := publicationAudioFactsFromObservation(observation.ActualAudio)
				if !ok || !automaticAudioUpgradeQualityBetter(actualFacts, input.AudioUpgrade.Current.AudioFacts) {
					return ErrPublicationAdmissionConflict
				}
				authority.Revision = uuid.New()
				authority.PublicationEpoch = next.Epoch
				authority.PublicationGeneration = next.Generation
				authority.SourceLocationID = input.Audio.LocationID
				authority.MediaVariantID = input.Audio.MediaVariantID
				updated, err := compareAndSetPositionSourceAuthorityTx(ctx, tx, &input.AudioUpgrade.SourceAuthorityRevision, authority)
				if err != nil {
					return err
				}
				if !updated {
					return fmt.Errorf("commit publication result: source authority changed: %w", ErrPublicationAdmissionConflict)
				}
			} else if err := carryPositionSourceAuthorityTx(ctx, tx, *previous, next); err != nil {
				return err
			}
			if (input.ManualCover != nil || validAudioUpgradeExecution(input) || providerTags || plainTagOnlyRewrite(input)) && previous != nil {
				if err := carryManualLyricsReceiptForCoverRewriteTx(ctx, tx, attempt, *previous, publication, assets); err != nil {
					return err
				}
			}
		} else if input.SourceAuthorityMode != "" {
			if input.Audio == nil || input.SourceAuthorityMode != "manual" && input.SourceAuthorityMode != "automatic" {
				return errors.New("commit publication result: invalid source authority snapshot")
			}
			created, err := compareAndSetPositionSourceAuthorityTx(ctx, tx, nil, PositionSourceAuthority{
				PositionID: attempt.PositionID, Mode: input.SourceAuthorityMode, Revision: uuid.New(),
				PublicationEpoch: attempt.Epoch, PublicationGeneration: attempt.CandidateGeneration,
				SourceLocationID: input.Audio.LocationID, MediaVariantID: input.Audio.MediaVariantID,
			})
			if err != nil {
				return err
			}
			if !created {
				return fmt.Errorf("commit publication result: source authority changed: %w", ErrPublicationAdmissionConflict)
			}
		}
		if input.ManualLyrics != nil {
			// A later edit is pending reconciliation, not the revision this
			// native result applied. Do not write a receipt for that revision.
			if !orderedOrdinaryInstall || manualLyricsResultCurrent(ctx, tx, attempt.PositionID, *input.ManualLyrics, *previous) {
				if err := repository.recordPublicationResultLyricsTx(ctx, tx, attempt, observation, *input.ManualLyrics); err != nil {
					return err
				}
			}
		} else if sourceRepublish {
			if err := recordSourceRepublishManualLyricsTx(ctx, tx, repository, attempt, input.SourceRepublish, observation, *result.SourceRepublishOptionalResult, orderedOrdinaryInstall); err != nil {
				return fmt.Errorf("commit publication result: record source-republish manual lyrics receipt: %w", err)
			}
		}
		if member == nil && !providerRefresh {
			if err := repository.requestSourceCleanupTx(ctx, tx, attempt.OperationID, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration); err != nil {
				return fmt.Errorf("commit publication result: request source cleanup: %w", err)
			}
		}
		if pathChanged {
			if result.ObsoleteOutputAbsent != nil {
				if err := lockPublicationObsoleteOutputAbsentTx(ctx, tx, *result.ObsoleteOutputAbsent); err != nil {
					return fmt.Errorf("commit publication result: validate obsolete output absence: %w", err)
				}
			} else {
				if repository.riverInserter == nil {
					return errors.New("commit publication result: River inserter is unavailable for obsolete output cleanup")
				}
				if _, err := repository.AdmitObsoletePublicationOutputCleanupTx(ctx, tx, *result.ObsoleteOutputCleanup, repository.riverInserter,
					func(id uuid.UUID) river.JobArgs { return ObsoletePublicationOutputCleanupJobArgs{OperationID: id} }, nil); err != nil {
					return fmt.Errorf("commit publication result: admit obsolete output cleanup: %w", err)
				}
			}
		}
		if err := holds.release(ctx, tx, guard); err != nil {
			return err
		}
		if err := delivery.finishResult(ctx, tx); err != nil {
			return err
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, attempt.OperationID); err != nil {
			return fmt.Errorf("commit publication result: %w", err)
		}
		if previous == nil || previous.Epoch != publication.Epoch || previous.Generation != publication.Generation {
			if err := recordPublicationResultReceiptTx(ctx, tx, attempt, guard.ApplicationAttempt); err != nil {
				return err
			}
		}
		if err := validatePublicationOperationOwnership(ctx, tx, attempt.OperationID); err != nil {
			return err
		}
		if err := NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID); err != nil {
			return err
		}
		if previous != nil {
			if _, err := tx.NewRaw(`DELETE FROM publication_namespace_reservation r
				USING publication_namespace_claim c
				WHERE c.id=r.namespace_claim_id AND c.epoch=? AND r.position_id=? AND r.generation=?
				AND NOT EXISTS (
					SELECT 1 FROM track_publication p
					WHERE p.position_id=r.position_id AND p.epoch=c.epoch AND p.generation=r.generation
				)
				AND NOT EXISTS (
					SELECT 1 FROM track_publication_attempt a
					WHERE a.position_id=r.position_id AND a.epoch=c.epoch
					AND (a.candidate_generation=r.generation OR a.expected_generation=r.generation)
				)
				AND NOT EXISTS (
					SELECT 1 FROM obsolete_publication_output_cleanup o
					WHERE o.epoch=c.epoch AND o.position_id=r.position_id AND o.generation=r.generation
					AND o.namespace_claim_id=r.namespace_claim_id
				)`, previous.Epoch, previous.PositionID, previous.Generation).Exec(ctx); err != nil {
				return fmt.Errorf("commit publication result: release unreferenced superseded namespace reservations: %w", err)
			}
			if result.ObsoleteOutputAbsent != nil {
				if err := deletePublicationObsoleteOutputAbsentClaimTx(ctx, tx, *result.ObsoleteOutputAbsent); err != nil {
					return fmt.Errorf("commit publication result: retire absent obsolete output claim: %w", err)
				}
			}
		}
		if member != nil {
			if err := repository.settlePublicationMatchingRecheckResultTx(ctx, tx, member); err != nil {
				return err
			}
		}
		if providerRefresh && !input.ProviderTags.localReview() {
			if err := settleMusicBrainzPublicationDeltaTx(ctx, tx, attempt.Epoch, attempt.PositionID, input.ProviderTags); err != nil {
				return fmt.Errorf("commit publication result: settle provider reconciliation: %w", err)
			}
		}
		committed = true
		return nil
	}()
	return committed, err
}

// Recovery uses the same verified input as preparation, even after its
// location or selection has changed. A rewrite never selects new audio.
func publicationResultSource(ctx context.Context, tx bun.IDB, input PublicationInputs, previous *TrackPublication) ([]byte, *uuid.UUID, error) {
	if input.Rewrite != nil {
		if previous == nil || previous.Generation != input.Rewrite.CurrentGeneration || len(previous.SourceSHA256) != len(domain.MediaVariantID{}) || previous.SourceProbeResultID == nil {
			return nil, nil, ErrPublicationAdmissionConflict
		}
		return previous.SourceSHA256, previous.SourceProbeResultID, nil
	}
	audio := input.Audio
	if audio == nil {
		return nil, nil, ErrPublicationAdmissionConflict
	}
	// Admission verified the selected step against this exact work. Recovery
	// must keep that observation even when another copy filled the cache.
	var matches bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM media_variant v
		JOIN media_probe_result probe ON probe.id=? AND probe.size_bytes=v.size_bytes AND probe.source_sha256=v.source_sha256
		WHERE v.source_sha256=? AND v.size_bytes=?
		AND probe.ffprobe_version=? AND probe.analysis_policy_version=?)`,
		audio.ProbeResultID, audio.MediaVariantID, audio.SizeBytes,
		audio.FFProbeVersion, audio.AnalysisPolicyVersion).Scan(ctx, &matches); err != nil {
		return nil, nil, fmt.Errorf("commit publication result: verify source variant: %w", err)
	}
	if !matches {
		return nil, nil, ErrPublicationAdmissionConflict
	}
	return audio.MediaVariantID[:], &audio.ProbeResultID, nil
}

type publicationResultHolds struct {
	source *string
	tools  []uuid.UUID
}

func (h *publicationResultHolds) observe(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) error {
	if err := tx.NewRaw(`SELECT (SELECT to_jsonb(h)::text FROM publication_source_hold h WHERE operation_id=?)`,
		guard.OperationID).Scan(ctx, &h.source); err != nil {
		return fmt.Errorf("observe publication source hold: %w", err)
	}
	return tx.NewRaw(`SELECT installation_id FROM operation_tool_read_hold WHERE operation_id=?`,
		guard.OperationID).Scan(ctx, &h.tools)
}

func (h publicationResultHolds) release(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) error {
	if h.source != nil {
		res, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold h
			WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND epoch=?
			AND to_jsonb(h)=?::jsonb`+holdReleaseWakeSQL,
			guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.Epoch, *h.source)
		if err != nil {
			return fmt.Errorf("release publication source hold: %w", err)
		}
		if err := requireRowsAffected(res, 1, "release publication source hold"); err != nil {
			return errors.Join(errPublicationDeliveryChanged, err)
		}
	}
	if len(h.tools) > 0 {
		res, err := tx.ExecContext(ctx, `DELETE FROM operation_tool_read_hold WHERE operation_id=? AND installation_id IN (?)`,
			guard.OperationID, bun.List(h.tools))
		if err != nil {
			return fmt.Errorf("release publication tool holds: %w", err)
		}
		if err := requireRowsAffected(res, int64(len(h.tools)), "release publication tool holds"); err != nil {
			return errors.Join(errPublicationDeliveryChanged, err)
		}
	}
	return nil
}

// finishResult runs after permit consumption and hold release. A missed
// witness must roll back those writes and CURRENT, not just skip the receipt.
func (s *publicationDeliverySnapshot) finishResult(ctx context.Context, tx bun.Tx) error {
	result, err := tx.ExecContext(ctx, `WITH released AS (
		DELETE FROM track_publication_attempt a
		WHERE operation_id=? AND to_jsonb(a)=?::jsonb
		AND EXISTS (SELECT 1 FROM publication_namespace_state WHERE singleton AND output_epoch=a.epoch)
		AND EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=a.position_id
			AND p.epoch=a.epoch AND p.generation=a.candidate_generation)
		RETURNING position_id
	) `+advanceReleasedOwnersSQL, s.guard.OperationID, s.attemptRow)
	if err != nil {
		return fmt.Errorf("consume settled publication attempt: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errPublicationDeliveryChanged, err)
	}
	if err := s.writeOperation(ctx, tx, `state='succeeded',stage='succeeded',finished_at=now(),updated_at=now(),tools_read_required=false`); err != nil {
		return err
	}
	if err := s.writeRiver(ctx, tx, "settled"); err != nil {
		return err
	}
	return s.deleteClaim(ctx, tx)
}

func plainTagOnlyRewrite(input PublicationInputs) bool {
	return input.Version == PublicationInputsVersion && input.IntentKind == "rewrite" && input.Format == publication.AudioFormatSource &&
		input.Rewrite != nil && input.Audio == nil && input.AudioUpgrade == nil && input.ProviderTags == nil &&
		input.ManualLyrics == nil && input.ManualCover == nil && input.AutomaticLyricsRetry == nil &&
		input.SourceRepublish == nil && input.InitialLyrics == nil
}

// A failed lookup is retryable. Absence proves neither an earlier answer nor its origin.
func guardedAbsentLyricsWarning(input PublicationInputs, previous *TrackPublication, attempt *TrackPublicationAttempt, installed PublicationLyricsOutcome) *PublicationInitialLyricsProjection {
	receipt := attempt.PreparedLyrics
	if !input.checkProviderLyrics() || input.ProviderTags.Refresh == nil || input.ProviderTags.Refresh.MetadataRequestID == uuid.Nil ||
		previous == nil || len(previous.InitialLyrics) != 0 || receipt == nil || !receipt.KeepCurrent || receipt.WarningCode == "" {
		return nil
	}
	current := input.ProviderTags.Current
	absent := PublicationLyricsOutcome{State: PublicationAssetAbsent}
	if current.Assets.Lyrics != absent || installed != absent || len(current.Tags["LYRICS"]) != 0 || len(input.DesiredTags["LYRICS"]) != 0 {
		return nil
	}
	return &PublicationInitialLyricsProjection{
		Version: PublicationInitialLyricsVersion, Generation: attempt.CandidateGeneration,
		Source: "none", Outcome: PublicationInitialLyricsNotRequested, ResolutionWarningCode: receipt.WarningCode,
		Authority: string(librarymetadata.AuthorityAutomatic), AuthorityState: string(librarymetadata.StateAbsent),
	}
}

func plainRewriteLyricsUnchanged(previous TrackPublication, observation PublicationStageObservation, candidateAssets PublicationAssetOutcomes) bool {
	var previousMetadata, candidateMetadata PublicationCommitMetadata
	if strictMetadata(previous.ActualMetadata, &previousMetadata) != nil || strictMetadata(observation.ActualMetadata, &candidateMetadata) != nil ||
		!reflect.DeepEqual(previousMetadata.Tags["LYRICS"], candidateMetadata.Tags["LYRICS"]) {
		return false
	}
	previousAssets, err := DecodePublicationAssetOutcomes(previous.ActualAssets)
	return err == nil && samePublicationLyricsOutcome(previousAssets.Lyrics, candidateAssets.Lyrics)
}

func validAbsentObsoleteOutputProof(proof *PublicationObsoleteOutputAbsent, sourceRepublish bool, previous *TrackPublication, attempt *TrackPublicationAttempt, nextRelativePath string) bool {
	return proof != nil && sourceRepublish && previous != nil && attempt != nil &&
		previous.RelativePath != nextRelativePath && attempt.ExpectedGeneration != nil &&
		*attempt.ExpectedGeneration == previous.Generation && attempt.CandidateGeneration != previous.Generation &&
		proof.Epoch == previous.Epoch && proof.PositionID == previous.PositionID &&
		proof.Generation == previous.Generation && proof.NamespaceClaimID != uuid.Nil &&
		proof.RelativePath == previous.RelativePath && proof.PositionID == attempt.PositionID &&
		proof.Epoch == attempt.Epoch
}

func manualCoverResultCurrent(ctx context.Context, tx bun.Tx, positionID uuid.UUID, frozen PublicationManualCoverInput) bool {
	var revision int64
	if err := tx.NewRaw(`SELECT metadata_revision FROM release_track WHERE id=?`, positionID).Scan(ctx, &revision); err != nil {
		return false
	}
	var mode string
	var selected *uuid.UUID
	err := tx.NewRaw(`SELECT mode,selected_generation FROM release_publication_cover WHERE release_id=?`, frozen.ReleaseID).Scan(ctx, &mode, &selected)
	return err == nil && manualCoverAuthorityMatches(mode, selected, frozen)
}

func manualCoverAuthorityMatches(mode string, selected *uuid.UUID, frozen PublicationManualCoverInput) bool {
	return mode == frozen.AuthorityMode && selected != nil && *selected == frozen.SelectedGeneration
}

func carryManualLyricsReceiptForCoverRewriteTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, previous, candidate TrackPublication, candidateAssets PublicationAssetOutcomes) error {
	var revision int64
	if err := tx.NewRaw(`SELECT metadata_revision FROM release_track WHERE id=?`, attempt.PositionID).Scan(ctx, &revision); err != nil {
		return fmt.Errorf("commit publication result: read manual lyrics receipt revision: %w", err)
	}
	var receipt PublicationManualLyricsReceipt
	err := tx.NewSelect().Model(&receipt).Where("position_id=?", attempt.PositionID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("commit publication result: read manual lyrics receipt: %w", err)
	}
	if !manualLyricsReceiptCanCarry(receipt, previous, attempt.Epoch, revision) {
		return nil
	}
	previousAssets, err := DecodePublicationAssetOutcomes(previous.ActualAssets)
	if err != nil {
		return fmt.Errorf("commit publication result: decode previous manual lyrics assets: %w", err)
	}
	previousLyrics, previousPresent, err := EncodeObservedManualLyricsMetadata(previous.ActualMetadata)
	if err != nil {
		return fmt.Errorf("commit publication result: observe previous manual lyrics: %w", err)
	}
	candidateLyrics, candidatePresent, err := EncodeObservedManualLyricsMetadata(candidate.ActualMetadata)
	if err != nil {
		return fmt.Errorf("commit publication result: observe candidate manual lyrics: %w", err)
	}
	oldObserved := ManualLyricsObserved{MetadataPresent: previousPresent, MetadataValue: previousLyrics, Assets: previousAssets}
	newObserved := ManualLyricsObserved{MetadataPresent: candidatePresent, MetadataValue: candidateLyrics, Assets: candidateAssets}
	if previousLyrics != candidateLyrics || previousPresent != candidatePresent || !samePublicationLyricsOutcome(previousAssets.Lyrics, candidateAssets.Lyrics) ||
		validateManualLyricsReceiptObservation(receipt.DesiredState, receipt.DesiredSHA256, receipt.WarningCode, oldObserved) != nil ||
		validateManualLyricsReceiptObservation(receipt.DesiredState, receipt.DesiredSHA256, receipt.WarningCode, newObserved) != nil {
		return nil
	}
	result, err := tx.NewRaw(`UPDATE publication_manual_lyrics_receipt SET published_generation=? WHERE position_id=? AND epoch=? AND desired_revision=? AND published_generation=?`,
		attempt.CandidateGeneration, attempt.PositionID, receipt.Epoch, receipt.DesiredRevision, previous.Generation).Exec(ctx)
	if err != nil {
		return fmt.Errorf("commit publication result: carry manual lyrics receipt: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("commit publication result: count manual lyrics receipt carry: %w", err)
	}
	if rows > 1 {
		return errors.New("commit publication result: carried multiple manual lyrics receipts")
	}
	return nil
}

func manualLyricsReceiptCanCarry(receipt PublicationManualLyricsReceipt, previous TrackPublication, epoch uuid.UUID, revision int64) bool {
	return receipt.Epoch == previous.Epoch && receipt.PublishedGeneration == previous.Generation && receipt.Epoch == epoch && receipt.DesiredRevision == revision
}

func samePublicationLyricsOutcome(a, b PublicationLyricsOutcome) bool {
	return a.State == b.State && a.SHA256 == b.SHA256 && a.Format == b.Format
}

func samePublicationCoverOutcome(a, b PublicationCoverOutcome) bool {
	return a.State == b.State && a.SHA256 == b.SHA256 && a.MIME == b.MIME && sameOptionalInt64(a.SizeBytes, b.SizeBytes)
}

func publicationResultPathMatches(raw json.RawMessage, resultPath string) bool {
	_, err := publicationResultFileNode(raw, resultPath)
	return err == nil
}

func publicationResultFileNode(raw json.RawMessage, resultPath string) (PublicationNamespaceNode, error) {
	var manifest struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}
	if decodeStrictJSON(raw, &manifest) != nil || manifest.Version != 1 || len(manifest.Nodes) == 0 {
		return PublicationNamespaceNode{}, ErrPublicationAdmissionConflict
	}
	var target *PublicationNamespaceNode
	for _, node := range manifest.Nodes {
		if node.NodeKind == "file" && node.RelativePath == resultPath {
			if target != nil {
				return PublicationNamespaceNode{}, ErrPublicationAdmissionConflict
			}
			target = &node
		}
	}
	if target == nil {
		return PublicationNamespaceNode{}, ErrPublicationAdmissionConflict
	}
	return *target, nil
}

func manualLyricsResultCurrent(ctx context.Context, tx bun.Tx, positionID uuid.UUID, manual PublicationManualLyricsInput, current TrackPublication) bool {
	var revision int64
	var metadata string
	if err := tx.NewRaw(`SELECT metadata_revision,metadata::text FROM release_track WHERE id=?`, positionID).Scan(ctx, &revision, &metadata); err != nil {
		return false
	}
	if revision != manual.ExpectedMetadataRevision || manual.ConfirmedCurrentGeneration != current.Generation {
		return false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal([]byte(metadata), &root) != nil {
		return false
	}
	var envelope librarymetadata.Envelope
	var err error
	if raw := root["local_metadata"]; len(raw) != 0 {
		if envelope, err = librarymetadata.DecodeEnvelope(raw); err != nil || envelope.Scope != librarymetadata.ScopePosition {
			return false
		}
	} else {
		envelope = librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: map[string]librarymetadata.FieldValue{}}
	}
	field, exists := envelope.Desired["synced_lyrics"]
	if !exists || field.Authority != librarymetadata.AuthorityManual || field.Provenance.Kind != librarymetadata.ProvenanceManual || manual.State != string(field.State) {
		return false
	}
	switch field.State {
	case librarymetadata.StateValue:
		value, ok := field.Value.(string)
		return ok && value != "" && value == manual.Value
	case librarymetadata.StateExplicitEmpty:
		return manual.Value == ""
	default:
		return false
	}
}

func validInstalledPublicationOwnership(ownership PublicationCurrentOwnership) bool {
	identity := ownership.Identity
	return ownership.Version == PublicationCurrentOwnershipVersion && identity.SizeBytes != nil && *identity.SizeBytes >= 0 &&
		identity.MTime != nil && validSHA256(identity.SHA256)
}

func mustPublicationJSON(value any) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}

func (repository *SetupManagerRepository) recordPublicationResultLyricsTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, observation PublicationStageObservation, manual PublicationManualLyricsInput) error {
	state, digest, err := validatePublicationResultLyrics(observation, manual)
	if err != nil {
		return err
	}
	result, err := tx.NewRaw(`INSERT INTO publication_manual_lyrics_receipt(position_id,epoch,desired_revision,confirmed_generation,published_generation,desired_state,desired_sha256,recorded_at)
		SELECT id,?,metadata_revision,?,?,?,?,now() FROM release_track WHERE id=? AND metadata_revision=?
		ON CONFLICT(position_id) DO UPDATE SET epoch=EXCLUDED.epoch,desired_revision=EXCLUDED.desired_revision,confirmed_generation=EXCLUDED.confirmed_generation,published_generation=EXCLUDED.published_generation,desired_state=EXCLUDED.desired_state,desired_sha256=EXCLUDED.desired_sha256,warning_code=NULL,recorded_at=EXCLUDED.recorded_at
		WHERE publication_manual_lyrics_receipt.desired_revision<=EXCLUDED.desired_revision`,
		attempt.Epoch, manual.ConfirmedCurrentGeneration, attempt.CandidateGeneration, state, digest, attempt.PositionID, manual.ExpectedMetadataRevision).Exec(ctx)
	if err != nil {
		return fmt.Errorf("commit publication result: upsert manual lyrics receipt: %w", err)
	}
	// A later edit owns its own demand. Never stamp it with this result.
	if n, err := result.RowsAffected(); err != nil || n > 1 {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return nil
}

func validatePublicationResultLyrics(observation PublicationStageObservation, manual PublicationManualLyricsInput) (ManualLyricsDesiredState, *string, error) {
	assets, err := DecodePublicationAssetOutcomes(observation.ActualAssets)
	if err != nil {
		return "", nil, fmt.Errorf("commit publication result: decode observed assets: %w", err)
	}
	lyrics, present, err := EncodeObservedManualLyricsMetadata(observation.ActualMetadata)
	if err != nil {
		return "", nil, fmt.Errorf("commit publication result: observe manual lyrics: %w", err)
	}
	var digest *string
	state := ManualLyricsValue
	if manual.State == "explicit_empty" {
		state, digest = ManualLyricsExplicitEmpty, nil
	} else {
		hash := sha256.Sum256([]byte(manual.Value))
		value := hex.EncodeToString(hash[:])
		digest = &value
	}
	if err := validateManualLyricsObservation(state, digest, ManualLyricsObserved{MetadataPresent: present, MetadataValue: lyrics, Assets: assets}); err != nil {
		return "", nil, fmt.Errorf("commit publication result: validate manual lyrics: %w", err)
	}
	return state, digest, nil
}
