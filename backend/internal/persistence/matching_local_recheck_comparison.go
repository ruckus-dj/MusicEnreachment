package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"
)

// CompareMatchingLocalRecheck serializes the pure comparison for one due
// obligation. A crash rolls back admission. A returned calculation error must
// commit before River learns of it, even when the worker deadline expired.
// Application runs separately with its existing authority and freshness fences.
func (repository *IncomingMatchCandidateRepository) CompareMatchingLocalRecheck(
	ctx context.Context, target MatchingLocalRecheckTarget, evidence []MatchingProviderLayoutEvidence, key string, compare func() error,
) (bool, error) {
	var calculated bool
	var failure error
	// Keep the transaction alive just long enough to finish recording a
	// timed-out score. Admission and the calculation use the worker context.
	const grace = 5 * time.Second
	lifetime, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	disarm := context.AfterFunc(ctx, func() { time.AfterFunc(grace, stop) })
	defer disarm()
	err := repository.db.RunInTx(lifetime, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(_ context.Context, tx bun.Tx) error {
		// Follow the same provider-before-obligation lock order as apply.
		if err := validateMatchingLocalRecheckEvidenceTx(ctx, tx, evidence); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) {
				return nil
			}
			return err
		}
		stage := evidence[0]
		source := AutomaticFallbackProviderSource{ID: stage.ProviderSourceID, ProviderID: stage.ProviderID,
			Endpoint: stage.Endpoint, ConfigurationIdentity: stage.ConfigurationIdentity}
		current, handoff, err := readMatchingLocalRecheckHandoffTx(ctx, tx, target.ID, target.Next, source, true)
		if err != nil || current == nil || handoff == nil || handoff.ID != target.HandoffID || handoff.Failure != "" ||
			!current.MusicBrainzPreferred || current.Threshold != target.Threshold ||
			current.CaptureDigest != target.CaptureDigest || current.LocalDigest != target.LocalDigest ||
			!slices.Equal(current.Assignments, target.Assignments) {
			return err
		}
		if current.HasFailedComparisons {
			var failed bool
			err = tx.NewRaw(`SELECT jsonb_exists(failed_comparisons, ?) FROM matching_local_recheck
				WHERE id=?`, key, target.ID).Scan(ctx, &failed)
			if err != nil || failed {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		calculated = true
		comparisonErr := compare()
		if comparisonErr == ErrEditionInterrupted && ctx.Err() == context.Canceled {
			return comparisonErr
		}
		failure = comparisonErr
		if failure == nil {
			return ctx.Err()
		}
		finish, cancel := context.WithTimeout(lifetime, grace)
		defer cancel()
		var recorded bool
		err = tx.NewRaw(`UPDATE matching_local_recheck
			SET failed_comparisons=failed_comparisons || jsonb_build_object(?::text, ?::uuid)
			WHERE id=? AND state='waiting' AND next_recheck_at=?
			  AND EXISTS (SELECT 1 FROM matching_local_recheck_handoff
				WHERE recheck_id=? AND id=? AND due_at=? AND failure='')
			RETURNING true`, key, target.HandoffID, target.ID, target.Next,
			target.ID, target.HandoffID, target.Next).Scan(finish, &recorded)
		if err != nil {
			return fmt.Errorf("record failed Local matching comparison: %w", err)
		}
		return nil
	})
	if failure != nil && err != nil {
		return calculated, errors.Join(failure, fmt.Errorf("comparison outcome uncertain for Local recheck %s (%s): %w", target.ID, key, err))
	}
	return calculated, errors.Join(failure, err)
}
