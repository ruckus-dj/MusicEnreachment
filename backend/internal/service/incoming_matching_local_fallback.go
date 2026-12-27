package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type incomingMatchingOutageFallbackRepository interface {
	ResumeScheduledLocal(context.Context, uuid.UUID, int64, uuid.UUID) error
	ReadLocalEditionChanges(context.Context, uuid.UUID, int64, bool) (*persistence.LocalEditionChanges, error)
	UnpublishableLocalEditions(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error)
	LocalEditionFinalists(context.Context, []uuid.UUID) (catalogdb.MatchingLocalSelection, error)
	ResolveCatalogSelection(context.Context, uuid.UUID, int64) error
	ReadCatalogPolicies(context.Context) ([]persistence.CatalogPolicy, error)
	ReadLocalCatalogResult(context.Context, uuid.UUID, int64, json.RawMessage) (persistence.LocalCatalogResult, error)
	SaveLocalCatalogResult(context.Context, uuid.UUID, int64, persistence.LocalCatalogResult) error
	CurrentMatchingMusicBrainzOutageFallback(context.Context, uuid.UUID, int64) (uuid.UUID, error)
	CaptureMatchingLayoutTarget(context.Context, uuid.UUID) (persistence.MatchingLayoutTarget, error)
	ApplyAutomaticLocalFallback(context.Context, persistence.AutomaticLocalFallbackCommit) (persistence.AutomaticLocalFallbackResult, error)
	SettleAutomaticLocalFallbackManual(context.Context, persistence.AutomaticLocalFallbackSettlement) error
}

// incomingMatchingLocalLayoutCalculator is the shared whole-layout calculation
// over the read-only Local catalog. It never writes or grants authority.
type incomingMatchingLocalLayoutCalculator interface {
	CalculateLayout(context.Context, []persistence.IncomingGroupingCapture, float64) (MatchingLocalLayoutStage, error)
}

// WithLocalFallback registers Local search and its fenced publication path.
func (service *IncomingMatchingReconciliation) WithLocalFallback(repository incomingMatchingOutageFallbackRepository, calculator incomingMatchingLocalLayoutCalculator) *IncomingMatchingReconciliation {
	service.localFallback = repository
	service.localCatalog = calculator
	return service
}

// A proved terminal outage also needs the durable source hold for M18.
func (service *IncomingMatchingReconciliation) settleLocalSearch(ctx context.Context, groupID uuid.UUID, requestedGeneration int64, outageRunID uuid.UUID, local persistence.LocalCatalogResult, state MatchingGroupDecision) error {
	if state == MatchingDecisionSelected {
		intent, err := local.LocalIntent(groupID)
		if err != nil {
			return err
		}
		_, err = service.localFallback.ApplyAutomaticLocalFallback(ctx, persistence.AutomaticLocalFallbackCommit{
			GroupID:                   groupID,
			OutageRunID:               outageRunID,
			Changes:                   local.Changes,
			ObservedRequestGeneration: requestedGeneration,
			ProviderReleaseID:         intent.ProviderReleaseID,
			Assignments:               intent.Assignments,
			LayoutTarget:              local.LayoutTarget,
			HeaderDigest:              local.HeaderDigest,
			ReleaseIDs:                local.ReleaseIDs,
			LayoutDigest:              local.LayoutDigest,
		})
		if err == nil {
			return nil
		}
		if !errors.Is(err, persistence.ErrMatchingAlbumReview) && !errors.Is(err, persistence.ErrMatchingManualProtection) {
			return fmt.Errorf("apply automatic Local fallback for group %s: %w", groupID, err)
		}
	} else if state != MatchingDecisionReview {
		return ErrIncomingMatchingReconciliationDeferred
	}
	// Keep the original outcome. A protected selection or an indeterminate
	// layout also goes to review, but neither proves a catalog miss.
	return service.localFallback.SettleAutomaticLocalFallbackManual(ctx, persistence.AutomaticLocalFallbackSettlement{
		GroupID:                   groupID,
		OutageRunID:               outageRunID,
		Changes:                   local.Changes,
		ObservedRequestGeneration: requestedGeneration,
		Evidence:                  local.Evidence,
		LayoutTarget:              local.LayoutTarget,
		HeaderDigest:              local.HeaderDigest,
		ReleaseIDs:                local.ReleaseIDs,
		LayoutDigest:              local.LayoutDigest,
	})
}
