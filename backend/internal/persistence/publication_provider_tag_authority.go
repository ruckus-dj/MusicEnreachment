package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func checkPublicationProviderTagAuthority(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, input PublicationInputs) error {
	if !validProviderTagRewrite(input) {
		return fmt.Errorf("validate provider-tag authority: invalid frozen contract: %w", ErrPublicationAdmissionConflict)
	}
	provider := input.ProviderTags
	var snapshot *PublicationProviderTagContext
	if err := readPublicationProviderTagContextForPositionTx(ctx, tx, releaseID, positionID, provider.Endpoint, provider.ConfigurationIdentity, &snapshot); err != nil {
		return fmt.Errorf("validate provider-tag authority: read accepted context: %w", err)
	}
	protection, err := BuildPublicationProviderTagProtection(snapshot)
	if err != nil {
		return fmt.Errorf("validate provider-tag authority: read protection: %w", err)
	}
	snapshot.OutputContainer = provider.Current.AudioFacts.Container
	var projection publication.ProviderCanonicalTagProjection
	switch {
	case provider.MatchingRecheckID != nil:
		projection, err = BuildMusicBrainzReconciliationProjection(*snapshot, provider.Current.Tags, true)
	case provider.Refresh != nil:
		projection, err = BuildMusicBrainzReconciliationProjection(*snapshot, provider.Current.Tags, provider.Refresh.CatalogSwitch)
	default:
		projection, err = BuildPublicationProviderCanonicalTagProjection(*snapshot)
	}
	if err != nil {
		return fmt.Errorf("validate provider-tag authority: project accepted fields: %w", err)
	}
	if snapshot.Source.ID != provider.ProviderSourceID ||
		provider.MetadataSource != (PublicationMetadataSource{}) && provider.MetadataSource != snapshot.MetadataSource() {
		return fmt.Errorf("validate provider-tag authority: accepted evidence or protection changed: %w", ErrPublicationAdmissionConflict)
	}
	if provider.ReleaseKey != "" && (snapshot.Release.ProviderKey != provider.ReleaseKey || snapshot.Position.ID.String() != provider.TrackKey) {
		return fmt.Errorf("validate provider-tag authority: accepted target binding changed: %w", ErrPublicationAdmissionConflict)
	}
	if provider.Refresh == nil {
		if snapshot.Digest != provider.AuthorityRevision ||
			!sameProviderNotices(projection.Notices, provider.Notices) ||
			!reflect.DeepEqual(protection.Keys, provider.ProtectedKeys) ||
			!reflect.DeepEqual(projection.Tags, provider.Patch) {
			return fmt.Errorf("validate provider-tag authority: accepted fields changed: %w", ErrPublicationAdmissionConflict)
		}
		return nil
	}
	refresh := provider.Refresh
	if refresh.ReleaseKey != snapshot.Release.ProviderKey || refresh.TrackKey != snapshot.Position.ID.String() {
		return fmt.Errorf("validate provider-tag authority: refreshed binding changed: %w", ErrPublicationAdmissionConflict)
	}
	genreArtistDigest, err := snapshot.RefreshGenreArtistDigest(provider.Patch)
	if err != nil {
		return err
	}
	if genreArtistDigest != refresh.GenreArtistDigest {
		return fmt.Errorf("validate provider-tag authority: refreshed genre owners changed: %w", ErrPublicationAdmissionConflict)
	}
	// The delta bounds both explicit refresh values and catalog switch clears.
	for key, values := range provider.Patch {
		accepted, present := projection.Tags[key]
		if !present || !slices.Equal(accepted, values) || slices.Contains(protection.Keys, key) ||
			slices.Contains(protection.Keys, "MUSICBRAINZ_PERFORMERID") && isMusicBrainzPerformerTag(key) {
			return fmt.Errorf("validate provider-tag authority: refreshed field is stale or protected: %w", ErrPublicationAdmissionConflict)
		}
	}
	if refresh.TargetRelativePath != input.Rewrite.RelativePath {
		var first *LibraryFirstPublicationContext
		if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, positionID, &first); err != nil {
			return fmt.Errorf("validate provider-tag authority: read current path facts: %w", err)
		}
		tokens := BuildMusicBrainzPublicationPathTokens(snapshot, first.PublicationPathTokens(), protection.Keys)
		for key, expected := range refresh.AfterPathTokens {
			if tokens[key] != expected {
				return fmt.Errorf("validate provider-tag authority: refreshed path token is stale or protected: %w", ErrPublicationAdmissionConflict)
			}
		}
	}
	return nil
}

func isMusicBrainzPerformerTag(key string) bool {
	return strings.HasPrefix(key, "PERFORMER:") || strings.HasPrefix(key, "MUSICBRAINZ_PERFORMERID:")
}

func sameProviderNotices(left, right []string) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == len(right)
	}
	return reflect.DeepEqual(left, right)
}

func readProviderTagDeliveryAuthority(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) error {
	return checkProviderTagDeliveryAuthority(ctx, tx, guard, false)
}

func checkProviderTagDeliveryAuthority(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, allowRetainedCandidateLoad bool) error {
	var selector struct {
		Effective          string     `bun:"effective"`
		MarkedAdmission    *string    `bun:"marked_admission"`
		ReleaseID          uuid.UUID  `bun:"release_id,type:uuid"`
		ExpectedGeneration *uuid.UUID `bun:"expected_generation,type:uuid"`
		HasPrepared        bool       `bun:"has_prepared"`
		HasNativeResult    bool       `bun:"has_native_result"`
	}
	err := tx.NewRaw(`SELECT COALESCE(attempt.execution_start->'inputs',attempt.frozen_inputs)::text AS effective,
		CASE WHEN jsonb_exists(attempt.frozen_inputs->'provider_tags','matching_recheck_id')
			THEN attempt.frozen_inputs::text END AS marked_admission,
		position.release_id, attempt.expected_generation, attempt.prepared_candidate IS NOT NULL AS has_prepared,
		COALESCE(jsonb_typeof(attempt.execution_start->'native_result')='object',false) AS has_native_result
		FROM track_publication_attempt attempt
		JOIN release_track position ON position.id=attempt.position_id
		WHERE attempt.operation_id=? AND attempt.position_id=? AND attempt.epoch=? AND attempt.candidate_generation=?`,
		guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration).Scan(ctx, &selector)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read provider-tag delivery selector: %w", err)
	}
	input, err := DecodePublicationInputs([]byte(selector.Effective))
	if err != nil {
		return fmt.Errorf("read provider-tag delivery contract: %w", err)
	}
	admitted := input
	if selector.MarkedAdmission != nil {
		if *selector.MarkedAdmission != selector.Effective {
			admitted, err = DecodePublicationInputs([]byte(*selector.MarkedAdmission))
			if err != nil {
				return fmt.Errorf("read admitted provider-tag delivery contract: %w", err)
			}
		}
		if matchingRecheckProviderTagMarker(admitted) == nil {
			return ErrPublicationAdmissionConflict
		}
	} else if matchingRecheckProviderTagMarker(input) != nil {
		// If execution_start is present, only the immutable admission can
		// identify a receipt. A marker introduced at worker start is invalid.
		return ErrPublicationAdmissionConflict
	}
	if input.ProviderTags == nil && selector.MarkedAdmission == nil {
		return nil
	}
	attempt := TrackPublicationAttempt{
		OperationID: guard.OperationID, PositionID: guard.ExpectedPositionID, Epoch: guard.Epoch,
		ExpectedGeneration: selector.ExpectedGeneration, CandidateGeneration: guard.CandidateGeneration,
	}
	// A retained candidate may already be installed. Loading only lets the
	// caller inspect it; a new rename must obtain fresh authority at Begin.
	inspectRetained := allowRetainedCandidateLoad && (selector.HasPrepared || selector.HasNativeResult)
	if receipt, err := validateMatchingRecheckProviderTagAuthority(
		ctx, tx, &attempt, selector.ReleaseID, admitted, input, nil, !inspectRetained,
	); receipt || err != nil {
		return err
	}
	if allowRetainedCandidateLoad && input.ProviderTags.Refresh != nil && selector.HasPrepared {
		// Loading a retained candidate does not grant filesystem authority.
		// Install checks live provider data just before a new rename, or
		// proves settlement of the exact native rename already performed.
		return nil
	}
	if input.ProviderTags.localReview() {
		return checkLocalReviewAuthority(ctx, tx, selector.ReleaseID, guard.ExpectedPositionID, guard.Epoch, input, false)
	}
	return checkPublicationProviderTagAuthority(ctx, tx, selector.ReleaseID, guard.ExpectedPositionID, input)
}
