package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// One observed batch belongs to one generation. A different token for the
// same edition is a new write, even if its contents have since reverted.
type LocalEditionChanges struct {
	Unpublishable map[uuid.UUID]bool
	ShortlistIDs  []uuid.UUID
	Excluded      map[uuid.UUID]bool
	RefreshMiss   bool
	Ordinary      *LocalCatalogResult
	Layouts       catalogdb.MatchingLocalSelectionSnapshot
	IDs           []uuid.UUID
	scheduled     uuid.UUID
	settled       bool
	pending       string
	previous      string
	runID         *uuid.UUID
}

func (repository *IncomingMatchCandidateRepository) ReadLocalEditionChanges(ctx context.Context, groupID uuid.UUID, generation int64, settled bool) (*LocalEditionChanges, error) {
	batch := &LocalEditionChanges{settled: settled}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		// A full scheduled search also evaluates outstanding Local edits.
		// Neither obligation may wait for the other catalog to run first.
		err := tx.NewRaw(`SELECT m.pending_local_editions::text, COALESCE(m.local_catalog_result::text,'null'), m.current_run_id,
				COALESCE(s.delivery_id,?::uuid)
			FROM incoming_matching_generation m
			JOIN incoming_group g ON g.id=m.group_id
			LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
			LEFT JOIN catalog_search_schedule s ON ? AND s.group_id=m.group_id AND s.code='local'
				AND s.generation=m.requested_generation AND s.retry_after>now()
			WHERE m.group_id=? AND `+automaticMatchingRequestSQL+` AND m.requested_generation=? AND (m.requested_generation=m.reconciled_generation)=?
			AND (m.pending_local_editions<>'{}'::jsonb OR s.delivery_id IS NOT NULL)
			AND m.catalog_apply_receipt->>'generation' IS DISTINCT FROM m.requested_generation::text`,
			uuid.Nil, settled, groupID, generation, settled).Scan(ctx, &batch.pending, &batch.previous, &batch.runID, &batch.scheduled)
		if err != nil {
			return err
		}
		if err := CheckCatalogEnabled(ctx, tx, "local"); err != nil {
			return err
		}
		// A deleted edition is not a candidate. The original JSON still
		// participates in the CAS, including keys no longer in the catalog.
		if err := tx.NewRaw(`SELECT id FROM provider_release WHERE provider_id=?
			AND id IN (SELECT key::uuid FROM jsonb_object_keys(?::jsonb) AS key) ORDER BY id`,
			localProviderID, batch.pending).Scan(ctx, &batch.IDs); err != nil {
			return err
		}
		if batch.scheduled != uuid.Nil {
			batch.RefreshMiss = true
		} else if settled && batch.runID != nil {
			batch.RefreshMiss, err = needsCurrentLocalMiss(ctx, tx, groupID, generation, *batch.runID)
			if err != nil {
				return err
			}
		}
		if settled {
			var prior struct {
				Generation int64                   `json:"generation"`
				Failure    *LocalComparisonFailure `json:"failure"`
			}
			if err := json.Unmarshal([]byte(batch.previous), &prior); err != nil {
				return err
			}
			if prior.Generation == generation && prior.Failure != nil {
				batch.RefreshMiss = true
			}
		}
		if len(batch.IDs) != 0 {
			batch.Layouts, err = readMatchingLocalSelectionSnapshotTx(ctx, tx, batch.IDs)
			if err == nil {
				batch.Unpublishable, err = unpublishableLocalEditions(ctx, tx, batch.IDs, false)
			}
		}
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return batch, nil
}

// A changed edition can beat the normal shortlist even when it did not
// rank among its ten headers. Compare both winners with the same scorer.
func (repository *IncomingMatchCandidateRepository) LocalEditionFinalists(ctx context.Context, ids []uuid.UUID) (catalogdb.MatchingLocalSelection, error) {
	return NewMatchingLocalCatalogRepository(repository.db).ReadMatchingLocalSelection(ctx, func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		return ids, nil
	})
}

func scheduledLocalReconsideration(ctx context.Context, tx bun.Tx, groupID, runID uuid.UUID) (bool, error) {
	scheduled, err := scheduledMusicBrainzRun(ctx, tx, runID)
	if err != nil || !scheduled {
		return false, err
	}
	outage, err := currentMatchingMusicBrainzOutage(ctx, tx, groupID)
	return outage == runID, err
}

// A lower-priority MB publication validates the whole Local shortlist.
// Refresh that evidence if its run is still in flight or waiting to apply.
func needsCurrentLocalMiss(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation int64, runID uuid.UUID) (bool, error) {
	if resume, err := scheduledLocalReconsideration(ctx, tx, groupID, runID); err != nil || resume {
		return resume, err
	}
	policies, err := readCatalogPolicies(ctx, tx)
	if err != nil {
		return false, err
	}
	winner, _ := (currentMatchingPublication{outcome: "unique"}).catalogChoice(policies, CatalogOutcome{Outcome: "unique"})
	if winner != "local" {
		return false, nil
	}
	var current bool
	err = tx.NewRaw(`SELECT EXISTS (SELECT FROM matching_run_target t
		JOIN matching_run r ON r.id=t.run_id
		LEFT JOIN incoming_match_evaluation e ON e.group_id=t.group_id AND e.target_run_id=t.run_id
		WHERE t.group_id=? AND t.run_id=? AND t.reconciliation_generation=? AND r.quiesced_at IS NULL
		AND (r.state IN ('queued','running','waiting_provider','waiting_policy')
			OR e.evaluation_evidence->'evaluation_decision'->>'outcome'='unique'))`,
		groupID, runID, generation).Scan(ctx, &current)
	return current, err
}

// Roll back consumption without retrying a settled generation in a hot loop.
// A new publication, Local write or generation wakes reconciliation again.
var errAwaitCatalogEvidence = errors.New("await current catalog evidence")

func (repository *IncomingMatchCandidateRepository) commitLocalEditionChanges(ctx context.Context, groupID uuid.UUID, generation int64, result LocalCatalogResult) error {
	batch := result.Changes
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		locked, err := repository.lockCatalogSelection(ctx, tx, groupID, generation)
		if err != nil {
			return err
		}
		if batch.settled != (locked.ReconciledGeneration == generation) {
			return ErrIncomingMatchConflict
		}
		captures, err := RecheckMatchingLayoutTargetTx(ctx, tx, groupID, result.LayoutTarget)
		if err != nil {
			return err
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if err := requireAutomaticLocalFallbackActiveMembers(activity, matchingCaptureMembers(captures)); err != nil {
			return err
		}
		if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
			return err
		}
		if err := CheckCatalogEnabled(ctx, tx, "local"); err != nil {
			return err
		}
		if result.Failure != nil && result.HeaderDigest == "" && len(batch.IDs) == 0 {
			return ErrIncomingMatchConflict
		}
		if len(result.Evidence) != 0 || (result.Failure != nil && result.HeaderDigest != "") {
			if err := ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, result.HeaderDigest, result.ReleaseIDs, result.LayoutDigest); err != nil {
				return err
			}
		}
		if batch.scheduled != uuid.Nil {
			if err := lockCatalogSearchTx(ctx, tx, groupID, generation, "local", batch.scheduled); err != nil {
				return err
			}
		}
		if err := batch.consumeTx(ctx, tx, groupID); err != nil {
			return err
		}
		// Commit the delivery with the Local disposition, including a
		// superseding Local winner. On rollback neither is visible.
		if err := resumeLocalAppliesTx(ctx, tx, repository.riverInserter, groupID); err != nil {
			return err
		}
		if failure := result.Failure; failure != nil {
			failure.remember(batch)
			if err := failure.validate(ctx, tx, groupID); err != nil {
				return err
			}
		} else if len(result.Evidence) == 0 {
			if batch.runID != nil {
				refresh, err := needsCurrentLocalMiss(ctx, tx, groupID, generation, *batch.runID)
				if err != nil {
					return err
				}
				if refresh {
					return ErrIncomingMatchConflict
				}
			}
			return nil
		}
		if batch.settled && batch.scheduled == uuid.Nil {
			var previous struct {
				Generation int64 `json:"generation"`
				LocalCatalogResult
			}
			if err := json.Unmarshal([]byte(batch.previous), &previous); err != nil {
				return err
			}
			replaceable := previous.Failure != nil
			if !replaceable {
				replaceable, err = localCatalogMiss(groupID, previous.Evidence)
			}
			if err != nil || previous.Generation != generation {
				return errAwaitCatalogEvidence
			}
			if !replaceable {
				// An edit can supersede an unapplied saved winner between an
				// isolated outage and its wake. Never replace a review decision.
				if result.Failure != nil || batch.runID == nil || !batch.RefreshMiss {
					return errAwaitCatalogEvidence
				}
				if _, err := previous.LocalIntent(groupID); err != nil {
					return errAwaitCatalogEvidence
				}
				resume, err := scheduledLocalReconsideration(ctx, tx, groupID, *batch.runID)
				if err != nil {
					return err
				}
				if !resume {
					return errAwaitCatalogEvidence
				}
			}
			// A regrouping of unrelated files can advance the global epoch.
			// Apply the same group-specific fence to both snapshots.
			if _, err := RecheckMatchingLayoutTargetTx(ctx, tx, groupID, previous.LayoutTarget); err != nil {
				if !errors.Is(err, ErrIncomingMatchConflict) && !errors.Is(err, ErrMatchingTargetNeedsRefresh) {
					return err
				}
				return errAwaitCatalogEvidence
			}
			if outage := previous.OutageRunID; outage != nil {
				if batch.runID == nil || *batch.runID != *outage {
					return errAwaitCatalogEvidence
				}
				current, err := currentMatchingMusicBrainzOutageFallback(ctx, tx, groupID, generation)
				if err != nil {
					return err
				}
				if current == uuid.Nil || current != *outage {
					return errAwaitCatalogEvidence
				}
				result.OutageRunID = outage
			}
		}
		// A scheduled full search can be the first after enabling Local.
		// Only the current outage can authorize an exception to MB priority.
		if batch.scheduled != uuid.Nil && batch.runID != nil {
			outage, err := currentMatchingMusicBrainzOutageFallback(ctx, tx, groupID, generation)
			if err != nil {
				return err
			}
			if outage != uuid.Nil && outage == *batch.runID {
				result.OutageRunID = &outage
			}
		}
		if err := writeLocalCatalogResult(ctx, tx, groupID, generation, result); err != nil || !batch.settled {
			return err
		}
		if result.OutageRunID != nil {
			if result.Failure != nil {
				return nil
			}
			outcome, err := decodeMatchingApplyOutcome(result.Evidence)
			if err != nil || outcome.GroupID != groupID {
				return ErrIncomingMatchConflict
			}
			if outcome.Outcome != "unique" {
				return nil
			}
		}
		if result.OutageRunID == nil {
			choice, err := readCatalogSelection(ctx, tx, groupID)
			if err != nil {
				return err
			}
			if choice.code == "musicbrainz" {
				setup := NewSetupManagerRepository(repository.db)
				setup.SetRiverInserter(repository.riverInserter)
				return setup.enqueueCatalogWinner(ctx, tx, groupID, choice)
			}
			if choice.pending {
				if batch.scheduled != uuid.Nil || result.Failure != nil {
					return nil
				}
				if miss, _ := localCatalogMiss(groupID, result.Evidence); miss {
					return nil
				}
				return errAwaitCatalogEvidence
			}
			if choice.code != "local" {
				return nil
			}
			if choice.checkMBMiss {
				err := validateCatalogMusicBrainzMiss(ctx, tx, groupID, choice.runID)
				if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
					if batch.scheduled != uuid.Nil {
						// This Local result is complete. A stale MB miss cannot
						// authorize publication or roll back the Local clock.
						return nil
					}
					return errAwaitCatalogEvidence
				}
				if err != nil {
					return err
				}
			}
		}
		err = repository.applySelectedLocal(ctx, tx, groupID, locked, result)
		if errors.Is(err, ErrMatchingAlbumReview) || errors.Is(err, ErrMatchingManualProtection) {
			return nil
		}
		return err
	})
	if errors.Is(err, errAwaitCatalogEvidence) {
		return nil
	}
	return err
}

func (batch *LocalEditionChanges) consumeTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID) error {
	// The row lock serializes registration and acknowledgement. Failure of
	// any evidence fence rolls this update back, including the pending IDs.
	// A full Local calculation does not depend on MB. The only permitted
	// change of owner is the scheduled MB admission for this same ACK.
	res, err := tx.ExecContext(ctx, `UPDATE incoming_matching_generation m SET pending_local_editions='{}'::jsonb
		WHERE group_id=? AND pending_local_editions=?::jsonb
		AND EXISTS (SELECT FROM incoming_group g LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
			WHERE g.id=m.group_id AND `+automaticMatchingRequestSQL+`)
		AND (current_run_id IS NOT DISTINCT FROM ?::uuid OR (? AND EXISTS (
			SELECT FROM catalog_search_schedule mb WHERE mb.group_id=m.group_id AND mb.code='musicbrainz'
			AND mb.generation=m.requested_generation AND mb.generation=m.reconciled_generation
			AND mb.run_id=m.current_run_id)))
		AND COALESCE(local_catalog_result,'null'::jsonb)=?::jsonb
		AND catalog_apply_receipt->>'generation' IS DISTINCT FROM requested_generation::text`,
		groupID, batch.pending, batch.runID, batch.scheduled != uuid.Nil, batch.previous)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrIncomingMatchConflict
	}
	return batch.validateInputs(ctx, tx)
}

func (batch *LocalEditionChanges) validateInputs(ctx context.Context, tx bun.Tx) error {
	if len(batch.IDs) > 0 {
		if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, batch.IDs, false); err != nil {
			return err
		}
		snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, batch.IDs)
		if err != nil {
			return err
		}
		unavailable, err := unpublishableLocalEditions(ctx, tx, batch.IDs, true)
		if err != nil {
			return err
		}
		if snapshot.Digest != batch.Layouts.Digest || !maps.Equal(unavailable, batch.Unpublishable) {
			return ErrIncomingMatchConflict
		}
	}
	if prior := batch.Ordinary; prior != nil {
		if err := ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, prior.HeaderDigest, prior.ReleaseIDs, prior.LayoutDigest); err != nil {
			return err
		}
	}
	if len(batch.ShortlistIDs) > 0 {
		unavailable, err := unpublishableLocalEditions(ctx, tx, batch.ShortlistIDs, true)
		if err != nil {
			return err
		}
		if !maps.Equal(unavailable, batch.Excluded) {
			return ErrIncomingMatchConflict
		}
	}
	return nil
}

// Creating a library release requires a release artist. Existing bindings
// reuse their library credits, even when the catalog edition has none.
func (repository *IncomingMatchCandidateRepository) UnpublishableLocalEditions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	return unpublishableLocalEditions(ctx, repository.db, ids, false)
}

func unpublishableLocalEditions(ctx context.Context, db bun.IDB, ids []uuid.UUID, lock bool) (map[uuid.UUID]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query := `SELECT b.provider_release_id FROM provider_local_release b
		WHERE b.provider_id=? AND b.provider_release_id IN (?) ORDER BY b.provider_release_id`
	if lock {
		// The catalog evidence fence already locks the release rows against
		// new credits and bindings. Preserve existing bindings as well.
		query += " FOR SHARE NOWAIT"
	}
	var bound []uuid.UUID
	if err := db.NewRaw(query, localProviderID, bun.List(ids)).Scan(ctx, &bound); err != nil {
		return nil, mapMatchingLocalCatalogLockError(err)
	}
	var missing []uuid.UUID
	if err := db.NewRaw(`SELECT r.id FROM provider_release r WHERE r.provider_id=? AND r.id IN (?)
		AND NOT EXISTS (SELECT FROM provider_release_artist_credit c
			WHERE c.provider_id=r.provider_id AND c.release_id=r.id AND c.present)`, localProviderID, bun.List(ids)).Scan(ctx, &missing); err != nil {
		return nil, err
	}
	excluded := make(map[uuid.UUID]bool, len(missing))
	for _, id := range missing {
		excluded[id] = true
	}
	for _, id := range bound {
		delete(excluded, id)
	}
	return excluded, nil
}
