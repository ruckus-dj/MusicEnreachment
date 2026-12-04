package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type matchingLocalRecheckTerminalArgs struct {
	RecheckID             uuid.UUID `json:"recheck_id"`
	Due                   time.Time `json:"due"`
	DueAt                 time.Time `json:"due_at"`
	ConfigurationIdentity string    `json:"configuration_identity"`
	Target                struct {
		Threshold   string `json:"threshold"`
		LocalDigest string `json:"local_digest"`
	} `json:"target"`
}

// RecoverMatchingLocalRecheckForTerminalJob handles one exact River terminal
// notification. An obsolete provider configuration or comparison witness
// authorizes a fresh dispatch. Terminal errors with unchanged inputs remain
// terminal, rather than becoming an unbounded immediate retry loop.
func (repository *IncomingMatchCandidateRepository) RecoverMatchingLocalRecheckForTerminalJob(ctx context.Context, jobID int64) (bool, error) {
	if repository == nil || repository.db == nil || repository.riverInserter == nil || jobID < 1 {
		return false, errors.New("recover Local recheck terminal: repository, River client and job ID are required")
	}
	var job struct {
		Kind  string          `bun:"kind"`
		State string          `bun:"state"`
		Args  json.RawMessage `bun:"args"`
	}
	err := repository.db.NewRaw(`SELECT kind,state,args FROM river_job WHERE id=?`, jobID).Scan(ctx, &job)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recover Local recheck terminal: read job: %w", err)
	}
	if (job.Kind != MatchingLocalRecheckDueJobKind && job.Kind != MatchingLocalRecheckFetchJobKind &&
		job.Kind != MatchingLocalRecheckSettlementJobKind) ||
		(job.State != "completed" && job.State != "discarded" && job.State != "cancelled") {
		return false, nil
	}
	var args matchingLocalRecheckTerminalArgs
	if err := json.Unmarshal(job.Args, &args); err != nil {
		return false, fmt.Errorf("recover Local recheck terminal: decode job args: %w", err)
	}
	if job.Kind == MatchingLocalRecheckDueJobKind {
		// A due job has no frozen provider settings. Its terminal state alone
		// cannot establish a changed workflow or safely justify another attempt.
		return false, nil
	}
	if args.RecheckID == uuid.Nil || args.Due.IsZero() || args.ConfigurationIdentity == "" {
		return false, nil
	}

	inserted := false
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("recover Local recheck terminal: lock configuration: %w", err)
		}
		var due time.Time
		err := tx.NewRaw(`SELECT next_recheck_at FROM matching_local_recheck
			WHERE id=? AND state='waiting' AND next_recheck_at=? FOR UPDATE`, args.RecheckID, args.Due).Scan(ctx, &due)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("recover Local recheck terminal: lock obligation: %w", err)
		}
		var state string
		if err := tx.NewRaw(`SELECT state FROM river_job WHERE id=? AND kind=? AND args=?::jsonb FOR UPDATE`,
			jobID, job.Kind, string(job.Args)).Scan(ctx, &state); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("recover Local recheck terminal: lock job: %w", err)
		}
		if state != "completed" && state != "cancelled" && state != "discarded" {
			return nil
		}
		var identity string
		if err := tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting
			WHERE setting_name='musicbrainz_config_identity'),'')`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("recover Local recheck terminal: read configuration: %w", err)
		}
		if identity == args.ConfigurationIdentity {
			// A completed handoff can also have become stale when the comparison
			// inputs changed. A failed delivery is left terminal: it does not
			// prove that a witness mismatch was the reason for the failure.
			if state != "completed" || args.Target.Threshold == "" || args.Target.LocalDigest == "" {
				return nil
			}
			target, _, err := readMatchingLocalRecheckTarget(ctx, tx, args.RecheckID, false)
			if err != nil {
				return fmt.Errorf("recover Local recheck terminal: read comparison witness: %w", err)
			}
			if target == nil {
				return nil
			}
			threshold, err := CanonicalMatchingLayoutThreshold(target.Threshold)
			if err != nil {
				return fmt.Errorf("recover Local recheck terminal: canonicalize threshold: %w", err)
			}
			if threshold == args.Target.Threshold && target.LocalDigest == args.Target.LocalDigest {
				return nil
			}
		}
		var successor bool
		err = tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM river_job
			WHERE args->>'recheck_id'=? AND
			((kind=? AND (args->>'due_at')::timestamptz=?) OR
			 (kind IN (?,?) AND (args->>'due')::timestamptz=?))
			AND id<>? AND (id>? OR state IN (?)))`,
			args.RecheckID.String(), MatchingLocalRecheckDueJobKind, due,
			MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind, due,
			jobID, jobID, bun.List(matchingLocalRecheckActiveJobStates)).Scan(ctx, &successor)
		if err != nil {
			return fmt.Errorf("recover Local recheck terminal: check successor: %w", err)
		}
		if successor {
			return nil
		}
		if err := enqueueMatchingLocalRecheckDueTx(ctx, tx, repository.riverInserter, args.RecheckID, due); err != nil {
			return err
		}
		inserted = true
		return nil
	})
	return inserted && err == nil, err
}

// RecoverMatchingLocalRecheckTerminals closes notification gaps at startup.
// Each candidate is rechecked under the same exact fences as a live notice.
func (repository *IncomingMatchCandidateRepository) RecoverMatchingLocalRecheckTerminals(ctx context.Context, limit int) (int, error) {
	if repository == nil || repository.db == nil || repository.riverInserter == nil || limit < 1 || limit > 1000 {
		return 0, errors.New("recover Local recheck terminals: repository, River client and valid limit are required")
	}
	var ids []int64
	err := repository.db.NewRaw(`SELECT j.id FROM river_job j
		JOIN matching_local_recheck r ON j.args->>'recheck_id'=r.id::text
			AND (j.args->>'due')::timestamptz=r.next_recheck_at
		WHERE r.state='waiting' AND j.kind IN (?,?) AND j.state IN ('completed','cancelled','discarded')
			AND j.args->>'configuration_identity'<>COALESCE((SELECT setting_value FROM app_setting
				WHERE setting_name='musicbrainz_config_identity'),'')
			AND NOT EXISTS (SELECT 1 FROM river_job successor WHERE successor.id>j.id
				AND successor.args->>'recheck_id'=r.id::text
				AND ((successor.kind=? AND (successor.args->>'due_at')::timestamptz=r.next_recheck_at)
					OR (successor.kind IN (?,?) AND (successor.args->>'due')::timestamptz=r.next_recheck_at)))
		ORDER BY j.id LIMIT ?`, MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind,
		MatchingLocalRecheckDueJobKind, MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind, limit).Scan(ctx, &ids)
	if err != nil {
		return 0, fmt.Errorf("recover Local recheck terminals: list jobs: %w", err)
	}
	count := 0
	for _, id := range ids {
		inserted, err := repository.RecoverMatchingLocalRecheckForTerminalJob(ctx, id)
		if err != nil {
			return count, err
		}
		if inserted {
			count++
		}
	}
	return count, nil
}
