package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrLateLocalTargetChanged means the admitted inputs no longer describe
// the group after MusicBrainz applied. Retrying that same snapshot cannot help.
var ErrLateLocalTargetChanged = fmt.Errorf("late Local target changed: %w", ErrIncomingMatchConflict)

type LocalCatalogResult struct {
	Failure      *LocalComparisonFailure `json:"failure,omitempty"`
	OutageRunID  *uuid.UUID              `json:"outage_run_id,omitempty"`
	Changes      *LocalEditionChanges    `json:"-"`
	LayoutTarget json.RawMessage         `json:"layout_target"`
	Evidence     json.RawMessage         `json:"evidence,omitempty"`
	HeaderDigest string                  `json:"header_digest"`
	ReleaseIDs   []uuid.UUID             `json:"release_ids"`
	LayoutDigest string                  `json:"layout_digest"`
}

// Even unrelated groups validate against the same Local provider row. Wait
// before borrowing a connection and keep the slot through commit or rollback.
// Other repositories and writers still require the PostgreSQL NOWAIT fences.
func (repository *IncomingMatchCandidateRepository) acquireLocalResult(ctx context.Context) error {
	select {
	case repository.localResultGate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			repository.releaseLocalResult()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (repository *IncomingMatchCandidateRepository) releaseLocalResult() {
	<-repository.localResultGate
}

// SaveLocalCatalogResult records evidence without selecting an edition or acknowledging the request.
func (repository *IncomingMatchCandidateRepository) SaveLocalCatalogResult(
	ctx context.Context, groupID uuid.UUID, generation int64, result LocalCatalogResult,
) error {
	if result.Failure != nil && len(result.Evidence) != 0 {
		return ErrIncomingMatchConflict
	}
	if err := repository.acquireLocalResult(ctx); err != nil {
		return err
	}
	defer repository.releaseLocalResult()
	if result.Changes != nil {
		return repository.commitLocalEditionChanges(ctx, groupID, generation, result)
	}
	var unique bool
	if result.Failure == nil {
		outcome, err := decodeMatchingApplyOutcome(result.Evidence)
		if err != nil || outcome.GroupID != groupID {
			return ErrIncomingMatchConflict
		}
		unique = outcome.Outcome == "unique"
	}
	var guard localProviderGuard
	err := runEditionTx(ctx, repository.db, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(tx bun.Tx, attempt *editionAttempt) error {
		// A concurrent MB apply can turn this delivery into a binding write.
		// Take the output and source fences before serializing on generation.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
			return err
		}
		secondaryCtx := ctx
		if unique {
			var err error
			secondaryCtx, err = attempt.beginSecondary(ctx, tx, groupID, "local")
			if err != nil {
				return err
			}
		}
		if err := writeLocalCatalogResult(ctx, tx, groupID, generation, result); err != nil {
			return err
		}
		// The generation row serializes deliveries. A stale catalog snapshot
		// must roll back even when another delivery has not acknowledged yet.
		receipt, err := readCatalogApplyReceipt(ctx, tx, groupID, generation)
		if err != nil {
			return err
		}
		var encoded []byte
		if receipt.Code == "musicbrainz" {
			if err := lockPublishedCatalog(ctx, tx, PublishedSearchArgs{Code: "local"}, nil); err != nil {
				return err
			}
			late, err := lateCatalogTarget(ctx, tx, groupID, uuid.Nil, "musicbrainz", true)
			if err != nil {
				return err
			}
			encoded = late.Evidence
		} else {
			current, _, err := readMatchingLayoutTarget(ctx, tx, groupID, nil, false)
			if err != nil {
				return err
			}
			encoded, err = json.Marshal(current)
			if err != nil {
				return err
			}
		}
		if !matchingJSONEqual(encoded, result.LayoutTarget) {
			return ErrIncomingMatchConflict
		}
		if err := guard.validate(ctx, tx, result); err != nil {
			return err
		}
		if result.Failure != nil {
			return result.Failure.validate(ctx, tx, groupID)
		}
		return receipt.linkLocal(secondaryCtx, tx, groupID, result, repository.secondaryScorer)
	})
	guard.log(ctx, "save", err)
	return err
}

// ReadLocalCatalogResult resumes a delivery interrupted between save and ACK.
// Only the global grouping revision can change without changing this group's inputs.
func (repository *IncomingMatchCandidateRepository) ReadLocalCatalogResult(
	ctx context.Context, groupID uuid.UUID, generation int64, target json.RawMessage,
) (LocalCatalogResult, error) {
	if err := repository.acquireLocalResult(ctx); err != nil {
		return LocalCatalogResult{}, err
	}
	defer repository.releaseLocalResult()
	var result LocalCatalogResult
	var guard localProviderGuard
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var raw string
		var exact bool
		// A stale delivery can still hold a snapshot from before another
		// worker acknowledged the group. Only a pending request may miss.
		err := tx.NewRaw(`SELECT CASE WHEN local_catalog_result->>'generation'=requested_generation::text
			AND CASE WHEN saved=current_target THEN true
				WHEN jsonb_typeof(saved->'grouping_revision')='number'
					AND jsonb_typeof(current_target->'grouping_revision')='number'
					AND saved->'policy_version'=to_jsonb(?::int)
				THEN saved-'grouping_revision'=current_target-'grouping_revision' ELSE false END
			THEN local_catalog_result::text ELSE '' END, COALESCE(saved=current_target,false)
			FROM incoming_matching_generation
			CROSS JOIN LATERAL (SELECT local_catalog_result->'layout_target' AS saved, ?::jsonb AS current_target) targets
			WHERE group_id=? AND requested_generation=? AND reconciled_generation<requested_generation`,
			MatchingDecisionVersion, string(target), groupID, generation).Scan(ctx, &raw, &exact)
		if err != nil || raw == "" {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			return fmt.Errorf("decode Local catalog result: %w", err)
		}
		if result.Failure != nil {
			// Rebuild the graph before consulting the history. A changed
			// target may be eligible even within the same generation.
			result = LocalCatalogResult{}
			return nil
		}
		if !exact {
			// Reuse only calculator evidence. Selection still locks authority and
			// rechecks the original target before applying its unchanged decision.
			for _, evidence := range []json.RawMessage{result.LayoutTarget, target} {
				if _, _, err := DecodeMatchingLayoutTarget(evidence, groupID); err != nil {
					return ErrIncomingMatchConflict
				}
			}
		}
		return guard.validate(ctx, tx, result)
	})
	guard.log(ctx, "read", err)
	if errors.Is(err, sql.ErrNoRows) {
		return LocalCatalogResult{}, ErrIncomingMatchConflict
	}
	if errors.Is(err, ErrIncomingMatchConflict) {
		return LocalCatalogResult{}, nil
	}
	if err != nil {
		return LocalCatalogResult{}, err
	}
	return result, nil
}

// A winner's own links hide the original files from new searches. Only the
// other branch of the same admitted run may finish on the frozen membership.
// This supplies evidence for scoring, never authority to apply assignments.
func lateCatalogEvidence(ctx context.Context, tx bun.Tx, groupID, runID uuid.UUID, winner string) (json.RawMessage, error) {
	var raw string
	err := tx.NewRaw(`SELECT (a.intent->'layout_target')::text
		FROM incoming_matching_generation g
		JOIN matching_run_target t ON t.group_id=g.group_id AND t.run_id=g.current_run_id
			AND t.reconciliation_generation=g.requested_generation AND t.target_generation=g.high_water
		JOIN matching_run r ON r.id=t.run_id AND r.quiesced_at IS NULL
		JOIN matching_acquisition a ON a.run_id=r.id
		WHERE g.group_id=? AND (?::uuid=?::uuid OR r.id=?)
			AND g.catalog_apply_receipt->>'generation'=g.requested_generation::text
			AND g.catalog_apply_receipt->>'code'=?
			AND ((?='local' AND r.state IN ('queued','running','waiting_provider','waiting_policy'))
				OR (?='musicbrainz' AND g.reconciled_generation<g.requested_generation))
			AND jsonb_typeof(a.intent->'layout_target')='object'`,
		groupID, runID, uuid.Nil, runID, winner, winner, winner).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrIncomingMatchingTargetInactive
	}
	return json.RawMessage(raw), err
}

func lateCatalogTarget(ctx context.Context, tx bun.Tx, groupID, runID uuid.UUID, winner string, lock bool) (MatchingLayoutTarget, error) {
	var target MatchingLayoutTarget
	var err error
	target.Evidence, err = lateCatalogEvidence(ctx, tx, groupID, runID, winner)
	if err != nil {
		return target, err
	}
	target.Captures, err = recheckMatchingLayoutTarget(ctx, tx, groupID, target.Evidence, lock)
	if winner == "musicbrainz" && errors.Is(err, ErrIncomingMatchConflict) && !errors.Is(err, ErrMatchingTargetNeedsRefresh) {
		return target, ErrLateLocalTargetChanged
	}
	if err != nil {
		return target, err
	}
	_, target.Threshold, err = DecodeMatchingLayoutTarget(target.Evidence, groupID)
	return target, err
}

func writeLocalCatalogResult(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation int64, result LocalCatalogResult) error {
	payload, err := json.Marshal(struct {
		Generation int64 `json:"generation"`
		LocalCatalogResult
	}{generation, result})
	if err != nil {
		return fmt.Errorf("encode Local catalog result: %w", err)
	}
	write, err := tx.NewRaw(`UPDATE incoming_matching_generation g
		SET local_catalog_result=?::jsonb
		WHERE g.group_id=? AND requested_generation=? AND (reconciled_generation<requested_generation OR ?)
		AND (pending_local_editions='{}'::jsonb OR catalog_apply_receipt->>'generation'=requested_generation::text)
		AND (catalog_apply_receipt->>'generation' IS DISTINCT FROM requested_generation::text
			OR local_catalog_result->>'generation' IS DISTINCT FROM requested_generation::text
			OR local_catalog_result=?::jsonb)`,
		string(payload), groupID, generation, result.Changes != nil && result.Changes.settled, string(payload)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("save Local catalog result: %w", err)
	}
	if n, err := write.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrIncomingMatchConflict
	}
	if result.Failure != nil {
		// Finish this reservation only. Failure never advances last_success_at.
		if result.Changes != nil && result.Changes.scheduled != uuid.Nil {
			_, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET delivery_id=NULL
				WHERE group_id=? AND code='local' AND generation=? AND delivery_id=?`,
				groupID, generation, result.Changes.scheduled)
			return err
		}
		return nil
	}
	if result.Changes == nil || !result.Changes.settled || result.Changes.scheduled != uuid.Nil {
		return catalogSearchSucceededTx(ctx, tx, groupID, "local", nil, nil, uuid.Nil)
	}
	return nil
}
