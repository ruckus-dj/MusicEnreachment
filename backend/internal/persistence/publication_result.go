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
	"github.com/riverqueue/river"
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

// commitPublicationResultTx installs the result in the caller's transaction.
// An optional install callback runs after every database and prepared-candidate
// validation and before the first result mutation. Only the prepared-candidate
// path may pass a callback; ordinary sequential attempts pass nil.
func (repository *SetupManagerRepository) commitPublicationResultTx(
	ctx context.Context,
	tx bun.Tx,
	guard PublicationDeliveryGuard,
	result PublicationResult,
	install func(context.Context) error,
) (bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	if !validPublicationStageObservation(result.Observation) || !validInstalledPublicationOwnership(result.InstalledOwnership) {
		return false, errors.New("commit publication result: invalid installed projection")
	}
	if result.PreservedAudioSHA256 != "" && !validSHA256(result.PreservedAudioSHA256) {
		return false, errors.New("commit publication result: invalid preserved audio proof")
	}
	if result.PreparedCandidateRecovery && install == nil {
		return false, errors.New("commit publication result: prepared recovery requires guarded installation")
	}
	committed := false
	err := func() error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("commit publication result: lock output admission gate: %w", err)
		}
		if err := lockPublicationSourceCleanupPolicy(ctx, tx, true); err != nil {
			return fmt.Errorf("commit publication result: lock source cleanup policy: %w", err)
		}
		var matchingMove bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_local_recheck_publication
			WHERE operation_id=? AND predecessor_position_id<>position_id)`, guard.OperationID).Scan(ctx, &matchingMove); err != nil {
			return fmt.Errorf("commit publication result: identify matching move: %w", err)
		}
		var currentFirstInstall bool
		if install != nil && !matchingMove {
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication_attempt
				WHERE operation_id=? AND current_first_scope IS NOT NULL AND expected_generation IS NULL
					AND prepared_candidate IS NOT NULL)`, guard.OperationID).Scan(ctx, &currentFirstInstall); err != nil {
				return fmt.Errorf("commit publication result: identify current first installer: %w", err)
			}
		}
		// A guarded prepared install validates the first source selection under
		// the same table guards as admission. Take the source fingerprint gate
		// before those guards and before any authority row lock so a source edit
		// cannot deadlock on a row this transaction already fenced.
		if currentFirstInstall {
			// A first install only reads source fingerprint/metadata evidence
			// and publishes into an already reserved namespace. Unlike replacing
			// CURRENT, it cannot retire a predecessor's claims or associations.
			if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
				return err
			}
		} else if matchingMove || install != nil {
			if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
				return err
			}
		}
		// Once the exact prepared file version has already been renamed, provider
		// changes cannot undo that filesystem mutation. The callback must
		// recheck the prepared version without performing a new rename.
		if !result.PreparedCandidateRecovery {
			if err := lockProviderTagDeliveryAuthority(ctx, tx, guard); err != nil {
				return err
			}
		}
		attempt, _, claim, live, err := lockAndValidatePublicationDeliveryWithEpoch(ctx, tx, guard, "commit publication result", currentFirstInstall)
		if err != nil || !live {
			return err
		}
		if currentFirstInstall && (attempt.CurrentFirstScope == nil || attempt.ExpectedGeneration != nil || attempt.PreparedCandidate == nil) {
			return ErrPublicationAdmissionConflict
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
		if attempt.CurrentFirstScope != nil && (attempt.PreparedCandidate == nil || install == nil) {
			return errors.New("current first publication requires guarded prepared installation")
		}
		v4Inputs := err == nil && input.Version == PublicationSourceRepublishInputsVersion
		providerTags := err == nil && validProviderTagRewrite(input)
		providerRefresh := providerTags && input.ProviderTags.Refresh != nil
		if result.PreparedCandidateRecovery && attempt.PreparedCandidate == nil {
			return errors.New("commit publication result: prepared recovery requires a prepared candidate")
		}
		if providerTags && input.ProviderTags.Refresh != nil && (attempt.PreparedCandidate == nil || install == nil) {
			return errors.New("commit publication result: provider refresh requires guarded prepared installation")
		}
		if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget && !v4Inputs {
			return errors.New("commit publication result: interruption recovery requires v4 frozen inputs")
		}
		if err != nil {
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
		if attempt.PreparedCandidate != nil || install != nil {
			if attempt.PreparedCandidate == nil {
				return errors.New("commit publication result: guarded installation requires a prepared candidate")
			}
			if install == nil {
				return errors.New("commit publication result: prepared candidate cannot be settled without guarded installation")
			}
			if err := validatePublicationPreparedCandidateForCommit(attempt.PreparedCandidate, attempt, input, result); err != nil {
				return fmt.Errorf("commit publication result: %w", err)
			}
			current, err := checkPreparedPublicationCandidateCurrentTx(ctx, tx, attempt, guard, input, result.PreparedCandidateRecovery)
			if err != nil {
				return err
			}
			if !current {
				return nil
			}
		}
		member, err := lockPublicationMatchingRecheckMemberTx(ctx, tx, attempt)
		if err != nil {
			return err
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
			if !result.PreparedCandidateRecovery {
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
		} else if result.PreservedAudioSHA256 != "" {
			return nil
		}
		observation := result.Observation.Clone()
		if sourceRepublish && input.SourceRepublish.OutputRoot != "" &&
			(attempt.SourceRepublishStart == nil ||
				!sameJSONValue(mustPublicationJSON(result.InstalledOwnership.Identity), mustPublicationJSON(attempt.SourceRepublishStart.Candidate))) {
			return errors.New("commit publication result: source-republish candidate does not match installation evidence")
		}
		if observation.QualityPolicyVersion != input.QualityPolicyVersion || !publicationResultPathMatches(attempt.NamespaceManifest, observation.RelativePath) {
			if sourceRepublish {
				return errors.New("commit publication result: source-republish observation does not match its frozen policy or namespace")
			}
			return nil
		}
		var movedPrevious *TrackPublication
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
			if member.SamePath {
				retire, err := matchingRecheckPredecessorCanRetireTx(ctx, tx, member, predecessor)
				if err != nil {
					return err
				}
				if !retire {
					return ErrPublicationAdmissionConflict
				}
				movedPrevious = &predecessor
			}
		}
		var previous *TrackPublication
		if attempt.ExpectedGeneration != nil {
			var current TrackPublication
			if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					if sourceRepublish {
						return errors.New("commit publication result: source-republish CURRENT is missing")
					}
					return nil
				}
				return fmt.Errorf("commit publication result: lock current publication: %w", err)
			}
			if current.Generation != *attempt.ExpectedGeneration {
				if sourceRepublish {
					return fmt.Errorf("commit publication result: source-republish CURRENT generation changed: %w", ErrPublicationAdmissionConflict)
				}
				return nil
			}
			if sourceRepublish {
				var authority PositionSourceAuthority
				if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
					return fmt.Errorf("commit publication result: lock source-republish authority: %w", err)
				}
				if !sourceRepublishCurrent(current, authority, input, attempt.Epoch) {
					return fmt.Errorf("commit publication result: source-republish CURRENT or baseline authority changed: %w", ErrPublicationAdmissionConflict)
				}
				if attempt.SourceRepublishStart != nil {
					live, err := lockCurrentSourceRepublishAssociation(ctx, tx, attempt, input)
					if err != nil || !live {
						return errors.Join(err, ErrPublicationAdmissionConflict)
					}
				}
			}
			if validAudioUpgradeExecution(input) {
				var authority PositionSourceAuthority
				if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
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
			if input.ManualLyrics != nil && !manualLyricsResultCurrent(ctx, tx, attempt.PositionID, *input.ManualLyrics, current) {
				return nil
			}
			if providerTags && !providerTagResultCurrent(current, observation, input) {
				return nil
			}
			previous = &current
		} else {
			if sourceRepublish {
				return errors.New("commit publication result: source-republish requires an existing CURRENT generation")
			}
			var existing uuid.UUID
			err := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=? FOR UPDATE`, attempt.PositionID).Scan(ctx, &existing)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("commit publication result: check current publication: %w", err)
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
		if install != nil && (input.AudioUpgrade != nil || providerTags && input.ProviderTags.Refresh != nil) && pathChanged {
			if result.ObsoleteOutputCleanup == nil {
				return errors.New("commit publication result: prepared rewrite requires obsolete output cleanup")
			}
			if repository.riverInserter == nil {
				return errors.New("commit publication result: River inserter is unavailable for obsolete output cleanup")
			}
			if err := lockPreparedUpgradeCleanupProofTx(ctx, tx, *result.ObsoleteOutputCleanup); err != nil {
				return fmt.Errorf("commit publication result: validate upgrade cleanup authority: %w", err)
			}
		}
		if input.ManualCover != nil && !manualCoverResultCurrent(ctx, tx, attempt.PositionID, *input.ManualCover) {
			return nil
		}
		if input.Audio != nil && !sourceRepublish && input.AudioUpgrade == nil && attempt.CurrentFirstScope == nil {
			// Normal installation already checked the required receipt. Check the
			// choice again under a database lock, including inspection-only
			// recovery after a crash before the previous result commit.
			receipt, err := readFirstAudioCoverChoice(ctx, tx, attempt.OperationID)
			if err == nil {
				current, err := lockFirstAudioCoverSelection(ctx, tx, receipt)
				if err != nil {
					return fmt.Errorf("commit publication result: validate first-audio cover selection: %w", err)
				}
				if !current {
					return fmt.Errorf("commit publication result: first-audio cover changed: %w", ErrPublicationAdmissionConflict)
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("commit publication result: read first-audio cover selection: %w", err)
			}
		}
		if input.AutomaticLyricsRetry != nil {
			matches, err := validateAutomaticLyricsRetryCurrentAuthority(ctx, tx, attempt.PositionID, *input.AutomaticLyricsRetry)
			if err != nil {
				return fmt.Errorf("commit publication result: validate automatic lyrics authority: %w", err)
			}
			if !matches {
				return nil
			}
		}
		assets, err := DecodePublicationAssetOutcomes(observation.ActualAssets)
		if err != nil {
			return fmt.Errorf("commit publication result: decode current assets: %w", err)
		}
		var sourceLyricsProjection *PublicationInitialLyricsProjection
		var sourceCoverProjection *PublicationCoverEmbeddingProjection
		if sourceRepublish {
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
		var upgradeCover, upgradeLyrics json.RawMessage
		if install != nil && validAudioUpgradeExecution(input) {
			if len(previous.CoverEmbedding) != 0 {
				projection, err := decodePublicationCoverEmbeddingProjection(previous.CoverEmbedding)
				if err != nil {
					return fmt.Errorf("commit publication result: decode current cover embedding: %w", err)
				}
				projection.Generation = attempt.CandidateGeneration
				upgradeCover = mustPublicationJSON(projection)
			}
			if len(previous.InitialLyrics) != 0 {
				var projection PublicationInitialLyricsProjection
				if err := json.Unmarshal(previous.InitialLyrics, &projection); err != nil {
					return fmt.Errorf("commit publication result: decode current lyrics summary: %w", err)
				}
				projection.Generation = attempt.CandidateGeneration
				upgradeLyrics = mustPublicationJSON(projection)
			}
		}
		if install != nil {
			if err := install(ctx); err != nil {
				return fmt.Errorf("commit publication result: native prepared install: %w", err)
			}
			if attempt.PreparedCandidate != nil && !samePreparedResultForInput(input, attempt.PreparedCandidate.Result, result) {
				return fmt.Errorf("commit publication result: installed result does not match the prepared candidate receipt: %w", ErrPublicationAdmissionConflict)
			}
		}
		publication := TrackPublication{
			PositionID: attempt.PositionID, Epoch: attempt.Epoch, Generation: attempt.CandidateGeneration,
			RelativePath: observation.RelativePath, Ownership: mustPublicationJSON(result.InstalledOwnership),
			ActualAudio: observation.ActualAudio, ActualMetadata: observation.ActualMetadata, ActualAssets: observation.ActualAssets,
			MatchingConfidence:   attempt.MatchingConfidence,
			QualityPolicyVersion: observation.QualityPolicyVersion, ValidatedAt: time.Now().UTC(),
		}
		if sourceRepublish {
			if sourceCoverProjection != nil {
				publication.CoverEmbedding = mustPublicationJSON(*sourceCoverProjection)
			}
		} else if result.CoverEmbedding != nil {
			var receipt PublicationAttemptCoverInput
			var err error
			if attempt.CurrentFirstScope != nil {
				receipt, err = currentFirstStartCover(ctx, tx, attempt, false)
			} else {
				receipt, err = scanPublicationAttemptCoverInput(ctx, tx, attempt.OperationID)
			}
			if err != nil {
				return fmt.Errorf("commit publication result: read frozen cover receipt: %w", err)
			}
			projection := *result.CoverEmbedding
			if attempt.CurrentFirstScope == nil && receipt.TransformVersion > 0 && projection.Outcome == "verified" {
				receipt.Derivative, err = readPublicationCoverDerivativeVersion(ctx, tx, receipt.SHA256, receipt.TransformVersion, false)
				if err != nil {
					return fmt.Errorf("commit publication result: read frozen cover derivative: %w", err)
				}
			}
			if !validPublicationCoverEmbeddingForReceipt(projection, receipt, attempt.CandidateGeneration, assets) {
				return errors.New("commit publication result: cover embedding does not match frozen receipt")
			}
			publication.CoverEmbedding = mustPublicationJSON(projection)
		} else if install != nil && validAudioUpgradeExecution(input) {
			publication.CoverEmbedding = upgradeCover
		} else if previous != nil && len(previous.CoverEmbedding) != 0 {
			previousProjection, err := decodePublicationCoverEmbeddingProjection(previous.CoverEmbedding)
			if err != nil {
				return fmt.Errorf("commit publication result: decode current cover embedding: %w", err)
			}
			previousAssets, err := DecodePublicationAssetOutcomes(previous.ActualAssets)
			if err != nil {
				return fmt.Errorf("commit publication result: decode previous publication assets: %w", err)
			}
			if samePublicationCoverOutcome(previousAssets.Cover, assets.Cover) {
				previousProjection.Generation = attempt.CandidateGeneration
				publication.CoverEmbedding = mustPublicationJSON(previousProjection)
			}
		}
		if sourceRepublish {
			if sourceLyricsProjection != nil {
				publication.InitialLyrics = mustPublicationJSON(*sourceLyricsProjection)
			}
		} else if result.InitialLyrics != nil {
			projection := *result.InitialLyrics
			projection.Generation = attempt.CandidateGeneration
			if !validPublicationInitialLyricsProjection(projection, attempt.CandidateGeneration) {
				return errors.New("commit publication result: invalid lyrics summary")
			}
			publication.InitialLyrics = mustPublicationJSON(projection)
		} else if install != nil && validAudioUpgradeExecution(input) {
			publication.InitialLyrics = upgradeLyrics
		} else if !sourceRepublish && previous != nil && input.ManualLyrics == nil && len(previous.InitialLyrics) != 0 &&
			(!plainTagOnlyRewrite(input) || plainRewriteLyricsUnchanged(*previous, observation, assets)) {
			var projection PublicationInitialLyricsProjection
			if err := json.Unmarshal(previous.InitialLyrics, &projection); err != nil {
				return fmt.Errorf("commit publication result: decode current lyrics summary: %w", err)
			}
			projection.Generation = attempt.CandidateGeneration
			publication.InitialLyrics = mustPublicationJSON(projection)
		}
		if attempt.ExpectedGeneration == nil {
			if movedPrevious != nil {
				if err := removeMatchingRecheckPredecessorCurrentTx(ctx, tx, *movedPrevious); err != nil {
					return err
				}
				if err := transferMatchingRecheckFileClaimTx(ctx, tx, *member, *movedPrevious); err != nil {
					return err
				}
				if err := retireMatchingRecheckMovedAssociationTx(ctx, tx, member, *movedPrevious); err != nil {
					return err
				}
			}
			if _, err := tx.NewInsert().Model(&publication).Exec(ctx); err != nil {
				return fmt.Errorf("commit publication result: insert current publication: %w", err)
			}
		} else {
			res, err := tx.NewUpdate().Model(&publication).Column("epoch", "generation", "relative_path", "ownership", "actual_audio", "actual_metadata", "actual_assets", "initial_lyrics", "cover_embedding", "matching_confidence", "quality_policy_version", "validated_at").Where("position_id=? AND generation=?", attempt.PositionID, *attempt.ExpectedGeneration).Exec(ctx)
			if err != nil {
				return fmt.Errorf("commit publication result: replace current publication: %w", err)
			}
			rows, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("commit publication result: count current publication update: %w", err)
			}
			if rows != 1 {
				if sourceRepublish {
					return fmt.Errorf("commit publication result: source-republish CURRENT update lost its baseline: %w", ErrPublicationAdmissionConflict)
				}
				return nil
			}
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
				if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
					return fmt.Errorf("commit publication result: lock source authority for audio upgrade: %w", err)
				}
				actualFacts, ok := publicationAudioFactsFromObservation(observation.ActualAudio)
				if !ok || !automaticAudioUpgradeQualityBetter(actualFacts, input.AudioUpgrade.Current.AudioFacts) {
					return nil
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
			if err := repository.recordPublicationResultLyricsTx(ctx, tx, attempt, observation, *input.ManualLyrics); err != nil {
				return err
			}
		} else if sourceRepublish {
			if err := recordSourceRepublishManualLyricsTx(ctx, tx, repository, attempt, input.SourceRepublish, observation, *result.SourceRepublishOptionalResult); err != nil {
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
		if _, err := tx.NewRaw(`DELETE FROM publication_source_hold WHERE operation_id=?`, attempt.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("commit publication result: release source holds: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_tool_read_hold WHERE operation_id=?`, attempt.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("commit publication result: release tool holds: %w", err)
		}
		if _, err := tx.NewRaw(`UPDATE operation SET state='succeeded',stage='succeeded',finished_at=now(),updated_at=now(),tools_read_required=false WHERE id=?`, attempt.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("commit publication result: finish operation: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM publication_execution_claim WHERE operation_id=? AND application_attempt=?`, guard.OperationID, guard.ApplicationAttempt).Exec(ctx); err != nil {
			return fmt.Errorf("commit publication result: delete delivery claim: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM track_publication_attempt WHERE operation_id=?`, attempt.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("commit publication result: consume attempt: %w", err)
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
		if providerRefresh {
			requestExists, err := lockPublicationReconciliationRequest(ctx, tx, attempt.Epoch, attempt.PositionID)
			if err != nil {
				return fmt.Errorf("commit publication result: lock reconciliation request: %w", err)
			}
			if requestExists {
				if err := settleMusicBrainzPublicationDeltaTx(ctx, tx, attempt.Epoch, attempt.PositionID, input.ProviderTags); err != nil {
					return fmt.Errorf("commit publication result: settle provider reconciliation: %w", err)
				}
			}
		}
		committed = true
		return nil
	}()
	return committed, err
}

func plainTagOnlyRewrite(input PublicationInputs) bool {
	return input.Version == PublicationInputsVersion && input.IntentKind == "rewrite" && input.Format == publication.AudioFormatSource &&
		input.Rewrite != nil && input.Audio == nil && input.AudioUpgrade == nil && input.ProviderTags == nil &&
		input.ManualLyrics == nil && input.ManualCover == nil && input.AutomaticLyricsRetry == nil &&
		input.SourceRepublish == nil && input.InitialLyrics == nil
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
	if err := tx.NewRaw(`SELECT metadata_revision FROM release_track WHERE id=? FOR UPDATE`, positionID).Scan(ctx, &revision); err != nil {
		return false
	}
	var mode string
	var selected *uuid.UUID
	err := tx.NewRaw(`SELECT mode,selected_generation FROM release_publication_cover WHERE release_id=? FOR UPDATE`, frozen.ReleaseID).Scan(ctx, &mode, &selected)
	return err == nil && manualCoverAuthorityMatches(mode, selected, frozen)
}

func manualCoverAuthorityMatches(mode string, selected *uuid.UUID, frozen PublicationManualCoverInput) bool {
	return mode == frozen.AuthorityMode && selected != nil && *selected == frozen.SelectedGeneration
}

func carryManualLyricsReceiptForCoverRewriteTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, previous, candidate TrackPublication, candidateAssets PublicationAssetOutcomes) error {
	var revision int64
	if err := tx.NewRaw(`SELECT metadata_revision FROM release_track WHERE id=? FOR UPDATE`, attempt.PositionID).Scan(ctx, &revision); err != nil {
		return fmt.Errorf("commit publication result: lock manual lyrics receipt revision: %w", err)
	}
	var receipt PublicationManualLyricsReceipt
	err := tx.NewSelect().Model(&receipt).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("commit publication result: lock manual lyrics receipt: %w", err)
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
	var manifest struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}
	if decodeStrictJSON(raw, &manifest) != nil || manifest.Version != 1 || len(manifest.Nodes) == 0 {
		return false
	}
	for _, node := range manifest.Nodes {
		if node.NodeKind == "file" && node.RelativePath == resultPath {
			return true
		}
	}
	return false
}

func manualLyricsResultCurrent(ctx context.Context, tx bun.Tx, positionID uuid.UUID, manual PublicationManualLyricsInput, current TrackPublication) bool {
	var revision int64
	var metadata string
	if err := tx.NewRaw(`SELECT metadata_revision,metadata::text FROM release_track WHERE id=? FOR UPDATE`, positionID).Scan(ctx, &revision, &metadata); err != nil {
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
	assets, err := DecodePublicationAssetOutcomes(observation.ActualAssets)
	if err != nil {
		return fmt.Errorf("commit publication result: decode observed assets: %w", err)
	}
	lyrics, present, err := EncodeObservedManualLyricsMetadata(observation.ActualMetadata)
	if err != nil {
		return fmt.Errorf("commit publication result: observe manual lyrics: %w", err)
	}
	var desiredRevision int64
	if err := tx.NewRaw(`SELECT metadata_revision FROM release_track WHERE id=? FOR UPDATE`, attempt.PositionID).Scan(ctx, &desiredRevision); err != nil {
		return fmt.Errorf("commit publication result: lock manual lyrics revision: %w", err)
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
		return fmt.Errorf("commit publication result: validate manual lyrics: %w", err)
	}
	_, err = tx.NewRaw(`INSERT INTO publication_manual_lyrics_receipt(position_id,epoch,desired_revision,confirmed_generation,published_generation,desired_state,desired_sha256,recorded_at)
		VALUES (?,?,?,?,?,?,?,now()) ON CONFLICT(position_id) DO UPDATE SET epoch=EXCLUDED.epoch,desired_revision=EXCLUDED.desired_revision,confirmed_generation=EXCLUDED.confirmed_generation,published_generation=EXCLUDED.published_generation,desired_state=EXCLUDED.desired_state,desired_sha256=EXCLUDED.desired_sha256,warning_code=NULL,recorded_at=EXCLUDED.recorded_at`,
		attempt.PositionID, attempt.Epoch, desiredRevision, manual.ConfirmedCurrentGeneration, attempt.CandidateGeneration, state, digest).Exec(ctx)
	if err != nil {
		return fmt.Errorf("commit publication result: upsert manual lyrics receipt: %w", err)
	}
	return nil
}
