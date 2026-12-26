package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type MatchingLocalSuggestionInput struct {
	Captures  []IncomingGroupingCapture
	Release   catalogdb.MatchingRelease
	Threshold float64
}

// ReadMatchingLocalSuggestionInput also serves free files without a saved
// evaluation. A manual selection needs no automatic matching authority.
func (repository *IncomingMatchCandidateRepository) ReadMatchingLocalSuggestionInput(ctx context.Context, groupID, releaseID uuid.UUID) (MatchingLocalSuggestionInput, error) {
	var input MatchingLocalSuggestionInput
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var local bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT FROM provider_release WHERE id=? AND provider_id=?)`,
			releaseID, localProviderID).Scan(ctx, &local); err != nil {
			return fmt.Errorf("read Local suggestion release: %w", err)
		}
		if !local {
			return ErrMatchingLocalConflict
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
		if err != nil {
			return err
		}
		input.Captures, err = readActiveReviewCaptures(ctx, tx, activity)
		if err != nil || len(input.Captures) == 0 {
			return err
		}
		snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, []uuid.UUID{releaseID})
		if err != nil {
			return err
		}
		input.Release = snapshot.Releases[0]
		threshold, err := readMatchingLayoutPairThreshold(ctx, tx, false)
		if err != nil {
			return err
		}
		input.Threshold, err = parseMatchingLayoutPairThreshold(threshold)
		return err
	})
	return input, err
}
