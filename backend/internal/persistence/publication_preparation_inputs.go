package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationPreparationInputs returns frozen inputs only while the complete
// delivery guard is current and the attempt remains in preparation.
func (repository *SetupManagerRepository) PublicationPreparationInputs(ctx context.Context, guard PublicationDeliveryGuard) (PublicationInputs, bool, error) {
	return repository.publicationPreparationInputs(ctx, guard, false)
}

// PublicationManualLyricsPreparationInputs is a private-capability reader for
// the one manual-lyrics FLAC rewrite executor. It is intentionally not part of
// any HTTP-facing repository contract.
func (repository *SetupManagerRepository) PublicationManualLyricsPreparationInputs(ctx context.Context, guard PublicationDeliveryGuard) (PublicationInputs, bool, error) {
	return repository.publicationPreparationInputs(ctx, guard, true)
}

func (repository *SetupManagerRepository) publicationPreparationInputs(ctx context.Context, guard PublicationDeliveryGuard, manualLyricsFLAC bool) (PublicationInputs, bool, error) {
	var input PublicationInputs
	valid := false
	// Input loading is an observation, not permission to install. Use a single
	// coherent snapshot for the frozen inputs and their supporting authorities.
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := checkProviderTagDeliveryAuthority(ctx, tx, guard, true); err != nil {
			return err
		}
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, "read publication preparation inputs", true)
		if err != nil || snapshot == nil || snapshot.Attempt.Phase != "preparing" || snapshot.Operation.Stage != "preparing" {
			return err
		}
		attempt := &snapshot.Attempt
		decoded, err := publicationExecutionInputs(attempt)
		if err != nil {
			return fmt.Errorf("read publication preparation inputs: decode frozen inputs: %w", err)
		}
		if !decoded.SupportsExecution() && !validProviderTagRewrite(decoded) && !validSourceRepublishPreparation(decoded) && (!manualLyricsFLAC || !validManualLyricsRewrite(decoded)) {
			return fmt.Errorf("read publication preparation inputs: frozen publication contract is admitted but not executable")
		}
		if attempt.ManualRewriteStart != nil {
			// Use the worker-start projection only if it still matches
			// CURRENT in this snapshot. Install revalidates it before renaming.
			current, live, err := currentManualRewriteInputs(ctx, tx, attempt, decoded)
			if err != nil || !live || !sameJSONValue(mustPublicationJSON(current), mustPublicationJSON(decoded)) {
				return err
			}
			input, valid = decoded, true
			return nil
		}
		if validSourceRepublishPreparation(decoded) {
			if attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != decoded.SourceRepublish.Current.Generation {
				return nil
			}
			var current TrackPublication
			if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read source-republish preparation CURRENT: %w", err)
			}
			var authority PositionSourceAuthority
			if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read source-republish preparation authority: %w", err)
			}
			if !sourceRepublishCurrent(current, authority, decoded, guard.Epoch) {
				return nil
			}
			lyricsCurrent, err := validatePublicationLyricsCurrentAuthority(ctx, tx, attempt.PositionID,
				decoded.SourceRepublish.LyricsAuthority.ExpectedMetadataRevision, decoded.SourceRepublish.LyricsAuthority.Desired)
			if err != nil {
				return fmt.Errorf("read source-republish preparation lyrics authority: %w", err)
			}
			if !lyricsCurrent {
				return nil
			}
			coverCurrent, err := readSourceRepublishPreparationCoverAuthority(ctx, tx, attempt.PositionID, decoded.SourceRepublish.Cover)
			if err != nil {
				return fmt.Errorf("read source-republish preparation cover authority: %w", err)
			}
			if !coverCurrent {
				return nil
			}
		}
		if decoded.AutomaticLyricsRetry != nil {
			fresh, err := validateAutomaticLyricsRetryCurrentAuthority(ctx, tx, attempt, decoded)
			if err != nil || !fresh {
				return err
			}
		}
		if decoded.ProviderTags != nil {
			var current TrackPublication
			if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read provider-tag preparation CURRENT: %w", err)
			}
			if !providerTagCurrent(current, decoded, guard.Epoch) {
				return nil
			}
		}
		if decoded.AudioUpgrade != nil {
			if attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != decoded.AudioUpgrade.Current.Generation {
				return nil
			}
			var current TrackPublication
			if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read publication preparation inputs: read audio upgrade CURRENT: %w", err)
			}
			var authority PositionSourceAuthority
			if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read publication preparation inputs: read audio upgrade authority: %w", err)
			}
			if !automaticAudioUpgradeCurrent(current, authority, decoded, guard.Epoch) {
				return nil
			}
			if receipt := publicationReceiptTrackSourceID(decoded); attempt.PreparedCandidate != nil && receipt != nil {
				// Loading a prepared candidate is not permission to rename.
				// Defer live source validation until it is known whether this
				// delivery will install or only settle a completed rename.
				if err := validateReceiptPublicationHoldPin(ctx, tx, guard, *decoded.Audio, *receipt); err != nil {
					return err
				}
			} else if err := validateReceiptPublicationDeliverySource(ctx, tx, guard, decoded); err != nil {
				return err
			}
		}
		if manualLyricsFLAC {
			if !validManualLyricsRewrite(decoded) || attempt.IntentKind != "rewrite" || attempt.Epoch != guard.Epoch || attempt.CandidateGeneration != guard.CandidateGeneration || attempt.PositionID != guard.ExpectedPositionID {
				return nil
			}
			var current TrackPublication
			if err := tx.NewSelect().Model(&current).Where("position_id=?", guard.ExpectedPositionID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read publication preparation inputs: read current publication: %w", err)
			}
			if !manualLyricsRewriteMatchesCurrent(current, guard.Epoch, *decoded.Rewrite) {
				return nil
			}
			if err := checkPublicationRewriteNamespace(ctx, tx, attempt, decoded.Rewrite.RelativePath); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read publication preparation inputs: validate rewrite namespace: %w", err)
			}
		}
		input, valid = decoded, true
		return nil
	})
	if err != nil {
		return PublicationInputs{}, false, err
	}
	if !valid {
		return PublicationInputs{}, false, nil
	}
	if err := input.Validate(); err != nil {
		return PublicationInputs{}, false, errors.New("read publication preparation inputs: frozen inputs are invalid")
	}
	return input.Clone(), true, nil
}

func readSourceRepublishPreparationCoverAuthority(ctx context.Context, tx bun.Tx, positionID uuid.UUID, frozen PublicationRepublishCover) (bool, error) {
	var releaseID uuid.UUID
	err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, positionID).Scan(ctx, &releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || releaseID != frozen.ReleaseID {
		return false, err
	}
	cover, err := readReleaseCover(ctx, tx, releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		// An absent row means the implicit default, not a row to materialize.
		cover, err = ReleaseCover{ReleaseID: releaseID, Revision: 1, Mode: "automatic"}, nil
	}
	return err == nil && sourceRepublishCoverAuthorityMatches(frozen, cover), err
}

func validManualLyricsRewrite(input PublicationInputs) bool {
	if input.Rewrite == nil {
		return false
	}
	facts := input.Rewrite.AudioFacts
	containerCodec := facts.Container == publication.AudioContainerFLAC && facts.Codec == "flac" ||
		facts.Container == publication.AudioContainerMKA && facts.Codec == "mp3"
	return input.Version == PublicationInputsVersion && input.QualityPolicyVersion == publication.QualityPolicyVersion &&
		input.IntentKind == "rewrite" && input.Rewrite != nil && input.ManualLyrics != nil && input.Audio == nil &&
		input.Format == publication.AudioFormatSource && containerCodec && facts.SupportedSourceContainer && input.Rewrite.Ownership.SHA256 != ""
}

func manualLyricsRewriteMatchesCurrent(current TrackPublication, epoch uuid.UUID, rewrite PublicationRewriteInput) bool {
	if !publicationRewriteMatchesCurrent(current, epoch, rewrite) {
		return false
	}
	if rewrite.AudioFacts.Container != publication.AudioContainerMKA {
		return true
	}
	assets, err := DecodePublicationAssetOutcomes(current.ActualAssets)
	return err == nil && assets.Cover.State == PublicationAssetAbsent
}
