package persistence

import (
	"context"
	"database/sql"
	"errors"
	"maps"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// The caller holds the group and generation locks through Local admission.
func validateCatalogMusicBrainzMiss(ctx context.Context, tx bun.Tx, groupID uuid.UUID, runID uuid.UUID) error {
	header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errInvalidMatchingResultKind) {
		return ErrIncomingMatchConflict
	}
	if err != nil {
		return err
	}
	if runID == uuid.Nil || header.TargetRunID != runID || header.MatchingAuthorityMode != "automatic" {
		return ErrIncomingMatchConflict
	}
	outcome, err := decodeMatchingApplyOutcome(header.EvaluationEvidence)
	if err != nil || outcome.GroupID != groupID || outcome.Outcome != "infeasible" {
		return ErrIncomingMatchConflict
	}

	if header.CurrentFallbackInput != nil && header.CurrentFallbackInput.SelectedStageIndex != nil {
		return ErrIncomingMatchConflict
	}
	return lockCatalogMusicBrainzEvidence(ctx, tx, header)
}

func lockCatalogMusicBrainzEvidence(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader) error {
	// Discover all card keys before locking, just as for automatic apply.
	// A changed dependency set requires a retry in the original lock order.
	readCards := func() (map[graphIdentity]struct{}, error) {
		cards, err := catalogMusicBrainzCards(ctx, tx, header)
		var missing CurrentFallbackInputMissing
		if applyInputsUnavailable(err) || errors.As(err, &missing) || errors.Is(err, sql.ErrNoRows) {
			return nil, ErrIncomingMatchConflict
		}
		return cards, err
	}
	cards, err := readCards()
	if err != nil {
		return err
	}
	if err := lockMatchingCards(ctx, tx, header.ProviderSourceID, cards, true); err != nil {
		return err
	}
	current, err := readCards()
	if err != nil {
		return err
	}
	if !maps.Equal(cards, current) {
		return ErrIncomingMatchConflict
	}
	_, err = lockCurrentArtistEvaluationHeader(ctx, tx, header.GroupID, header.EvaluationRevision)
	return err
}

func catalogMusicBrainzCards(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader) (map[graphIdentity]struct{}, error) {
	switch header.ResultKind {
	case MatchingArtistCurrentResultKind:
		saved := header.CurrentArtistInput
		if saved == nil || !validMatchingReleaseIDs(saved.ReleaseIDs) || len(saved.ReleaseIDs) > MatchingReleaseShortlistLimit {
			return nil, ErrIncomingMatchConflict
		}
		live, err := readCurrentArtistCalculationInput(ctx, tx, header.TargetRunID, header.GroupID, saved.ReleaseIDs, true)
		if err != nil {
			return nil, err
		}
		if live.AuthorityRevision != header.MatchingAuthorityRevision || !artistDiagnosticWitnessMatches(live, header) {
			return nil, ErrIncomingMatchConflict
		}
		return applyCardKeys(live), nil
	case MatchingFallbackCurrentResultKind:
		saved := header.CurrentFallbackInput
		if saved == nil {
			return nil, ErrIncomingMatchConflict
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, header.TargetRunID)
		if err != nil {
			return nil, err
		}
		if route.GroupID != header.GroupID {
			return nil, ErrIncomingMatchConflict
		}
		// Each stage scores its entire accepted universe. The reader sorts
		// the IDs and recomputes the rank inputs and graph for the witness.
		live, err := readCurrentFallbackCalculationInputTx(ctx, tx, header.TargetRunID, route,
			func(_ int, _ []IncomingGroupingCapture, releases []catalogdb.MatchingRelease) ([]string, error) {
				ids := make([]string, len(releases))
				for i, release := range releases {
					ids[i] = release.ProviderKey
				}
				return ids, nil
			})
		if err != nil {
			return nil, err
		}
		source := live.Target.Projection.Source
		if live.Target.AuthorityRevision != header.MatchingAuthorityRevision ||
			source.ID != header.ProviderSourceID || source.ProviderID != header.ProviderID ||
			source.ConfigurationIdentity != header.ProviderConfigurationIdentity || source.Endpoint != header.ProviderEndpoint ||
			!currentFallbackWitnessMatches(live, *saved) {
			return nil, ErrIncomingMatchConflict
		}
		cards := make(map[graphIdentity]struct{})
		for _, stage := range live.Stages {
			maps.Copy(cards, applyCardKeys(stage.Target))
		}
		return cards, nil
	default:
		return nil, ErrIncomingMatchConflict
	}
}
