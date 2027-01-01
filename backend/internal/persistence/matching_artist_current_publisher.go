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
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// ErrCurrentArtistCalculationInputsChanged means the calculation lost its
// effective input, rather than its delivery or publication authority.
var ErrCurrentArtistCalculationInputsChanged = fmt.Errorf("current artist calculation inputs changed: %w", ErrIncomingMatchConflict)

// CurrentArtistCalculationResult is the scorer's result over one detached input.
// The scope includes members and releases with no candidate edges.
type CurrentArtistCalculationResult struct {
	Scored          *ArtistScoreDecision `json:"-"`
	RecoveryVersion int
	GroupID         uuid.UUID
	ReleaseIDs      []string
	MemberIDs       []domain.MediaVariantID
	Evidence        json.RawMessage
}

// PublishCurrentArtistCalculationForDelivery persists a current artist result
// and consumes its own delivery atomically. An obsolete claim is a no-op;
// a worker can also settle a stale result or hand its decision to a wake.
// Direct callers retain the input-change and authority-conflict errors.
// A uniquely qualified result admits its automatic apply in the same commit.
func (repository *SetupManagerRepository) PublishCurrentArtistCalculationForDelivery(
	ctx context.Context,
	runID uuid.UUID,
	operationAttempt int,
	riverJobID int64,
	claim MatchingDeliveryClaim,
	start CurrentArtistCalculationStart,
	result CurrentArtistCalculationResult,
) (bool, error) {
	if runID == uuid.Nil || operationAttempt < 1 || riverJobID < 1 || claim.ExecutionEpoch < 1 || claim.RiverAttempt < 1 ||
		start.Order < 1 || start.GroupID == uuid.Nil || result.GroupID != start.GroupID ||
		!slices.Equal(result.ReleaseIDs, start.Witness.ReleaseIDs) {
		return false, errors.New("publish current artist calculation: incomplete delivery or mismatched result scope")
	}
	if start.Publication == nil && result.Scored != nil {
		return false, errors.New("reserved artist result requires delivery settlement")
	}
	var observation artistDecisionObservation
	// A replay of an already-consumed delivery does not depend on the target
	// still existing. This is only a fast refusal; the transaction rechecks
	// and locks the exact owner before it can write.
	current, err := repository.IsMatchingDeliveryCurrent(ctx, runID, operationAttempt, riverJobID, claim)
	if err != nil || !current {
		return false, err
	}
	// The first score already discovered its complete card set. A resumed
	// decision deliberately retains no graph, so discover only that graph
	// in a detached snapshot without allocating another calculation order.
	discovered := start.CurrentArtistCalculationInput
	if start.Publication != nil && start.Publication.Delivery.PendingOrder != 0 {
		discovered = CurrentArtistCalculationInput{}
		err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
			return readCurrentArtistCalculationGraph(ctx, tx, &discovered, result.ReleaseIDs, false)
		})
		if err != nil {
			if !currentArtistInputIncomplete(err) {
				return false, err
			}
			discovered = CurrentArtistCalculationInput{}
		}
	}
	changed := false
	err = runEditionTx(ctx, repository.db, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(tx bun.Tx, attempt *editionAttempt) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("publish current artist calculation: lock output gate: %w", err)
		}
		groups := []uuid.UUID{start.GroupID}
		live := CurrentArtistCalculationInput{GroupID: start.GroupID}
		inputErr := lockMatchingGroupSources(ctx, tx, groups, true, false)
		switch {
		case inputErr == nil:
			live, inputErr = readArtistPublicationInput(ctx, tx, runID, start.GroupID, start.Witness.ReleaseIDs, discovered)
		case inputErr == ErrMatchingTargetNeedsRefresh && start.Publication != nil &&
			(result.Scored != nil || start.Publication.Delivery.PendingOrder != 0):
			// The grouping fence is held, but the new membership is not.
			// Finish the group lock order and settle without reading it.
			if err := lockMatchingGroupRows(ctx, tx, groups); err != nil {
				return err
			}
		default:
			return inputErr
		}
		if start.Publication != nil {
			changed, err = repository.finishArtistCalculation(ctx, tx, attempt, runID, operationAttempt, riverJobID, claim,
				start, result, live, inputErr, &observation)
			return err
		}
		inputUnavailable := errors.Is(inputErr, ErrMatchingCanonicalGraphUnavailable) || errors.Is(inputErr, ErrMatchingRecordingCardsUnavailable) ||
			(live.AuthorityMode == "automatic" && errors.Is(inputErr, ErrIncomingMatchConflict))
		if errors.Is(inputErr, ErrMatchingTargetNeedsRefresh) {
			return fmt.Errorf("publish current artist calculation: %w: %w", ErrIncomingMatchConflict, inputErr)
		}
		if inputErr != nil && !inputUnavailable {
			return inputErr
		}
		operation, err := repository.lockCurrentMatchingPublication(ctx, tx, runID, operationAttempt, riverJobID, claim,
			live.GroupID, start.Order, live.AuthorityRevision, "")
		if err != nil || operation == nil {
			return err
		}
		if inputUnavailable {
			return fmt.Errorf("%w: %w", ErrCurrentArtistCalculationInputsChanged, inputErr)
		}
		if !slices.Equal(start.Witness.ReleaseIDs, live.Witness.ReleaseIDs) {
			return ErrIncomingMatchConflict
		}
		if start.Witness.TargetSHA256 != live.Witness.TargetSHA256 ||
			start.Witness.EffectiveGraphSHA256 != live.Witness.EffectiveGraphSHA256 {
			cause := deliverydiagnostic.InputChange(ctx, ErrCurrentArtistCalculationInputsChanged, "artist_target",
				start.Witness.TargetSHA256 != "", live.Witness.TargetSHA256 != "", start.Witness.TargetSHA256 != live.Witness.TargetSHA256)
			return deliverydiagnostic.InputChange(ctx, cause, "effective_graph",
				start.Witness.EffectiveGraphSHA256 != "", live.Witness.EffectiveGraphSHA256 != "", start.Witness.EffectiveGraphSHA256 != live.Witness.EffectiveGraphSHA256)
		}
		phase, err := readCurrentArtistDeliveryPhase(ctx, tx, runID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if len(phase.Pending) != 0 {
			return errors.New("pending artist decision requires delivery settlement")
		}
		var selection currentArtistSelection
		if phase.Name == MatchingAcquisitionCurrentArtistCalculation || result.RecoveryVersion != 0 {
			selection, err = phase.selection(false)
			if err != nil || result.RecoveryVersion != selection.RecoveryVersion || !slices.Equal(selection.ReleaseIDs, result.ReleaseIDs) {
				return ErrIncomingMatchConflict
			}
		}
		if selection.RecoveryVersion != 0 {
			if selection.RecoveryGroupRevision != live.GroupRevision || selection.RecoveryDependencies.Scope.ProviderSourceID != live.Projection.Source.ID {
				return ErrIncomingMatchConflict
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *selection.RecoveryDependencies); err != nil {
				if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
					return ErrIncomingMatchConflict
				}
				return err
			}
		}
		if len(result.ReleaseIDs) != 0 && savedAutomaticScoreKey(IncomingMatchEvaluationHeader{EvaluationEvidence: result.Evidence}) == "" {
			return ErrIncomingMatchConflict
		}
		publication, err := artistPublication(live, start.Order, result)
		if err != nil {
			return err
		}
		if err := repository.commitCurrentMatchingResult(ctx, tx, attempt, operation, riverJobID, claim, publication); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	if changed && err == nil {
		observation.log(ctx)
	}
	return changed && err == nil, err
}

// Keep target and late-catalog ownership checks in the publication
// transaction. Never extend the sorted lock set after the fresh graph read.
func readArtistPublicationInput(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID, ids []string, discovered CurrentArtistCalculationInput) (CurrentArtistCalculationInput, error) {
	if !validMatchingReleaseIDs(ids) || len(ids) > MatchingReleaseShortlistLimit {
		return CurrentArtistCalculationInput{}, errors.New("invalid publication shortlist")
	}
	live, err := readCurrentMatchingCalculationTargetTx(ctx, tx, runID, groupID)
	if err != nil {
		return live, err
	}
	if err := (currentSearchScope{}).validate(live.Captures); err != nil {
		return live, err
	}
	cards := applyCardKeys(discovered)
	sourceID := discovered.Projection.Source.ID
	if err := lockMatchingCards(ctx, tx, sourceID, cards, true); err != nil {
		return live, err
	}
	if err := readCurrentArtistCalculationGraph(ctx, tx, &live, ids, true); err != nil {
		return live, err
	}
	if live.Projection.Source.ID != sourceID || !maps.Equal(cards, applyCardKeys(live)) {
		return live, ErrMatchingCanonicalGraphUnavailable
	}
	return live, nil
}

func artistPublication(live CurrentArtistCalculationInput, order int64, result CurrentArtistCalculationResult) (currentMatchingPublication, error) {
	outcome, err := decodeMatchingApplyOutcome(result.Evidence)
	if err != nil {
		return currentMatchingPublication{}, fmt.Errorf("publish current artist calculation: %w", err)
	}
	if outcome.GroupID != live.GroupID {
		return currentMatchingPublication{}, errors.New("publish current artist calculation: mismatched outcome identity")
	}
	if err := rejectManualOnlyMatchingEvaluation(result.Evidence); err != nil {
		return currentMatchingPublication{}, fmt.Errorf("publish current artist calculation: %w", err)
	}
	reviewOnly, err := matchingProviderRefreshReviewOnly(result.Evidence)
	if err != nil {
		return currentMatchingPublication{}, fmt.Errorf("publish current artist calculation: %w", err)
	}
	members, err := validateCurrentArtistResult(live, result, outcome)
	if err != nil {
		return currentMatchingPublication{}, err
	}
	live.Witness.Recovery = result.RecoveryVersion != 0
	witness, err := json.Marshal(live.Witness)
	if err != nil {
		return currentMatchingPublication{}, fmt.Errorf("publish current artist calculation: encode witness: %w", err)
	}
	publication := currentMatchingPublication{
		kind: MatchingArtistCurrentResultKind, order: order, live: live, members: members,
		evidence: result.Evidence, artistWitness: witness,
		reviewOnly: reviewOnly, outcome: outcome.Outcome,
		recordingUse: []currentMatchingRecordingUse{{phase: MatchingAcquisitionArtistRecordingHydration, ids: slices.Sorted(maps.Keys(live.RecordingIDs))}},
	}
	return publication, nil
}

// Mark which manifest requests sought a recording actually consumed by this
// calculation. The card may have arrived through another request, so preserve
// the original delivery outcome and retain this proof independently of the result.
func recordCurrentMatchingRecordingUse(ctx context.Context, tx bun.Tx, runID uuid.UUID, source ProviderSource, use currentMatchingRecordingUse) error {
	if len(use.ids) == 0 {
		return nil
	}
	if _, err := artistSearchWrite(tx, artistSearchDependencyMutation, `UPDATE matching_provider_dependency dependency
		SET current_calculation_recording_used=true
		FROM operation child
		WHERE dependency.parent_run_id=? AND dependency.request_id=child.id
		  AND NOT dependency.current_calculation_recording_used
		  AND child.kind='provider_recording_lookup' AND child.provider_source_id=?
		  AND child.provider_configuration_identity=?
		  AND child.provider_cache_key=dependency.cache_key
		  AND dependency.cache_key='recording-lookup:' || (child.input_snapshot->>'mbid')
		  AND (child.input_snapshot->>'mbid') IN (?)
		  AND EXISTS (
			SELECT 1 FROM matching_acquisition_phase phase
			WHERE phase.run_id=dependency.parent_run_id AND phase.phase=?
			  AND (?::integer IS NULL OR
				COALESCE(NULLIF(phase.output->'stage_index','null'::jsonb),phase.input->'stage_index')=to_jsonb(?::integer))
			  AND phase.output->'recording_lookups' @> jsonb_build_array(
				jsonb_build_object('request_id',child.id,'recording_id',child.input_snapshot->>'mbid'))
		  )`, runID, source.ID, source.ConfigurationIdentity, bun.List(use.ids), use.phase, use.stageIndex, use.stageIndex).Exec(ctx); err != nil {
		return fmt.Errorf("publish current matching calculation: record exact recording use: %w", err)
	}
	return nil
}

func (repository *SetupManagerRepository) lockCurrentMatchingPublication(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, attempt int, riverJobID int64, claim MatchingDeliveryClaim,
	groupID uuid.UUID, order, authorityRevision int64, jobKind string,
) (*Operation, error) {
	var committed int64
	err := tx.NewRaw(`SELECT generation.committed_current_artist_order
		FROM incoming_matching_generation generation
		JOIN matching_run_target target ON target.group_id=generation.group_id AND target.run_id=?
		WHERE generation.group_id=? AND (SELECT count(*) FROM matching_run_target WHERE run_id=?)=1
		FOR UPDATE OF generation`, runID, groupID, runID).Scan(ctx, &committed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrIncomingMatchConflict
	}
	if err != nil {
		return nil, fmt.Errorf("publish current matching calculation: lock target generation: %w", err)
	}
	operation, err := repository.lockCurrentMatchingPublicationDelivery(ctx, tx, runID, attempt, riverJobID, claim, jobKind)
	if err != nil || operation == nil {
		return operation, err
	}
	// A newer commit or manual authority wins even when inputs also changed:
	// an obsolete calculation cannot request fresh work for that change.
	if order <= committed {
		return nil, ErrIncomingMatchConflict
	}
	if err := lockCurrentMatchingPublicationResult(ctx, tx, groupID, authorityRevision); err != nil {
		return nil, err
	}
	return operation, nil
}

func (repository *SetupManagerRepository) lockCurrentMatchingPublicationDelivery(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, attempt int, riverJobID int64, claim MatchingDeliveryClaim, jobKind string,
) (*Operation, error) {
	// Match the delivery claim's row-lock order: River job, operation, run.
	var riverAttempt int
	err := tx.NewRaw(`SELECT attempt FROM river_job WHERE id=? AND state='running' AND
		(?='' OR (kind=? AND queue=? AND args=jsonb_build_object('operation_id',?::text))) FOR UPDATE`,
		riverJobID, jobKind, jobKind, MatchingLocalQueue, runID.String()).Scan(ctx, &riverAttempt)
	if errors.Is(err, sql.ErrNoRows) || err == nil && riverAttempt != claim.RiverAttempt {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("publish current artist calculation: lock River job: %w", err)
	}
	operation, err := repository.GetOperationForUpdate(ctx, tx, runID)
	if err != nil {
		return nil, err
	}
	if operation.Kind != "matching_evaluation_v1" || operation.State != "running" || operation.Attempt != attempt ||
		operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
		return nil, nil
	}
	var owner uuid.UUID
	err = tx.NewRaw(`SELECT id FROM matching_run run
		WHERE id=? AND operation_id=? AND state='running' AND quiesced_at IS NULL
			AND execution_epoch=? AND active_execution_epoch=? AND current_river_job_id=?
			AND active_river_job_id=? AND active_river_attempt=? AND immutable_plan->>'mode'='automatic'
			AND NOT EXISTS (SELECT 1 FROM manual_matching_admission WHERE run_id=run.id)
		FOR UPDATE`, runID, runID, claim.ExecutionEpoch, claim.ExecutionEpoch, riverJobID, riverJobID, claim.RiverAttempt).Scan(ctx, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("publish current artist calculation: lock active automatic run: %w", err)
	}
	var delivery int64
	err = tx.NewRaw(`SELECT id FROM matching_delivery WHERE run_id=? AND river_job_id=?
		AND operation_attempt=? AND consumed_at IS NULL FOR UPDATE`, runID, riverJobID, attempt).Scan(ctx, &delivery)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("publish current artist calculation: lock registered delivery: %w", err)
	}
	return operation, nil
}

func validateCurrentArtistResult(input CurrentArtistCalculationInput, result CurrentArtistCalculationResult, outcome persistedMatchingOutcome) (map[domain.MediaVariantID]IncomingGroupingCapture, error) {
	members := make(map[domain.MediaVariantID]IncomingGroupingCapture, len(result.MemberIDs))
	for _, capture := range input.Captures {
		if capture.VariantID == nil {
			return nil, ErrIncomingMatchConflict
		}
		if _, ok := members[*capture.VariantID]; !ok {
			members[*capture.VariantID] = capture
		}
	}
	seen := make(map[domain.MediaVariantID]bool, len(result.MemberIDs))
	for _, id := range result.MemberIDs {
		if _, ok := members[id]; !ok || seen[id] {
			return nil, errors.New("publish current artist calculation: invalid result member")
		}
		seen[id] = true
	}
	if len(seen) != len(members) {
		return nil, errors.New("publish current artist calculation: incomplete result members")
	}
	if outcome.Outcome != "unique" {
		return members, nil
	}
	decision, err := decodePersistedMatchingDecision(result.Evidence)
	if err != nil {
		return nil, fmt.Errorf("publish current artist calculation: %w", err)
	}
	for _, release := range input.Projection.Releases {
		if release.ProviderKey != decision.SelectedRelease.ProviderReleaseKey || release.ID != decision.SelectedRelease.ProviderReleaseID {
			continue
		}
		tracks := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack, len(release.Tracks))
		for _, track := range release.Tracks {
			tracks[track.ID] = track
		}
		for _, match := range decision.Assignments {
			track := tracks[match.ProviderTrackID]
			if !seen[match.FileMemberID] || track.ID == uuid.Nil || track.Medium+1 != match.Medium || track.Position+1 != match.Position {
				return nil, errors.New("publish current artist calculation: assignment outside evaluated scope")
			}
		}
		return members, nil
	}
	return nil, errors.New("publish current artist calculation: selected release outside evaluated shortlist")
}

func lockCurrentMatchingPublicationResult(ctx context.Context, tx bun.Tx, groupID uuid.UUID, authorityRevision int64) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+groupID.String()); err != nil {
		return fmt.Errorf("publish current artist calculation: lock evaluation: %w", err)
	}
	var manual bool
	err := tx.NewRaw(`SELECT matching_authority_mode='manual_review' AND matching_authority_revision=?
		FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, authorityRevision, groupID).Scan(ctx, &manual)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("publish current artist calculation: read previous result authority: %w", err)
	}
	if manual {
		return ErrIncomingMatchConflict
	}
	return nil
}

type currentMatchingPublication struct {
	artistScoreKey  string
	artistResumed   bool
	recheck         bool
	kind            string
	order           int64
	live            CurrentArtistCalculationInput
	members         map[domain.MediaVariantID]IncomingGroupingCapture
	evidence        json.RawMessage
	artistWitness   json.RawMessage
	fallbackWitness json.RawMessage
	reviewOnly      bool
	outcome         string
	recordingUse    []currentMatchingRecordingUse
	tail            *fallbackPublishTail
}

type currentMatchingRecordingUse struct {
	phase      string
	stageIndex *int
	ids        []string
}

func (repository *SetupManagerRepository) commitCurrentMatchingResult(ctx context.Context, tx bun.Tx, attempt *editionAttempt, operation *Operation,
	riverJobID int64, claim MatchingDeliveryClaim, publication currentMatchingPublication,
) error {
	groupID := publication.live.GroupID
	var admitted int64
	if err := tx.NewRaw(`SELECT COALESCE(reconciliation_generation,0) FROM matching_run_target
		WHERE run_id=? AND group_id=?`, operation.ID, groupID).Scan(ctx, &admitted); err != nil {
		return err
	}
	if admitted > 0 && publication.outcome == "unique" && !publication.reviewOnly {
		var err error
		ctx, err = attempt.beginSecondary(ctx, tx, groupID, "musicbrainz")
		if err != nil {
			return err
		}
	}
	if publication.artistScoreKey != "" {
		if err := clearAutomaticScore(ctx, tx, groupID, publication.artistScoreKey, riverJobID); err != nil {
			return err
		}
		if publication.artistResumed {
			// The run is already locked. Its settlement below owns the
			// revision bump, and both writes follow the secondary savepoint.
			if err := writeCurrentMatchingRow(ctx, tx, "clear published artist decision",
				`UPDATE matching_run SET pending_artist_decision=NULL
				WHERE id=? AND current_river_job_id=? AND pending_artist_decision IS NOT NULL`, operation.ID, riverJobID); err != nil {
				return err
			}
		}
	} else if publication.kind == MatchingFallbackCurrentResultKind {
		if err := releaseAutomaticScore(ctx, tx, groupID, riverJobID); err != nil {
			return err
		}
	}
	publication.tail.enter("persist")
	if err := repository.storeCurrentMatchingResult(ctx, tx, operation.ID, admitted, publication); err != nil {
		return err
	}
	publication.tail.enter("settle")
	return settleMatchingEvaluationDelivery(ctx, tx, operation, riverJobID, claim.ExecutionEpoch, "succeeded")
}

func (repository *SetupManagerRepository) storeCurrentMatchingResult(ctx context.Context, tx bun.Tx, runID uuid.UUID, admitted int64, publication currentMatchingPublication) error {
	groupID := publication.live.GroupID
	revision := uuid.NewString()
	if err := persistCurrentMatchingResult(ctx, tx, runID, revision, publication); err != nil {
		return err
	}
	publication.tail.enter("catalog")
	if _, err := artistSearchWrite(tx, artistSearchGenerationMutation, `UPDATE incoming_matching_generation SET committed_current_artist_order=? WHERE group_id=?`,
		publication.order, groupID).Exec(ctx); err != nil {
		return fmt.Errorf("publish current matching calculation: update committed order: %w", err)
	}
	if admitted > 0 {
		generation, err := lockAutomaticLocalFallbackGeneration(ctx, tx, "publish matching result", groupID, admitted)
		if err != nil {
			return err
		}
		if generation.CurrentRunID == nil || *generation.CurrentRunID != runID {
			return ErrIncomingMatchConflict
		}
		candidates := NewIncomingMatchCandidateRepository(repository.db).WithRiverInserter(repository.riverInserter).
			WithAutomaticAlbumPublicationScorer(repository.localAlbumScorer)
		candidates.SetSecondaryScorer(repository.secondaryScorer)
		err = repository.resolveCatalogSelectionTx(ctx, tx, candidates, groupID, generation, false)
		if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			// Local evidence changed after admission. Keep the MB result and
			// arrange a fresh decision even if the request was already ACKed.
			err = refreshCatalogChoiceTx(ctx, tx, runID, groupID)
		}
		if err != nil {
			return err
		}
		if !publication.reviewOnly && !publication.recheck {
			source := publication.live.Projection.Source
			if err := catalogSearchSucceededTx(ctx, tx, groupID, "musicbrainz", &source.ID, &source.ConfigurationIdentity, runID); err != nil {
				return err
			}
		}
	} else if !publication.reviewOnly && publication.outcome == "unique" {
		// Explicit refreshes have no reconciliation generation or Local branch.
		if err := repository.enqueueCurrentMatchingApplyTx(ctx, tx, runID, groupID, revision, publication.kind); err != nil {
			return err
		}
	} else if err := recordScanPipelineMatchingReview(ctx, tx, runID, groupID); err != nil {
		return err
	}
	publication.tail.enter("recording_use")
	for _, use := range publication.recordingUse {
		if err := recordCurrentMatchingRecordingUse(ctx, tx, runID, publication.live.Projection.Source, use); err != nil {
			return err
		}
	}
	return nil
}

func persistCurrentMatchingResult(ctx context.Context, tx bun.Tx, runID uuid.UUID, revision string, publication currentMatchingPublication) error {
	input := publication.live
	groupID := input.GroupID
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(publication.evidence, &fields); err != nil {
		return fmt.Errorf("publish current artist calculation: read result evidence: %w", err)
	}
	threshold, err := CanonicalMatchingLayoutThreshold(input.PairThreshold)
	if err != nil {
		return err
	}
	fields["layout_pair_threshold"] = json.RawMessage(`"` + threshold + `"`)
	evidence, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("publish current artist calculation: encode result evidence: %w", err)
	}
	if _, err := tx.NewRaw(`DELETE FROM incoming_match_evaluation WHERE group_id=?`, groupID).Exec(ctx); err != nil {
		return fmt.Errorf("publish current artist calculation: remove previous result: %w", err)
	}
	source := input.Projection.Source
	// Legacy fence columns intentionally use their NULL defaults. The old
	// non-null revision columns are retained only for header compatibility.
	if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation
		(group_id,evaluation_revision,evaluation_evidence,group_revision,groups_revision,grouping_epoch,
		provider_source_id,provider_id,provider_configuration_identity,provider_namespace,provider_endpoint,
		matching_authority_mode,matching_authority_revision,fence_version,target_run_id,result_kind,calc_order,current_artist_input,current_fallback_input)
		VALUES (?,?,?::jsonb,?,?,?,?,?,?,?,?,'automatic',?,3,?,?,?,?::jsonb,?::jsonb)`,
		groupID, revision, string(evidence), input.GroupRevision, input.Witness.ActiveGroupRevision, input.GroupingEpoch,
		source.ID, source.ProviderID, source.ConfigurationIdentity, source.Namespace, source.Endpoint,
		input.AuthorityRevision, runID, publication.kind, publication.order, nullableJSON(publication.artistWitness), nullableJSON(publication.fallbackWitness)).Exec(ctx); err != nil {
		return fmt.Errorf("publish current artist calculation: insert result header: %w", err)
	}
	for memberID, capture := range publication.members {
		if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation_member (group_id,file_member_id,work_id)
			VALUES (?,?,?)`, groupID, memberID, capture.WorkID).Exec(ctx); err != nil {
			return fmt.Errorf("publish current artist calculation: insert evaluated member: %w", err)
		}
	}
	for _, location := range input.Locations {
		if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation_location
			(group_id,file_member_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
			VALUES (?,?,?,?,?,?,?,?,?)`, groupID, location.VariantID, location.RootID, location.LocationID, location.ConfiguredPath,
			location.InventoryPath, location.RelativePath, location.SizeBytes, fileversion.NormalizeMTime(location.Mtime)).Exec(ctx); err != nil {
			return fmt.Errorf("publish current artist calculation: insert evaluated location: %w", err)
		}
	}
	return notifyIncomingGroups(ctx, tx, false, false, groupID)
}
