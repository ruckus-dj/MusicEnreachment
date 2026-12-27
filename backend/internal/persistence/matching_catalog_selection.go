package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SetLocalAlbumScorer supplies the same Local publication check to both
// MusicBrainz completion routes as to a Local completion.
func (repository *SetupManagerRepository) SetLocalAlbumScorer(scorer PublicationLayoutMatchingScorer) {
	repository.localAlbumScorer = scorer
}

// ResolveCatalogSelection resumes after Local is durable and MB has been
// admitted (or disabled). The MB publisher runs the same choice when it finishes.
func (repository *IncomingMatchCandidateRepository) ResolveCatalogSelection(ctx context.Context, groupID uuid.UUID, generation int64) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		locked, err := repository.lockCatalogSelection(ctx, tx, groupID, generation)
		if err != nil {
			return err
		}
		setup := NewSetupManagerRepository(repository.db)
		setup.SetRiverInserter(repository.riverInserter)
		if err := setup.resolveCatalogSelectionTx(ctx, tx, repository, groupID, locked, true); err != nil {
			return err
		}
		if err := NewSourceInventoryRepository(repository.db).AcknowledgeCurrentRequestWith(ctx, tx, groupID, generation); err != nil {
			return err
		}
		// Only a generation without either an MB admission or a Local
		// operation has no run to carry the review disposition.
		return recordScanPipelineMatchingManualDisposition(ctx, tx, groupID, generation)
	})
}

type catalogSelection struct {
	waitingLocal bool
	changedLocal bool
	code         string
	missing      bool
	pending      bool
	checkMBMiss  bool
	local        LocalCatalogResult
	runID        uuid.UUID
	revision     string
	kind         string
}

// Both callers hold the group and generation locks. An evaluation belonging
// to an older run must never release the wait for this generation.
func readCatalogSelection(ctx context.Context, tx bun.Tx, groupID uuid.UUID) (catalogSelection, error) {
	var choice catalogSelection
	if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
		return choice, err
	}
	policies, err := readCatalogPolicies(ctx, tx)
	if err != nil {
		return choice, err
	}
	var raw, evidence string
	var admitted, changed, active bool
	err = tx.NewRaw(`SELECT CASE WHEN g.local_catalog_result->>'generation'=g.requested_generation::text
			THEN g.local_catalog_result::text ELSE '' END,
		COALESCE(e.evaluation_evidence::text,''), COALESCE(e.target_run_id,?::uuid),
		COALESCE(e.evaluation_revision,''), COALESCE(e.result_kind,''), t.run_id IS NOT NULL, g.pending_local_editions<>'{}'::jsonb, g.requested_generation>g.reconciled_generation
		FROM incoming_matching_generation g
		LEFT JOIN matching_run_target t ON t.group_id=g.group_id AND t.run_id=g.current_run_id
			AND t.reconciliation_generation=g.requested_generation
		LEFT JOIN incoming_match_evaluation e ON e.group_id=g.group_id AND e.target_run_id=t.run_id
			AND e.result_kind IN (?,?)
		WHERE g.group_id=?`, uuid.Nil, MatchingArtistCurrentResultKind, MatchingFallbackCurrentResultKind, groupID).
		Scan(ctx, &raw, &evidence, &choice.runID, &choice.revision, &choice.kind, &admitted, &changed, &active)
	if err != nil {
		return choice, err
	}
	// A policy change can enable a branch after the fan-out. A pending
	// search is safe to acknowledge only if it has a durable continuation.
	for _, policy := range policies {
		if policy.Enabled && ((policy.Code == "musicbrainz" && !admitted) || (policy.Code == "local" && raw == "")) {
			choice.missing = true
		}
	}
	var publication currentMatchingPublication
	if evidence != "" {
		outcome, err := decodeMatchingApplyOutcome([]byte(evidence))
		if err != nil || outcome.GroupID != groupID {
			return choice, ErrIncomingMatchConflict
		}
		publication.outcome = outcome.Outcome
		publication.reviewOnly, err = matchingProviderRefreshReviewOnly([]byte(evidence))
		if err != nil {
			return choice, err
		}
	}
	var local CatalogOutcome
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &choice.local); err != nil {
			return choice, err
		}
		outcome, err := decodeMatchingApplyOutcome(choice.local.Evidence)
		if err != nil || outcome.GroupID != groupID {
			return choice, ErrIncomingMatchConflict
		}
		local.Outcome = outcome.Outcome
	}
	choice.selectCatalog(policies, publication, local, changed, active)
	if choice.pending && !active && !changed && local.Outcome == "unique" && publication.outcome == "" {
		// A scheduled terminal failure is valid only for its own current
		// run. A missing result or an ordinary outage cannot release Local.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return choice, err
		}
		run, err := currentMatchingMusicBrainzOutage(ctx, tx, groupID)
		if err != nil {
			return choice, err
		}
		if run != uuid.Nil {
			scheduled, err := scheduledMusicBrainzRun(ctx, tx, run)
			if err != nil {
				return choice, err
			}
			if scheduled {
				choice.code, choice.pending = ChooseMatchingCatalog(policies, map[string]CatalogOutcome{
					"musicbrainz": {Failed: true}, "local": local,
				})
			}
		}
	}
	if choice.code == "local" && publication.outcome == "infeasible" {
		_, choice.checkMBMiss = (currentMatchingPublication{}).catalogChoice(policies, local)
	}
	if choice.code == "musicbrainz" {
		if _, waits := publication.catalogChoice(policies, CatalogOutcome{}); waits {
			// A lower-priority MB result depends on a still valid Local miss.
			if _, err := RecheckMatchingLayoutTargetTx(ctx, tx, groupID, choice.local.LayoutTarget); err != nil {
				return choice, err
			}
			if err := ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, choice.local.HeaderDigest, choice.local.ReleaseIDs, choice.local.LayoutDigest); err != nil {
				return choice, err
			}
		}
	}
	return choice, nil
}

func (repository *SetupManagerRepository) resolveCatalogSelectionTx(ctx context.Context, tx bun.Tx, candidates *IncomingMatchCandidateRepository,
	groupID uuid.UUID, generation automaticLocalFallbackGeneration, acknowledging bool,
) error {
	receipt, err := readCatalogApplyReceipt(ctx, tx, groupID, generation.RequestedGeneration)
	if err == nil && receipt.Code == "local" && !acknowledging && generation.CurrentRunID != nil {
		return repository.linkMusicBrainz(ctx, tx, groupID, *generation.CurrentRunID, receipt)
	}
	if err != nil || receipt.Generation != 0 {
		return err
	}
	choice, err := readCatalogSelection(ctx, tx, groupID)
	if err == nil && choice.pending && !acknowledging && choice.changedLocal {
		return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
	}
	if acknowledging && choice.changedLocal {
		return ErrIncomingMatchConflict
	}
	if acknowledging && choice.missing && choice.code == "" && err == nil {
		return ErrIncomingMatchConflict
	}
	if err != nil || choice.pending {
		if choice.pending && choice.missing && generation.ReconciledGeneration == generation.RequestedGeneration {
			return refreshCatalogChoiceTx(ctx, tx, choice.runID, groupID)
		}
		return err
	}
	switch choice.code {
	case "musicbrainz":
		return repository.enqueueCatalogWinner(ctx, tx, groupID, choice)
	case "local":
		// In either completion order, hold the senior catalog's card locks
		// through Local application. The publisher's graph read alone cannot
		// prevent a concurrent card refresh.
		if choice.checkMBMiss {
			err := validateCatalogMusicBrainzMiss(ctx, tx, groupID, choice.runID)
			if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
				return refreshCatalogChoiceTx(ctx, tx, choice.runID, groupID)
			}
			if err != nil {
				return err
			}
		}
		secondary, err := secondaryMusicBrainz(ctx, tx, groupID, choice.runID)
		if err != nil && !secondaryConflict(err) {
			return err
		}
		err = candidates.applySelectedLocal(ctx, tx, groupID, generation, choice.local)
		if err == nil && secondary.decision.SelectedRelease != nil {
			receipt, err := readCatalogApplyReceipt(ctx, tx, groupID, generation.RequestedGeneration)
			if err != nil {
				return err
			}
			return secondary.link(ctx, tx, receipt, candidates.secondaryScorer)
		}
		if !errors.Is(err, ErrMatchingAlbumReview) && !errors.Is(err, ErrMatchingManualProtection) {
			return err
		}
	}
	if choice.runID != uuid.Nil {
		return recordScanPipelineMatchingReview(ctx, tx, choice.runID, groupID)
	}
	return nil
}

func (repository *IncomingMatchCandidateRepository) lockCatalogSelection(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation int64) (automaticLocalFallbackGeneration, error) {
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return automaticLocalFallbackGeneration{}, err
	}
	if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
		return automaticLocalFallbackGeneration{}, err
	}
	if err := lockToolsMoveGateShared(ctx, tx); err != nil {
		return automaticLocalFallbackGeneration{}, err
	}
	if _, err := requireAutomaticMatchingAuthority(ctx, tx, groupID); err != nil {
		return automaticLocalFallbackGeneration{}, err
	}
	return lockAutomaticLocalFallbackGeneration(ctx, tx, "select catalog", groupID, generation)
}

func (candidates *IncomingMatchCandidateRepository) applySelectedLocal(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation automaticLocalFallbackGeneration, local LocalCatalogResult) error {
	intent, err := local.LocalIntent(groupID)
	if err != nil {
		return err
	}
	commit := AutomaticLocalFallbackCommit{
		GroupID: groupID, ObservedRequestGeneration: generation.RequestedGeneration,
		ProviderReleaseID: intent.ProviderReleaseID, Assignments: intent.Assignments,
		LayoutTarget: local.LayoutTarget, HeaderDigest: local.HeaderDigest,
		ReleaseIDs: local.ReleaseIDs, LayoutDigest: local.LayoutDigest,
	}
	if local.OutageRunID != nil && local.Changes != nil && local.Changes.settled {
		commit.OutageRunID = *local.OutageRunID
		commit.lateOutage = true
	}
	// Keep both search results when a publication or manual binding wins
	// the race. Roll back even the candidate operation and its queued work.
	return tx.RunInTx(ctx, nil, func(ctx context.Context, nested bun.Tx) error {
		return candidates.applyLocalCatalogTx(ctx, nested, commit, generation, &AutomaticLocalFallbackResult{})
	})
}

func (repository *SetupManagerRepository) enqueueCatalogWinner(ctx context.Context, tx bun.Tx, groupID uuid.UUID, choice catalogSelection) error {
	var queued bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_apply_request WHERE group_id=? AND evaluation_revision=?)`,
		groupID, choice.revision).Scan(ctx, &queued); err != nil || queued {
		return err
	}
	return repository.enqueueCurrentMatchingApplyTx(ctx, tx, choice.runID, groupID, choice.revision, choice.kind)
}

// New candidates invalidate a still-running Local calculation. On an
// acknowledged generation only a proved miss can be reconsidered.
func (choice *catalogSelection) selectCatalog(policies []CatalogPolicy, publication currentMatchingPublication, local CatalogOutcome, changed, active bool) {
	if changed && (active || local.Outcome == "infeasible") {
		if _, waits := publication.catalogChoice(policies, CatalogOutcome{}); waits {
			for _, policy := range policies {
				if policy.Code == "local" && policy.Enabled {
					choice.changedLocal = true
					choice.waitingLocal = publication.outcome == "unique" && local.Outcome == "infeasible"
					local = CatalogOutcome{}
				}
			}
		}
	}
	choice.code, choice.pending = publication.catalogChoice(policies, local)
}
