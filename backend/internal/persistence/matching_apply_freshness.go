package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrMatchingApplyWaitingLocal leaves a current MB delivery available
// while an independent reconciliation checks a higher-priority Local write.
var ErrMatchingApplyWaitingLocal = errors.New("matching apply waiting for Local reconciliation")

// MatchingApplyCalculator scores a detached snapshot without holding write locks.
type MatchingApplyCalculator func(context.Context, CurrentArtistCalculationInput, IncomingMatchEvaluationHeader) (json.RawMessage, error)

type matchingApplyCheck struct {
	local      LocalCatalogResult
	generation int64
	header     IncomingMatchEvaluationHeader
	witness    CurrentArtistInputV1
	confirmed  bool
	cards      map[graphIdentity]struct{}
}

// Use the entire accepted scope, including editions that had no qualifying pair.
// Fallback ranks the union across stages, which can exceed one artist shortlist.
func readApplyInputs(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader, cards map[graphIdentity]struct{}) (CurrentArtistCalculationInput, error) {
	var keys []string
	if header.ResultKind == MatchingArtistCurrentResultKind {
		keys = header.CurrentArtistInput.ReleaseIDs
		if !validMatchingReleaseIDs(keys) || len(keys) > MatchingReleaseShortlistLimit {
			return CurrentArtistCalculationInput{}, ErrIncomingMatchConflict
		}
	} else {
		for _, stage := range header.CurrentFallbackInput.ScoredStages {
			keys = append(keys, stage.RankedReleaseIDs...)
		}
		slices.Sort(keys)
		keys = slices.Compact(keys)
	}
	lock := cards != nil
	input, err := readCurrentMatchingCalculationTarget(ctx, tx, uuid.Nil, header.GroupID, lock)
	if err != nil {
		return input, err
	}
	if err := (currentSearchScope{witness: header.CurrentFallbackInput}).validate(input.Captures); err != nil {
		return input, err
	}
	if lock {
		if err := lockMatchingCards(ctx, tx, header.ProviderSourceID, cards, true); err != nil {
			return input, err
		}
	}
	err = readCurrentArtistCalculationGraph(ctx, tx, &input, keys, lock)
	return input, err
}

func applyInputsUnavailable(err error) bool {
	return errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) || errors.Is(err, ErrMatchingTargetNeedsRefresh) || errors.Is(err, ErrIncomingMatchingTargetInactive)
}

func (repository *SetupManagerRepository) checkMatchingApply(ctx context.Context, intent currentArtistApplyIntent, calculate MatchingApplyCalculator) (matchingApplyCheck, error) {
	var check matchingApplyCheck
	var input CurrentArtistCalculationInput
	var decision persistedMatchingDecision
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var settled bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_apply_receipt WHERE apply_operation_id=? AND group_id=?)`, intent.ApplyOperationID, intent.GroupID).Scan(ctx, &settled); err != nil || settled {
			return err
		}
		header, err := readIncomingMatchEvaluationHeader(ctx, tx, intent.GroupID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if header.ResultKind != intent.Mode || header.TargetRunID != intent.ParentRunID || header.EvaluationRevision != intent.EvaluationRevision {
			return nil
		}
		check.header = header
		decision, err = currentAutomaticApplyDecision(header)
		if err != nil {
			return ErrIncomingMatchConflict
		}
		input, err = readApplyInputs(ctx, tx, header, nil)
		return err
	})
	if applyInputsUnavailable(err) {
		return check, nil
	}
	if err != nil || check.header.GroupID == uuid.Nil {
		return check, err
	}
	header := check.header
	source := input.Projection.Source
	if input.AuthorityRevision != header.MatchingAuthorityRevision || source.ID != header.ProviderSourceID || source.ProviderID != header.ProviderID || source.ConfigurationIdentity != header.ProviderConfigurationIdentity || source.Endpoint != header.ProviderEndpoint {
		return check, nil
	}
	// Changes to the target may also change search scope. A new search belongs
	// to reconciliation, whereas graph-only changes can preserve the winner.
	if header.CurrentArtistInput != nil && header.CurrentArtistInput.TargetSHA256 != input.Witness.TargetSHA256 ||
		header.CurrentFallbackInput != nil && header.CurrentFallbackInput.TargetSHA256 != input.Witness.TargetSHA256 {
		return check, nil
	}
	check.witness = input.Witness
	check.cards = applyCardKeys(input)
	raw, err := calculate(ctx, input, header)
	if err != nil {
		return check, err
	}
	outcome, err := decodeMatchingApplyOutcome(raw)
	if err != nil || outcome.Outcome != "unique" {
		return check, err
	}
	fresh, err := decodePersistedMatchingDecision(raw)
	if err != nil {
		return check, err
	}
	check.confirmed = reflect.DeepEqual(fresh, decision)
	return check, nil
}

// Re-read all competitors under the same source, settings and catalog fences
// as publication. Hold the generation lock until the receipt commits.
func verifyMatchingApply(ctx context.Context, tx bun.Tx, intent currentArtistApplyIntent, check *matchingApplyCheck) (CurrentArtistCalculationInput, bool, error) {
	var input CurrentArtistCalculationInput
	var err error
	if check.confirmed {
		input, err = readApplyInputs(ctx, tx, check.header, check.cards)
	} else if check.header.GroupID != uuid.Nil {
		input, err = readCurrentMatchingCalculationTargetTx(ctx, tx, uuid.Nil, intent.GroupID)
	}
	if errors.Is(err, ErrIncomingMatchingTargetInactive) {
		return input, false, nil
	}
	if err != nil && !applyInputsUnavailable(err) {
		return input, false, err
	}
	// A dirty grouping can stop the target read before it reaches authority.
	// Keep the automatic refresh pending even in that case.
	if input.AuthorityMode == "" {
		authority, lockErr := lockIncomingGroupMatchingAuthority(ctx, tx, intent.GroupID)
		if lockErr != nil {
			return input, false, lockErr
		}
		input.AuthorityMode = authority.Mode
	}
	if input.AuthorityMode != "automatic" || check.header.GroupID == uuid.Nil {
		return input, false, nil
	}
	current := err == nil && check.confirmed && input.AuthorityRevision == check.header.MatchingAuthorityRevision &&
		maps.Equal(check.cards, applyCardKeys(input)) && input.Witness.TargetSHA256 == check.witness.TargetSHA256 && input.Witness.EffectiveGraphSHA256 == check.witness.EffectiveGraphSHA256 &&
		input.Projection.Source.ID == check.header.ProviderSourceID && input.Projection.Source.ConfigurationIdentity == check.header.ProviderConfigurationIdentity
	var generation struct {
		Applied   bool
		Pending   bool
		Requested int64
		Admitted  *int64
		RunID     *uuid.UUID
	}
	err = tx.NewRaw(`SELECT g.requested_generation>g.reconciled_generation AS pending,
		COALESCE((g.catalog_apply_receipt->>'generation')::bigint=g.requested_generation,false) AS applied,
		g.requested_generation AS requested, target.reconciliation_generation AS admitted, g.current_run_id AS run_id
		FROM incoming_matching_generation g
		LEFT JOIN matching_run_target target ON target.group_id=g.group_id AND target.run_id=?
		WHERE g.group_id=? FOR UPDATE OF g`, intent.ParentRunID, intent.GroupID).Scan(ctx, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return input, false, nil
	}
	if err != nil {
		return input, false, fmt.Errorf("lock matching apply generation: %w", err)
	}
	// Admission and acknowledgement commit separately. The parent's own
	// request may still be pending when its apply arrives.
	sameRequest := generation.Admitted != nil && generation.Requested == *generation.Admitted
	if generation.Pending && !sameRequest {
		return input, false, recordScanPipelineMatchingFollowup(ctx, tx, intent.ParentRunID, intent.GroupID)
	}
	if generation.Admitted != nil && (generation.Applied || !sameRequest) {
		return input, false, nil
	}
	if generation.RunID != nil && *generation.RunID != intent.ParentRunID {
		return input, false, nil
	}
	header, err := lockCurrentArtistEvaluationHeader(ctx, tx, intent.GroupID, intent.EvaluationRevision)
	if errors.Is(err, ErrIncomingMatchConflict) {
		return input, false, nil
	}
	if err != nil {
		return input, false, err
	}
	if header.TargetRunID != intent.ParentRunID || header.ResultKind != intent.Mode {
		return input, false, nil
	}
	if !current || !reflect.DeepEqual(header.CurrentArtistInput, check.header.CurrentArtistInput) || !reflect.DeepEqual(header.CurrentFallbackInput, check.header.CurrentFallbackInput) || !slices.Equal(header.EvaluationEvidence, check.header.EvaluationEvidence) {
		return input, false, refreshCatalogChoiceTx(ctx, tx, intent.ParentRunID, intent.GroupID)
	}
	if sameRequest {
		choice, err := readCatalogSelection(ctx, tx, intent.GroupID)
		if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			return input, false, refreshCatalogChoiceTx(ctx, tx, intent.ParentRunID, intent.GroupID)
		}
		if err != nil {
			return input, false, err
		}
		if choice.waitingLocal && choice.runID == intent.ParentRunID && choice.revision == intent.EvaluationRevision {
			var live bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_reconcile_event e
				LEFT JOIN river_job j ON j.id=e.registered_job_id
				WHERE e.reason='current' AND (e.state='pending' OR
					(e.state='dispatched' AND j.state IN ('available','running','scheduled','retryable'))))`).Scan(ctx, &live); err != nil {
				return input, false, err
			}
			if live {
				return input, false, ErrMatchingApplyWaitingLocal
			}
			return input, false, ErrIncomingMatchConflict
		}
		if choice.code != "musicbrainz" || choice.runID != intent.ParentRunID || choice.revision != intent.EvaluationRevision {
			return input, false, refreshCatalogChoiceTx(ctx, tx, intent.ParentRunID, intent.GroupID)
		}
		check.generation = generation.Requested
		check.local = choice.local
	}
	return input, true, nil
}

// Collect the exact dependencies before taking any card locks. If a release
// changes its credits or recordings in between, the locked read must reject
// the changed set instead of expanding it out of lock order.
func applyCardKeys(input CurrentArtistCalculationInput) map[graphIdentity]struct{} {
	keys := make(map[graphIdentity]struct{}, len(input.Witness.ReleaseIDs)+len(input.RecordingIDs)+len(input.artistKeys))
	for _, key := range input.Witness.ReleaseIDs {
		keys[graphIdentity{"release", key}] = struct{}{}
	}
	for key := range input.RecordingIDs {
		keys[graphIdentity{"recording", key}] = struct{}{}
	}
	for key := range input.artistKeys {
		keys[graphIdentity{"artist", key}] = struct{}{}
	}
	return keys
}
