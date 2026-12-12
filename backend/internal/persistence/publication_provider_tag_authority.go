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
	"github.com/uptrace/bun"
)

func validatePublicationProviderTagAuthorityTx(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, input PublicationInputs) error {
	if !validProviderTagRewrite(input) {
		return fmt.Errorf("validate provider-tag authority: invalid frozen contract: %w", ErrPublicationAdmissionConflict)
	}
	provider := input.ProviderTags
	var snapshot *PublicationProviderTagContext
	if err := readPublicationProviderTagContextForPositionTx(ctx, tx, releaseID, positionID, provider.Endpoint, provider.ConfigurationIdentity, true, &snapshot); err != nil {
		return fmt.Errorf("validate provider-tag authority: read accepted context: %w", err)
	}
	protection, err := BuildPublicationProviderTagProtection(snapshot)
	if err != nil {
		return fmt.Errorf("validate provider-tag authority: read protection: %w", err)
	}
	snapshot.OutputContainer = provider.Current.AudioFacts.Container
	project := BuildPublicationProviderCanonicalTagProjection
	if provider.Refresh != nil {
		project = BuildMusicBrainzRefreshTagProjection
	}
	projection, err := project(*snapshot)
	if err != nil {
		return fmt.Errorf("validate provider-tag authority: project accepted fields: %w", err)
	}
	if snapshot.Source.ID != provider.ProviderSourceID {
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
	// A refresh covers only the keys proved by the accepted change. An empty
	// list relinquishes the previous value; an omitted key has no authority.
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

// lockProviderTagDeliveryAuthority acquires the provider/owner lock prefix before
// normal publication-domain locks. The unlocked selector grants no delivery
// authority: callers subsequently re-read and validate the complete claim.
func lockProviderTagDeliveryAuthority(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) error {
	return lockProviderTagDeliveryAuthorityForLoad(ctx, tx, guard, false)
}

func lockProviderTagDeliveryAuthorityForLoad(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, allowPreparedRefresh bool) error {
	var selector struct {
		Frozen      string    `bun:"frozen"`
		ReleaseID   uuid.UUID `bun:"release_id,type:uuid"`
		HasPrepared bool      `bun:"has_prepared"`
	}
	err := tx.NewRaw(`SELECT COALESCE(attempt.execution_start->'inputs',attempt.frozen_inputs)::text AS frozen, position.release_id,
		attempt.prepared_candidate IS NOT NULL AS has_prepared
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
	input, err := DecodePublicationInputs([]byte(selector.Frozen))
	if err != nil {
		return fmt.Errorf("read provider-tag delivery contract: %w", err)
	}
	if input.ProviderTags == nil {
		return nil
	}
	if allowPreparedRefresh && input.ProviderTags.Refresh != nil && selector.HasPrepared {
		// Loading a retained candidate does not grant filesystem authority.
		// Install checks live provider data just before a new rename, or
		// proves settlement of the exact native rename already performed.
		return nil
	}
	return validatePublicationProviderTagAuthorityTx(ctx, tx, selector.ReleaseID, guard.ExpectedPositionID, input)
}
