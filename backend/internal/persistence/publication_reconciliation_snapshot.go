package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// PublicationReconciliationSnapshot is a detached plan for one exact pending
// generation, not authority to admit work or acknowledge it.
type PublicationReconciliationSnapshot struct {
	PublicationReconciliationContext
	LocalReview     bool
	ProviderDelta   *PublicationMusicBrainzDelta
	MusicBrainz     settings.MusicBrainzConfig
	CurrentDecision PublicationReconciliationDecision
	// A provider delta takes priority over an unusable audio/no-op decision.
	CurrentDecisionErr error
}

func (repository *SetupManagerRepository) ReadPublicationReconciliationSnapshot(
	ctx context.Context, guard PendingPublicationUpdate,
) (*PublicationReconciliationSnapshot, error) {
	ready, err := repository.retireSupersededPublicationRefresh(ctx, guard)
	if err != nil || !ready {
		return nil, err
	}
	var snapshot *PublicationReconciliationSnapshot
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		snapshot, err = readPublicationReconciliationSnapshotTx(ctx, tx, guard)
		return err
	})
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

func readPublicationReconciliationSnapshotTx(
	ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate,
) (*PublicationReconciliationSnapshot, error) {
	facts, err := readPublicationReconciliationContextTx(ctx, tx, guard)
	if err != nil || facts == nil {
		return nil, err
	}
	snapshot := &PublicationReconciliationSnapshot{PublicationReconciliationContext: *facts}
	if !facts.HasCurrentPublication {
		return snapshot, nil
	}
	snapshot.LocalReview, err = hasLocalReviewScope(ctx, tx, guard.PositionID, guard.OutputEpoch)
	if err != nil {
		return nil, err
	}
	if snapshot.LocalReview {
		// A newer position or album pin takes precedence over this older request.
		choice, err := readMetadataEdition(ctx, tx, facts.ReleaseID, guard.PositionID)
		if err != nil {
			return nil, err
		}
		snapshot.LocalReview = choice.Code == "local"
	}
	if !snapshot.LocalReview {
		snapshot.ProviderDelta, err = readPublicationMusicBrainzDeltaForGeneration(ctx, tx, guard)
		if err != nil {
			return nil, fmt.Errorf("read publication reconciliation provider delta: %w", err)
		}
	}
	snapshot.CurrentDecision, err = evaluatePublicationReconciliationCurrentTx(ctx, tx, facts.ReleaseID, guard)
	if err != nil {
		decisionErr := fmt.Errorf("evaluate current publication reconciliation: %w", err)
		// Incomplete or incompatible quality facts can block the fallback but
		// not a higher-priority provider rewrite. SQL failures abort the read.
		unavailable := errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrPublicationAdmissionConflict) ||
			errors.Is(err, errInvalidPublicationReconciliationFormat)
		if !unavailable || (!snapshot.LocalReview && snapshot.ProviderDelta == nil) {
			return nil, decisionErr
		}
		snapshot.CurrentDecisionErr = decisionErr
	}
	if snapshot.LocalReview || snapshot.ProviderDelta == nil && snapshot.CurrentDecision.Action == BindingCheckedWithoutAutomaticAction {
		return snapshot, nil
	}
	values, err := readMusicBrainzConfigValues(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz configuration for publication reconciliation: %w", err)
	}
	snapshot.MusicBrainz, err = settings.ParseMusicBrainzConfigValues(values)
	if err != nil {
		return nil, fmt.Errorf("validate MusicBrainz configuration for publication reconciliation: %w", err)
	}
	return snapshot, nil
}
