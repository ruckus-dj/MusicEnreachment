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

// ErrMatchingApplyWaitingLocal parks the operation in the current transaction.
// Local settlement will register a fresh delivery of the same operation.
var ErrMatchingApplyWaitingLocal = errors.New("matching apply waiting for Local reconciliation")

// MatchingApplyKey computes a projection, never a choice or an assignment.
type MatchingApplyKey func(context.Context, CurrentArtistCalculationInput, IncomingMatchEvaluationHeader) (string, error)

type matchingApplyCheck struct {
	key        string
	project    MatchingApplyKey
	recheck    bool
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

func (repository *SetupManagerRepository) checkMatchingApply(ctx context.Context, intent currentArtistApplyIntent, project MatchingApplyKey, recheck bool) (matchingApplyCheck, error) {
	check := matchingApplyCheck{project: project, recheck: recheck}
	var input CurrentArtistCalculationInput

	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var settled bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_apply_receipt WHERE apply_operation_id=? AND group_id=?)`, intent.ApplyOperationID, intent.GroupID).Scan(ctx, &settled); err != nil || settled != recheck {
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
		_, err = currentAutomaticApplyDecision(header)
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
	// A threshold change affects scoring but cannot change discovery.
	compatible, err := sameMatchingSearchTarget(header, input)
	if err != nil || !compatible {
		return check, err
	}
	check.witness = input.Witness
	check.cards = applyCardKeys(input)
	check.key, err = project(ctx, input, header)
	if err != nil {
		return check, err
	}
	check.confirmed = validSHA256(check.key)
	return check, nil
}

func sameMatchingSearchTarget(header IncomingMatchEvaluationHeader, input CurrentArtistCalculationInput) (bool, error) {
	var target string
	if header.CurrentArtistInput != nil {
		target = header.CurrentArtistInput.TargetSHA256
	} else {
		target = header.CurrentFallbackInput.TargetSHA256
	}
	if target == input.Witness.TargetSHA256 {
		return true, nil
	}
	var saved struct {
		Threshold string `json:"layout_pair_threshold"`
	}
	if json.Unmarshal(header.EvaluationEvidence, &saved) != nil || saved.Threshold == "" {
		return false, nil
	}
	previous, _, err := projectCurrentArtistTarget(input, saved.Threshold)
	return target == previous, err
}

func savedAutomaticScoreKey(header IncomingMatchEvaluationHeader) string {
	var evidence struct {
		Key string `json:"automatic_score_key"`
	}
	if json.Unmarshal(header.EvaluationEvidence, &evidence) != nil {
		return ""
	}
	return evidence.Key
}

// Re-read all competitors under the same source, settings and catalog fences
// as publication. Hold the generation lock until the receipt commits.
func (repository *SetupManagerRepository) verifyMatchingApply(ctx context.Context, tx bun.Tx, intent currentArtistApplyIntent, check *matchingApplyCheck) (CurrentArtistCalculationInput, bool, error) {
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
		maps.Equal(check.cards, applyCardKeys(input)) &&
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
	if input.Witness.TargetSHA256 != check.witness.TargetSHA256 {
		compatible, err := sameMatchingSearchTarget(header, input)
		if err != nil {
			return input, false, err
		}
		if !compatible {
			return input, false, refreshCatalogChoiceTx(ctx, tx, intent.ParentRunID, intent.GroupID)
		}
	}
	if check.recheck || input.Witness.TargetSHA256 != check.witness.TargetSHA256 || input.Witness.EffectiveGraphSHA256 != check.witness.EffectiveGraphSHA256 {
		check.key, err = check.project(ctx, input, header)
		check.witness = input.Witness
		if err != nil {
			return input, false, err
		}
	}
	if sameRequest && !check.recheck {
		choice, err := readCatalogSelection(ctx, tx, intent.GroupID)
		if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			return input, false, refreshCatalogChoiceTx(ctx, tx, intent.ParentRunID, intent.GroupID)
		}
		if err != nil {
			return input, false, err
		}
		if choice.waitingLocal && choice.runID == intent.ParentRunID && choice.revision == intent.EvaluationRevision {
			return input, false, ErrMatchingApplyWaitingLocal
		}
		if choice.code != "musicbrainz" || choice.runID != intent.ParentRunID || choice.revision != intent.EvaluationRevision {
			return input, false, refreshCatalogChoiceTx(ctx, tx, intent.ParentRunID, intent.GroupID)
		}
		check.local = choice.local
	}
	if sameRequest {
		check.generation = generation.Requested
	}
	if !check.recheck && check.key != savedAutomaticScoreKey(header) {
		return input, false, repository.dispatchMatchingRecheck(ctx, tx, intent, check.key)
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
