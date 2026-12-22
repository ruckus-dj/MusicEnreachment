package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/matchingpolicy"
	"github.com/uptrace/bun"
)

const MatchingFallbackCurrentResultKind = "fallback_current_v1"

// CurrentFallbackInputV1 records the effective inputs of a terminal fallback
// calculation. The terminal inventory is review scope, never automatic apply
// authority. SelectedStageIndex records the winner's first scoring stage.
type CurrentFallbackInputV1 struct {
	ActiveGroupRevision string                         `json:"active_group_revision"`
	TargetSHA256        string                         `json:"target_sha256"`
	PlanSHA256          string                         `json:"plan_sha256"`
	Completion          string                         `json:"completion"`
	ScoredStages        []CurrentFallbackScoredStageV1 `json:"scored_stages"`
	SelectedStageIndex  *int                           `json:"selected_stage_index"`
	TerminalInventory   *CurrentFallbackInventoryV1    `json:"terminal_inventory"`
}

type CurrentFallbackScoredStageV1 struct {
	StageIndex           int      `json:"stage_index"`
	RankedReleaseIDs     []string `json:"ranked_release_ids"`
	StageFactSHA256      string   `json:"stage_fact_sha256"`
	RankInputsSHA256     string   `json:"rank_inputs_sha256"`
	EffectiveGraphSHA256 string   `json:"effective_graph_sha256"`
}

type CurrentFallbackInventoryV1 struct {
	StageIndex int      `json:"stage_index"`
	ReleaseIDs []string `json:"release_ids"`
}

// ErrCurrentFallbackCalculationInputsChanged indicates that the scored
// effective values no longer match, independently of delivery authority.
var ErrCurrentFallbackCalculationInputsChanged = fmt.Errorf("current fallback calculation inputs changed: %w", ErrIncomingMatchConflict)

// PublishCurrentFallbackCalculationForDelivery publishes only terminal
// fallback dispositions. It shares the artist publisher's per-group commit
// order, actual delivery fence, and transactional apply/review admission.
func (repository *SetupManagerRepository) PublishCurrentFallbackCalculationForDelivery(
	ctx context.Context,
	runID uuid.UUID,
	delivery CurrentFallbackCalculationDelivery,
	start CurrentFallbackCalculationStart,
	result CurrentFallbackCalculationResult,
) (bool, error) {
	claim := delivery.Claim
	if runID == uuid.Nil || delivery.JobID < 1 || delivery.Attempt < 1 || claim.ExecutionEpoch < 1 || claim.RiverAttempt < 1 ||
		start.Target.GroupID == uuid.Nil || start.Order < 1 || start.Revision < 1 || delivery.Revision != start.Revision ||
		!currentFallbackWitnessMatches(start.CurrentFallbackCalculationInput, result.Witness) {
		return false, errors.New("publish current fallback calculation: invalid delivery or result witness")
	}
	outcome, err := decodeMatchingApplyOutcome(result.Evidence)
	if err != nil {
		return false, fmt.Errorf("publish current fallback calculation: %w", err)
	}
	if outcome.GroupID != start.Target.GroupID || outcome.PolicyVersion != matchingpolicy.CurrentVersion {
		return false, errors.New("publish current fallback calculation: mismatched outcome identity")
	}
	var disposition struct {
		FullEdition *bool `json:"fallback_full_edition"`
	}
	if err := json.Unmarshal(result.Evidence, &disposition); err != nil || disposition.FullEdition == nil {
		return false, errors.New("publish current fallback calculation: missing full edition disposition")
	}
	fullEdition := *disposition.FullEdition
	if fullEdition != (result.Witness.Completion == "full_edition") {
		return false, errors.New("publish current fallback calculation: mismatched full edition disposition")
	}
	if err := rejectManualOnlyMatchingEvaluation(result.Evidence); err != nil {
		return false, err
	}
	reviewOnly, err := matchingProviderRefreshReviewOnly(result.Evidence)
	if err != nil {
		return false, err
	}
	current, err := repository.IsMatchingDeliveryCurrent(ctx, runID, delivery.Attempt, delivery.JobID, claim)
	if err != nil || !current {
		return false, err
	}
	changed := false
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("publish current fallback calculation: lock output gate: %w", err)
		}
		live, inputErr := readCurrentFallbackCalculationForCommitTx(ctx, tx, runID, start)
		var missing CurrentFallbackInputMissing
		inputUnavailable := errors.As(inputErr, &missing) || errors.Is(inputErr, ErrMatchingCanonicalGraphUnavailable) ||
			errors.Is(inputErr, ErrMatchingRecordingCardsUnavailable) ||
			(live.Target.AuthorityMode == "automatic" && errors.Is(inputErr, ErrIncomingMatchConflict) && !errors.Is(inputErr, ErrCurrentFallbackScopeChanged))
		if errors.Is(inputErr, ErrMatchingTargetNeedsRefresh) {
			return fmt.Errorf("publish current fallback calculation: %w: %w", ErrIncomingMatchConflict, inputErr)
		}
		if inputErr != nil && !inputUnavailable {
			return inputErr
		}
		if live.Target.GroupID != start.Target.GroupID {
			return ErrIncomingMatchConflict
		}
		operation, err := repository.lockCurrentMatchingPublication(ctx, tx, runID, delivery.Attempt, delivery.JobID, claim,
			live.Target.GroupID, start.Order, live.Target.AuthorityRevision, (CurrentFallbackCalculationJobArgs{}).Kind())
		if err != nil || operation == nil {
			return err
		}
		if inputUnavailable {
			return fmt.Errorf("%w: %w", ErrCurrentFallbackCalculationInputsChanged, inputErr)
		}
		if !currentFallbackWitnessMatches(live, result.Witness) {
			return ErrCurrentFallbackCalculationInputsChanged
		}
		members, err := validateCurrentFallbackPublicationDecision(live, result, outcome, fullEdition)
		if err != nil {
			return err
		}
		witness := result.Witness
		witness.ActiveGroupRevision = live.Target.Witness.ActiveGroupRevision
		encoded, err := json.Marshal(witness)
		if err != nil {
			return fmt.Errorf("publish current fallback calculation: encode witness: %w", err)
		}
		publication := currentMatchingPublication{
			kind: MatchingFallbackCurrentResultKind, order: start.Order, live: live.Target, members: members,
			evidence: result.Evidence, policy: outcome.PolicyVersion, fallbackWitness: encoded,
			admitApply: !reviewOnly && outcome.Outcome == "unique",
		}
		for _, stage := range live.Stages {
			publication.recordingUse = append(publication.recordingUse, currentMatchingRecordingUse{
				phase: MatchingAcquisitionCurrentFallbackWait, stageIndex: &stage.Index,
				ids: slices.Sorted(maps.Keys(stage.Target.RecordingIDs)),
			})
		}
		if err := repository.commitCurrentMatchingResult(ctx, tx, operation, delivery.JobID, claim, publication); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

func currentFallbackWitnessMatches(input CurrentFallbackCalculationInput, witness CurrentFallbackInputV1) bool {
	if witness.TargetSHA256 != input.Target.Witness.TargetSHA256 || witness.PlanSHA256 != input.PlanSHA256 ||
		witness.ScoredStages == nil || len(witness.ScoredStages) != len(input.Stages) {
		return false
	}
	for i, stage := range input.Stages {
		scored := witness.ScoredStages[i]
		if scored.StageIndex != stage.Index || scored.StageFactSHA256 != stage.Witness.StageFactSHA256 ||
			scored.RankInputsSHA256 != stage.Witness.RankInputsSHA256 || scored.EffectiveGraphSHA256 != stage.Witness.EffectiveGraphSHA256 ||
			scored.RankedReleaseIDs == nil || !slices.Equal(scored.RankedReleaseIDs, stage.Witness.RankedReleaseIDs) {
			return false
		}
	}
	switch witness.Completion {
	case "no_query":
		return input.Exhausted && len(input.Stages) == 0 && witness.TerminalInventory == nil && witness.SelectedStageIndex == nil
	case "full_edition":
		return input.Exhausted && len(input.Stages) != 0 && witness.TerminalInventory == nil && witness.SelectedStageIndex != nil
	case "exhausted":
		if !input.Exhausted || len(input.Stages) == 0 || witness.TerminalInventory == nil {
			return false
		}
		last := input.Stages[len(input.Stages)-1]
		return witness.TerminalInventory.StageIndex == last.Index && witness.TerminalInventory.ReleaseIDs != nil &&
			slices.Equal(witness.TerminalInventory.ReleaseIDs, last.Fact.Result.ReleaseIDs)
	default:
		return false
	}
}

func validateCurrentFallbackPublicationDecision(live CurrentFallbackCalculationInput, result CurrentFallbackCalculationResult,
	outcome persistedMatchingOutcome, fullEdition bool,
) (map[uuid.UUID]IncomingGroupingCapture, error) {
	if outcome.Outcome != "unique" {
		if result.Witness.SelectedStageIndex != nil || fullEdition || outcome.SplitLeftovers {
			return nil, errors.New("publish current fallback calculation: non-unique outcome cannot select an edition")
		}
		return validateCurrentArtistResult(live.Target, CurrentArtistCalculationResult{MemberIDs: result.MemberIDs}, outcome)
	}
	if !live.Exhausted || result.Witness.SelectedStageIndex == nil || !fullEdition && outcome.SplitLeftovers {
		return nil, errors.New("publish current fallback calculation: selected outcome is outside its terminal scope")
	}
	decision, err := decodePersistedMatchingDecision(result.Evidence)
	if err != nil {
		return nil, err
	}
	key := decision.SelectedRelease.ProviderReleaseKey
	var selected CurrentArtistCalculationInput
	for _, stage := range live.Stages {
		if _, ok := slices.BinarySearch(stage.Witness.RankedReleaseIDs, key); !ok {
			continue
		}
		if stage.Index != *result.Witness.SelectedStageIndex {
			return nil, errors.New("publish current fallback calculation: invalid first selection stage")
		}
		selected = stage.Target
		break
	}
	if selected.GroupID == uuid.Nil {
		return nil, errors.New("publish current fallback calculation: selected release was not scored")
	}
	members, err := validateCurrentArtistResult(selected, CurrentArtistCalculationResult{MemberIDs: result.MemberIDs, Evidence: result.Evidence}, outcome)
	if err != nil {
		return nil, err
	}
	if fullEdition {
		for _, release := range selected.Projection.Releases {
			if release.ID == decision.SelectedRelease.ProviderReleaseID {
				if err := matchingDecisionCoversWholeSelectedTracklist(decision, release); err != nil {
					return nil, fmt.Errorf("publish current fallback calculation: %w", err)
				}
				return members, nil
			}
		}
		return nil, errors.New("publish current fallback calculation: selected full edition is missing")
	}
	return members, nil
}
