package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// CompareIncomingLocal serializes only this group. A generation or a different
// route to the same graph is not a new input. The history contains no payloads.
// A failed score is durable before any attempt to consume the delivery.
func (repository *IncomingMatchCandidateRepository) CompareIncomingLocal(ctx context.Context, groupID uuid.UUID, generation int64,
	key string, compare func() error,
) (bool, error) {
	if digest, err := hex.DecodeString(key); err != nil || len(digest) != sha256.Size || generation < 1 {
		return false, ErrIncomingMatchConflict
	}
	const grace = 5 * time.Second
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	defer stop()
	var failed bool
	var timer *time.Timer
	var failure error
	err := repository.db.RunInTx(lifetime, nil, func(_ context.Context, tx bun.Tx) error {
		err := tx.NewRaw(`SELECT jsonb_exists(failed_local_comparisons, ?)
			FROM incoming_matching_generation WHERE group_id=? AND requested_generation=? FOR UPDATE`,
			key, groupID, generation).Scan(ctx, &failed)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil || failed {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err = compare()
		if err == nil {
			return ctx.Err()
		}
		if err == ErrEditionInterrupted && ctx.Err() == context.Canceled {
			return err
		}
		failure = err
		finish, done := context.WithTimeout(lifetime, grace)
		defer done()
		timer = time.AfterFunc(grace, cancel)
		return tx.NewRaw(`UPDATE incoming_matching_generation
			SET failed_local_comparisons=failed_local_comparisons || jsonb_build_object(?::text,true)
			WHERE group_id=? AND requested_generation=? RETURNING true`, key, groupID, generation).Scan(finish, &failed)
	})
	if timer != nil {
		timer.Stop()
	}
	if failure != nil {
		if err != nil {
			return false, errors.Join(failure, fmt.Errorf("incoming Local comparison outcome uncertain: %w", err))
		}
		slog.ErrorContext(ctx, "Local comparison failed", "group_id", groupID, "digest", key, "error_type", fmt.Sprintf("%T", failure))
	}
	return failed, err
}

// LocalComparisonFailure is the single active witness, separate from the
// digest set. Store only identifiers and fences, never a copy of the graph.
type LocalComparisonFailure struct {
	Digest        string
	Changed       []uuid.UUID
	ChangedDigest string
	Unpublishable map[uuid.UUID]bool
	ShortlistIDs  []uuid.UUID
	Excluded      map[uuid.UUID]bool
	Ordinary      *LocalCatalogResult
}

func (f *LocalComparisonFailure) remember(batch *LocalEditionChanges) {
	f.Changed, f.ChangedDigest = batch.IDs, batch.Layouts.Digest
	f.Unpublishable, f.ShortlistIDs, f.Excluded = batch.Unpublishable, batch.ShortlistIDs, batch.Excluded
	f.Ordinary = batch.Ordinary
}

func (f *LocalComparisonFailure) validate(ctx context.Context, tx bun.Tx, groupID uuid.UUID) error {
	var recorded bool
	if err := tx.NewRaw(`SELECT jsonb_exists(failed_local_comparisons, ?) FROM incoming_matching_generation
		WHERE group_id=?`, f.Digest, groupID).Scan(ctx, &recorded); err != nil {
		return err
	}
	if !recorded {
		return ErrIncomingMatchConflict
	}
	batch := LocalEditionChanges{IDs: f.Changed, Unpublishable: f.Unpublishable,
		ShortlistIDs: f.ShortlistIDs, Excluded: f.Excluded, Ordinary: f.Ordinary}
	batch.Layouts.Digest = f.ChangedDigest
	return batch.validateInputs(ctx, tx)
}

// A lower-priority MusicBrainz result needs a current Local miss or a
// terminal failure on the current target. History alone grants no rights.
func (result LocalCatalogResult) validateBeforeMusicBrainz(ctx context.Context, tx bun.Tx, groupID uuid.UUID) error {
	if _, err := RecheckMatchingLayoutTargetTx(ctx, tx, groupID, result.LayoutTarget); err != nil {
		return err
	}
	if failure := result.Failure; failure != nil {
		if len(result.Evidence) != 0 || len(result.ReleaseIDs)+len(failure.Changed) == 0 {
			return ErrIncomingMatchConflict
		}
		if err := failure.validate(ctx, tx, groupID); err != nil {
			return err
		}
		if result.HeaderDigest == "" {
			if len(failure.Changed) == 0 {
				return ErrIncomingMatchConflict
			}
			return CheckCatalogEnabled(ctx, tx, "local")
		}
	}
	return ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, result.HeaderDigest, result.ReleaseIDs, result.LayoutDigest)
}
