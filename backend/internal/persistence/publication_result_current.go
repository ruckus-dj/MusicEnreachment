package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// CheckPublicationResultCurrent verifies that a simple publication delivery
// still owns its frozen inputs immediately before filesystem installation.
func (repository *SetupManagerRepository) CheckPublicationResultCurrent(ctx context.Context, guard PublicationDeliveryGuard) (bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	current := false
	var options *sql.TxOptions
	if guard.PlanSourceRepublish != nil {
		options = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	err := repository.db.RunInTx(ctx, options, func(ctx context.Context, tx bun.Tx) error {
		if guard.PlanSourceRepublish != nil {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
				return err
			}
		}
		if err := lockProviderTagDeliveryAuthority(ctx, tx, guard); err != nil {
			return err
		}
		attempt, _, claim, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "check publication result freshness")
		if err != nil || !live {
			return err
		}
		if claim.State != "executing" {
			return nil
		}
		input, err := publicationExecutionInputs(attempt)
		if err != nil || (!input.SupportsExecution() && !validManualLyricsRewrite(input) && !validAudioUpgradeExecution(input) && !validProviderTagRewrite(input) && !validSourceRepublishPreparation(input)) || input.IntentKind != attempt.IntentKind {
			return nil
		}
		if attempt.ManualRewriteStart != nil {
			fresh, live, err := currentManualRewriteInputs(ctx, tx, attempt, input)
			current = live && sameJSONValue(mustPublicationJSON(fresh), mustPublicationJSON(input))
			return err
		}
		if validProviderTagRewrite(input) {
			var publication TrackPublication
			if err := tx.NewSelect().Model(&publication).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("check publication result freshness: read current publication: %w", err)
			}
			current = providerTagCurrent(publication, input, attempt.Epoch)
			return nil
		}
		if validSourceRepublishPreparation(input) {
			if attempt.SourceRepublishStart != nil && !isCurrentSourceRepublishRecovery(attempt) {
				plan, err := loadCurrentSourceRepublishPlan(ctx, tx, attempt, guard)
				current = sameCurrentSourceRepublishPlan(attempt.SourceRepublishStart, plan)
				return err
			}
			if attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.SourceRepublish.Current.Generation {
				return nil
			}
			var publication TrackPublication
			if err := tx.NewSelect().Model(&publication).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("check publication result freshness: read source-republish CURRENT: %w", err)
			}
			var authority PositionSourceAuthority
			if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("check publication result freshness: read source-republish authority: %w", err)
			}
			if !sourceRepublishCurrent(publication, authority, input, attempt.Epoch) {
				return nil
			}
			if isCurrentSourceRepublishRecovery(attempt) {
				// The recovery worker verifies the recorded installed bytes.
				// Only the predecessor and its settlement authority must still match.
				current = true
				return nil
			}
			lyricsCurrent, err := validatePublicationLyricsCurrentAuthority(ctx, tx, attempt.PositionID,
				input.SourceRepublish.LyricsAuthority.ExpectedMetadataRevision, input.SourceRepublish.LyricsAuthority.Desired)
			if err != nil {
				return fmt.Errorf("check publication result freshness: validate source-republish lyrics authority: %w", err)
			}
			if !lyricsCurrent {
				return nil
			}
			coverCurrent, err := validateSourceRepublishCoverAuthorityTx(ctx, tx, attempt.PositionID, input.SourceRepublish.Cover)
			if err != nil {
				return fmt.Errorf("check publication result freshness: validate source-republish cover authority: %w", err)
			}
			current = coverCurrent
			return nil
		}
		if validAudioUpgradeExecution(input) {
			if err := validateReceiptPublicationDeliverySource(ctx, tx, guard, input); err != nil {
				return err
			}
			var publication TrackPublication
			if err := tx.NewSelect().Model(&publication).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("check publication result freshness: read current publication: %w", err)
			}
			var authority PositionSourceAuthority
			if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("check publication result freshness: read current source authority: %w", err)
			}
			current = audioUpgradeCurrent(publication, authority, input, attempt.Epoch)
			return nil
		}
		if input.ManualLyrics != nil {
			var publication TrackPublication
			err := tx.NewSelect().Model(&publication).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("check publication result freshness: read current publication: %w", err)
			}
			current = manualLyricsResultCurrent(ctx, tx, attempt.PositionID, *input.ManualLyrics, publication)
			return nil
		}
		if input.AutomaticLyricsRetry != nil {
			matches, err := validateAutomaticLyricsRetryCurrentAuthority(ctx, tx, attempt.PositionID, *input.AutomaticLyricsRetry)
			if err != nil {
				return fmt.Errorf("check publication result freshness: validate automatic lyrics authority: %w", err)
			}
			if !matches {
				return nil
			}
		}
		if input.Audio != nil && input.SourceRepublish == nil && input.AudioUpgrade == nil && input.ManualCover == nil {
			selectedCurrent, err := firstAudioCoverSelectionCurrent(ctx, tx, guard.OperationID)
			if err != nil {
				return fmt.Errorf("check publication result freshness: validate first-audio cover selection: %w", err)
			}
			if !selectedCurrent {
				return nil
			}
		}
		current = true
		return nil
	})
	return current, err
}

// firstAudioCoverSelectionCurrent verifies that the selected cover generation
// frozen into a first-audio receipt is still the release's selected generation.
// An absent receipt remains current only while the release still has no selected
// generation. A newer pending draft changes the authority revision and mode but
// leaves the selected generation intact, so it must not invalidate an admitted
// publication.
func firstAudioCoverSelectionCurrent(ctx context.Context, tx bun.IDB, operationID uuid.UUID) (bool, error) {
	receipt, err := readFirstAudioCoverChoice(ctx, tx, operationID)
	if errors.Is(err, sql.ErrNoRows) {
		// First-audio attempts always freeze a cover receipt, including the
		// explicit absent state. A missing row means the delivery cannot prove
		// its selected cover and must not install.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return lockFirstAudioCoverSelection(ctx, tx, receipt)
}

func readFirstAudioCoverChoice(ctx context.Context, tx bun.IDB, operationID uuid.UUID) (PublicationAttemptCoverInput, error) {
	var receipt PublicationAttemptCoverInput
	err := tx.NewRaw(`SELECT COALESCE((a.execution_start->>'release_id')::uuid, c.release_id),
			COALESCE(a.execution_start #>> '{cover,state}', c.state),
			CASE WHEN jsonb_exists(a.execution_start,'cover') THEN (a.execution_start #>> '{cover,generation}')::uuid ELSE c.generation END
		FROM publication_attempt_cover_input c JOIN track_publication_attempt a ON a.operation_id=c.operation_id
		WHERE c.operation_id=?`, operationID).
		Scan(ctx, &receipt.ReleaseID, &receipt.State, &receipt.Generation)
	return receipt, err
}

func lockFirstAudioCoverSelection(ctx context.Context, tx bun.IDB, receipt PublicationAttemptCoverInput) (bool, error) {
	return checkFirstAudioCoverSelection(ctx, tx, receipt, true)
}

func checkFirstAudioCoverSelection(ctx context.Context, tx bun.IDB, receipt PublicationAttemptCoverInput, lock bool) (bool, error) {
	if receipt.ReleaseID == uuid.Nil {
		return false, nil
	}
	if receipt.State != "absent" && (receipt.State != "value" || receipt.Generation == nil || *receipt.Generation == uuid.Nil) {
		return false, nil
	}
	var selected *uuid.UUID
	query := `SELECT selected_generation FROM release_publication_cover WHERE release_id=?`
	if lock {
		query += ` FOR SHARE`
	}
	err := tx.NewRaw(query, receipt.ReleaseID).Scan(ctx, &selected)
	if errors.Is(err, sql.ErrNoRows) && !lock {
		return receipt.State == "absent", nil
	}
	if errors.Is(err, sql.ErrNoRows) && receipt.State == "absent" {
		if err := lockReleaseCoverBaseline(ctx, tx, receipt.ReleaseID); err != nil {
			return false, err
		}
		err = tx.NewRaw(`SELECT selected_generation FROM release_publication_cover WHERE release_id=?`, receipt.ReleaseID).Scan(ctx, &selected)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read release cover selected generation: %w", err)
	}
	return firstAudioCoverSelectionMatches(receipt, selected), nil
}

// lockReleaseCoverBaseline makes the implicit default a lockable row, using
// the same unique key as all cover writers. If another transaction creates the
// first selection, wait for that exact release and read the winner.
func lockReleaseCoverBaseline(ctx context.Context, tx bun.IDB, releaseID uuid.UUID) error {
	var locked uuid.UUID
	err := tx.NewRaw(`SELECT release_id FROM release_publication_cover WHERE release_id=? FOR SHARE`, releaseID).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		if err := ensureReleaseCoverRow(ctx, tx, releaseID); err != nil {
			return fmt.Errorf("materialize release cover baseline: %w", err)
		}
		err = tx.NewRaw(`SELECT release_id FROM release_publication_cover WHERE release_id=? FOR SHARE`, releaseID).Scan(ctx, &locked)
	}
	if err != nil {
		return fmt.Errorf("lock release cover baseline: %w", err)
	}
	return nil
}

// firstAudioCoverSelectionMatches compares only the selected generation. A
// newer pending draft changes revision and mode but must not invalidate an
// already admitted publication.
func firstAudioCoverSelectionMatches(receipt PublicationAttemptCoverInput, selected *uuid.UUID) bool {
	switch receipt.State {
	case "absent":
		return selected == nil
	case "value":
		return receipt.Generation != nil && *receipt.Generation != uuid.Nil && selected != nil && *selected == *receipt.Generation
	default:
		return false
	}
}

func validProviderTagRewrite(input PublicationInputs) bool {
	return input.Version == PublicationProviderTagInputsVersion && input.IntentKind == "rewrite" && input.Rewrite != nil && input.ProviderTags != nil && input.Validate() == nil
}

func validSourceRepublishPreparation(input PublicationInputs) bool {
	return input.Version == PublicationSourceRepublishInputsVersion && input.IntentKind == "audio" &&
		input.SourceRepublish != nil && input.SourceRepublish.SourceAuthority.Present && input.Validate() == nil
}

func sourceRepublishCurrent(current TrackPublication, authority PositionSourceAuthority, input PublicationInputs, epoch uuid.UUID) bool {
	if !validSourceRepublishPreparation(input) || input.SourceRepublish.SourceAuthority.PositionID != current.PositionID ||
		!publicationCurrentMatchesWitness(current, input.SourceRepublish.Current, epoch) {
		return false
	}
	frozen := input.SourceRepublish.SourceAuthority
	return frozen.Validate(input.SourceRepublish.Current.Generation) == nil &&
		authority.PositionID == frozen.PositionID && authority.Mode == frozen.Mode && authority.Revision == frozen.Revision &&
		authority.PublicationEpoch == frozen.PublicationEpoch && authority.PublicationGeneration == frozen.PublicationGeneration &&
		authority.SourceLocationID == frozen.SourceLocationID && authority.MediaVariantID == frozen.MediaVariantID &&
		authority.PublicationEpoch == epoch && authority.PublicationGeneration == current.Generation
}

// validateSourceRepublishCoverAuthorityTx compares frozen selected-cover
// authority in the caller's guarded transaction. Implicit defaults also need
// a per-release row so the first selection cannot race an absence check.
func validateSourceRepublishCoverAuthorityTx(
	ctx context.Context,
	tx bun.Tx,
	positionID uuid.UUID,
	frozen PublicationRepublishCover,
) (bool, error) {
	var releaseID uuid.UUID
	if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=? FOR UPDATE`, positionID).Scan(ctx, &releaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock source-republish cover position: %w", err)
	}
	if releaseID != frozen.ReleaseID {
		return false, nil
	}
	if err := lockReleaseCoverBaseline(ctx, tx, frozen.ReleaseID); err != nil {
		return false, err
	}
	cover, err := readReleaseCover(ctx, tx, frozen.ReleaseID)
	if err != nil {
		return false, fmt.Errorf("read source-republish cover authority: %w", err)
	}
	return sourceRepublishCoverAuthorityMatches(frozen, cover), nil
}

func sourceRepublishCoverAuthorityMatches(frozen PublicationRepublishCover, cover ReleaseCover) bool {
	if cover.ReleaseID != frozen.ReleaseID || cover.Revision != frozen.AuthorityRevision || cover.Mode != frozen.AuthorityMode ||
		cover.PendingGeneration != nil || cover.AcquisitionOwner != nil {
		return false
	}
	switch frozen.Derivation {
	case "absent":
		return cover.SelectedGeneration == nil
	case "ready", "optional_failure":
		// Frozen source-republish inputs bind the selected tuple only. Pending
		// promotions are conservatively rejected above; they are never applied here.
		return cover.SelectedGeneration != nil && *cover.SelectedGeneration == frozen.SelectedGeneration &&
			cover.SelectedMIME != nil && *cover.SelectedMIME == frozen.OriginalMIME &&
			cover.SelectedSize != nil && frozen.OriginalSizeBytes != nil && *cover.SelectedSize == *frozen.OriginalSizeBytes &&
			fmt.Sprintf("%x", cover.SelectedSHA256) == frozen.OriginalSHA256
	default:
		return false
	}
}

func providerTagCurrent(current TrackPublication, input PublicationInputs, epoch uuid.UUID) bool {
	provider := input.ProviderTags
	return provider != nil && publicationCurrentMatchesWitness(current, provider.Current, epoch)
}

// publicationCurrentMatchesWitness compares every database-backed CURRENT
// projection field against a frozen witness. Filesystem identity is checked by
// the caller's existing delivery path; this helper covers epoch, generation,
// path, ownership, audio, metadata tags, and assets.
func publicationCurrentMatchesWitness(current TrackPublication, witness PublicationCurrentWitness, epoch uuid.UUID) bool {
	var ownership PublicationCurrentOwnership
	return decodePublicationCurrentContract(current.Ownership, &ownership) == nil &&
		sameJSONValue(mustPublicationJSON(ownership.Identity), mustPublicationJSON(witness.Ownership)) &&
		publicationCurrentMatchesWitnessProjection(current, witness, epoch)
}

func publicationCurrentMatchesWitnessFileVersion(current TrackPublication, witness PublicationCurrentWitness, epoch uuid.UUID) bool {
	return matchesRegisteredPublicationVersion(current.Ownership, witness.Ownership) &&
		publicationCurrentMatchesWitnessProjection(current, witness, epoch)
}

func matchesRegisteredPublicationVersion(raw []byte, expected PublicationFileIdentity) bool {
	var ownership PublicationCurrentOwnership
	if decodeStrictJSON(raw, &ownership) != nil || ownership.Version != PublicationCurrentOwnershipVersion {
		return false
	}
	actual := ownership.Identity
	return actual.SizeBytes != nil && *actual.SizeBytes >= 0 && actual.MTime != nil &&
		sameOptionalInt64(actual.SizeBytes, expected.SizeBytes) && sameOptionalInt64(actual.MTime, expected.MTime)
}

func publicationCurrentMatchesWitnessProjection(current TrackPublication, witness PublicationCurrentWitness, epoch uuid.UUID) bool {
	if current.Epoch != epoch || current.Generation != witness.Generation || current.RelativePath != witness.RelativePath ||
		!sameJSONValue(current.ActualAssets, mustPublicationJSON(witness.Assets)) {
		return false
	}
	var currentMetadata PublicationCommitMetadata
	if strictMetadata(current.ActualMetadata, &currentMetadata) != nil ||
		!sameJSONValue(mustPublicationJSON(currentMetadata.Tags), mustPublicationJSON(witness.Tags)) {
		return false
	}
	facts, ok := publicationAudioFactsFromObservation(current.ActualAudio)
	return ok && sameJSONValue(mustPublicationJSON(facts), mustPublicationJSON(witness.AudioFacts))
}

func providerTagResultCurrent(current TrackPublication, observation PublicationStageObservation, input PublicationInputs) bool {
	if !providerTagCurrent(current, input, current.Epoch) {
		return false
	}
	var before, after PublicationCommitMetadata
	if strictMetadata(current.ActualMetadata, &before) != nil || strictMetadata(observation.ActualMetadata, &after) != nil {
		return false
	}
	if input.ProviderTags.Refresh != nil {
		// Native readers omit a tag that was explicitly cleared. This is
		// equivalent to its admitted empty value list, but extra nonempty
		// values or a nonempty value for a cleared field still fail.
		for key, values := range input.DesiredTags {
			if !publicationDeltaTagsEqual(values, after.Tags[key]) {
				return false
			}
		}
		for key, values := range after.Tags {
			if !publicationDeltaTagsEqual(values, input.DesiredTags[key]) {
				return false
			}
		}
	} else if !sameJSONValue(mustPublicationJSON(after.Tags), mustPublicationJSON(input.DesiredTags)) {
		return false
	}
	beforeAssets, err := DecodePublicationAssetOutcomes(current.ActualAssets)
	if err != nil {
		return false
	}
	afterAssets, err := DecodePublicationAssetOutcomes(observation.ActualAssets)
	if err != nil || !sameJSONValue(mustPublicationJSON(beforeAssets), mustPublicationJSON(afterAssets)) {
		return false
	}
	beforeFacts, ok := publicationAudioFactsFromObservation(current.ActualAudio)
	afterFacts, afterOK := publicationAudioFactsFromObservation(observation.ActualAudio)
	return ok && afterOK && beforeFacts.Codec == afterFacts.Codec && beforeFacts.Container == afterFacts.Container &&
		beforeFacts.Lossless != nil && afterFacts.Lossless != nil && *beforeFacts.Lossless == *afterFacts.Lossless &&
		sameOptionalInt(beforeFacts.Channels, afterFacts.Channels) && beforeFacts.ChannelLayout == afterFacts.ChannelLayout &&
		sameOptionalInt(beforeFacts.BitDepth, afterFacts.BitDepth) && sameOptionalInt(beforeFacts.SampleRate, afterFacts.SampleRate)
}

func sameOptionalInt(left, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
