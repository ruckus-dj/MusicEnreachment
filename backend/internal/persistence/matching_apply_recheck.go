package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// A stale receipt closes the old Apply. Its request identifies the sole
// successor, but carries neither a graph nor permission to publish it.
func (repository *SetupManagerRepository) dispatchMatchingRecheck(ctx context.Context, tx bun.Tx, intent currentArtistApplyIntent, key string) error {
	if !validSHA256(key) {
		return ErrIncomingMatchConflict
	}
	var blocked bool
	if err := tx.NewRaw(`SELECT jsonb_exists(blocked_mb_scores, ?) FROM incoming_matching_generation
		WHERE group_id=? FOR UPDATE`, key, intent.GroupID).Scan(ctx, &blocked); err != nil || blocked {
		return err
	}
	return insertMatchingRecheck(ctx, tx, repository.riverInserter, intent.ApplyOperationID, 0)
}

func insertMatchingRecheck(ctx context.Context, tx bun.Tx, client RiverInserter, id uuid.UUID, previous int64) error {
	if client == nil {
		return errors.New("matching recheck requires a River inserter")
	}
	args := CurrentArtistCalculationJobArgs{OperationID: id, Recheck: true}
	next, err := client.InsertTx(ctx, tx.Tx, args, nil)
	if err != nil {
		return err
	}
	if next == nil || next.Job == nil || next.Job.ID < 1 || next.Job.State != "available" {
		return errors.New("matching recheck requires an available delivery")
	}
	var registered bool
	return tx.NewRaw(`UPDATE matching_apply_request SET recheck_job_id=?, recheck_claimed=false
		WHERE apply_operation_id=? AND COALESCE(recheck_job_id,0)=? RETURNING true`,
		next.Job.ID, id, previous).Scan(ctx, &registered)
}

// Replace only a lost, unclaimed delivery. A claimed calculation without a
// committed result retains its veto. A stale recovery observation cannot
// clear or replace a successor.
func recoverMatchingRechecks(ctx context.Context, db bun.IDB, client RiverInserter, jobID int64) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var rows []struct {
			ID      uuid.UUID
			Job     int64
			Missing bool
			Claimed bool
		}
		if err := tx.NewRaw(`SELECT r.apply_operation_id AS id, r.recheck_job_id AS job,
			j.id IS NULL AS missing, r.recheck_claimed AS claimed
			FROM matching_apply_request r LEFT JOIN river_job j ON j.id=r.recheck_job_id
			WHERE r.recheck_job_id IS NOT NULL AND (?=0 OR r.recheck_job_id=?)
			AND (j.id IS NULL OR j.state IN ('completed','discarded','cancelled'))
			ORDER BY r.apply_operation_id FOR UPDATE OF r`, jobID, jobID).Scan(ctx, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			// A concurrent recovery can replace r while the join still sees
			// the previous River snapshot. Re-read after locking the request.
			var terminal bool
			if err := tx.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM river_job WHERE id=?),
				EXISTS(SELECT 1 FROM river_job WHERE id=? AND state IN ('completed','discarded','cancelled'))`,
				row.Job, row.Job).Scan(ctx, &row.Missing, &terminal); err != nil {
				return err
			}
			if !row.Missing && !terminal {
				continue
			}
			if row.Missing && !row.Claimed {
				if err := insertMatchingRecheck(ctx, tx, client, row.ID, row.Job); err != nil {
					return err
				}
			} else if err := releaseMatchingRecheck(ctx, tx, row.ID, row.Job); err != nil {
				return err
			}
		}
		return nil
	})
}

func releaseMatchingRecheck(ctx context.Context, tx bun.Tx, id uuid.UUID, jobID int64) error {
	var released bool
	return tx.NewRaw(`UPDATE matching_apply_request SET recheck_job_id=NULL,recheck_claimed=false
		WHERE apply_operation_id=? AND recheck_job_id=? RETURNING true`, id, jobID).Scan(ctx, &released)
}

type MatchingReevaluation func(context.Context, CurrentArtistCalculationInput, IncomingMatchEvaluationHeader) (json.RawMessage, error)

func (repository *SetupManagerRepository) ReevaluateMatching(ctx context.Context, id uuid.UUID, jobID int64, attempt int, project MatchingApplyKey, score MatchingReevaluation) error {
	var raw string
	err := repository.db.NewRaw(`SELECT op.input_snapshot::text FROM matching_apply_request r
		JOIN matching_apply_receipt receipt USING (apply_operation_id, group_id)
		JOIN operation op ON op.id=r.apply_operation_id
		WHERE r.apply_operation_id=? AND r.recheck_job_id=? AND NOT r.recheck_claimed AND receipt.outcome='stale'
		AND op.kind=? AND op.state='succeeded'`, id, jobID, MatchingApplyOperationKind).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	intent, err := decodeCurrentArtistApplyIntent(json.RawMessage(raw), id)
	if err != nil {
		return err
	}
	check, err := repository.checkMatchingApply(ctx, intent, project, true)
	if err != nil {
		return err
	}
	state := matchingRecheck{intent: intent, check: check, jobID: jobID, attempt: attempt}
	if err := repository.db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
		return repository.fenceMatchingRecheck(ctx, tx, nil, &state)
	}); err != nil || state.start.Order == 0 {
		return err
	}
	if state.key == savedAutomaticScoreKey(state.check.header) {
		state.evidence = state.check.header.EvaluationEvidence
	} else {
		state.evidence, err = score(ctx, state.start.CurrentArtistCalculationInput, state.check.header)
	}
	// No publication has started. A confirmed shutdown can transfer the
	// request. Once publication starts, its outcome may be unknown.
	if ctx.Err() == context.Canceled && (err == nil || err == context.Canceled) {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return repository.db.RunInTx(finish, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := clearAutomaticScore(ctx, tx, intent.GroupID, state.key, jobID); err != nil {
				return err
			}
			return insertMatchingRecheck(ctx, tx, repository.riverInserter, id, jobID)
		})
	}
	if err != nil {
		return err
	}
	return runEditionTx(ctx, repository.db, nil, func(tx bun.Tx, edition *editionAttempt) error {
		return repository.fenceMatchingRecheck(ctx, tx, edition, &state)
	})
}

type matchingRecheck struct {
	intent   currentArtistApplyIntent
	check    matchingApplyCheck
	jobID    int64
	attempt  int
	start    CurrentArtistCalculationStart
	key      string
	evidence json.RawMessage
}

// Both phases fence the same River execution and immutable request. Only
// publication has an edition attempt. Scoring happens between transactions.
func (repository *SetupManagerRepository) fenceMatchingRecheck(ctx context.Context, tx bun.Tx, edition *editionAttempt, state *matchingRecheck) error {
	intent, check := state.intent, &state.check
	id, jobID, attempt := intent.ApplyOperationID, state.jobID, state.attempt
	commit := edition != nil
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return err
	}
	if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{intent.GroupID}, true, false); err != nil {
		return err
	}
	var owner bool
	err := tx.NewRaw(`SELECT true FROM matching_apply_request r JOIN river_job j ON j.id=r.recheck_job_id
		WHERE r.apply_operation_id=? AND r.group_id=? AND r.parent_run_id=? AND r.evaluation_revision=?
		AND r.recheck_claimed=? AND j.id=? AND j.attempt=? AND j.state='running' AND j.kind=? AND j.queue=?
		AND j.args=jsonb_build_object('operation_id',?::text,'recheck',true)
		FOR UPDATE OF r,j`, id, intent.GroupID, intent.ParentRunID, intent.EvaluationRevision, commit,
		jobID, attempt, (CurrentArtistCalculationJobArgs{}).Kind(), MatchingLocalQueue, id.String()).Scan(ctx, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	check.generation = 0
	input, current, err := repository.verifyMatchingApply(ctx, tx, intent, check)
	if err != nil {
		return err
	}
	if commit {
		if current && check.key == state.key && check.generation > 0 {
			ctx, err = edition.beginSecondary(ctx, tx, intent.GroupID, "musicbrainz")
			if err != nil {
				return err
			}
		}
		if err := clearAutomaticScore(ctx, tx, intent.GroupID, state.key, jobID); err != nil {
			return err
		}
	}
	if !current {
		return releaseMatchingRecheck(ctx, tx, id, jobID)
	}
	if !commit {
		claimed, err := reserveAutomaticScore(ctx, tx, intent.GroupID, check.key, jobID)
		if err != nil {
			return err
		}
		if !claimed {
			return releaseMatchingRecheck(ctx, tx, id, jobID)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE matching_apply_request SET recheck_claimed=true WHERE apply_operation_id=?`, id); err != nil {
			return err
		}
		state.start.CurrentArtistCalculationInput, state.key = input, check.key
		return tx.NewRaw(`SELECT nextval('public.incoming_match_calculation_start_seq')`).Scan(ctx, &state.start.Order)
	}
	if err := releaseMatchingRecheck(ctx, tx, id, jobID); err != nil {
		return err
	}
	if check.key != state.key {
		return repository.dispatchMatchingRecheck(ctx, tx, intent, check.key)
	}
	return repository.publishMatchingRecheck(ctx, tx, intent, *check, input, state.start.Order, state.evidence)
}

// Reserve before starting. A timeout, SQL error or unknown completion cannot
// erase a previous veto, even if the group later returns to an older graph.
func reserveAutomaticScore(ctx context.Context, tx bun.IDB, groupID uuid.UUID, key string, jobID int64) (bool, error) {
	var claimed bool
	err := tx.NewRaw(`UPDATE incoming_matching_generation SET blocked_mb_scores=blocked_mb_scores || jsonb_build_object(?::text,?::bigint)
		WHERE group_id=? AND NOT jsonb_exists(blocked_mb_scores, ?) RETURNING true`, key, jobID, groupID, key).Scan(ctx, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return claimed, err
}

func clearAutomaticScore(ctx context.Context, tx bun.Tx, groupID uuid.UUID, key string, jobID int64) error {
	var cleared bool
	return tx.NewRaw(`UPDATE incoming_matching_generation SET blocked_mb_scores=blocked_mb_scores-?::text
		WHERE group_id=? AND blocked_mb_scores->>?::text=?::text RETURNING true`, key, groupID, key, jobID).Scan(ctx, &cleared)
}

func (repository *SetupManagerRepository) publishMatchingRecheck(ctx context.Context, tx bun.Tx, intent currentArtistApplyIntent, check matchingApplyCheck,
	input CurrentArtistCalculationInput, order int64, evidence json.RawMessage,
) error {
	var committed int64
	if err := tx.NewRaw(`SELECT committed_current_artist_order FROM incoming_matching_generation
		WHERE group_id=? FOR UPDATE`, intent.GroupID).Scan(ctx, &committed); err != nil {
		return err
	}
	if committed >= order {
		return nil
	}
	if err := lockCurrentMatchingPublicationResult(ctx, tx, intent.GroupID, input.AuthorityRevision); err != nil {
		return err
	}
	header := check.header
	header.EvaluationEvidence = evidence
	if savedAutomaticScoreKey(header) != check.key {
		return errors.New("matching recheck score projection changed")
	}
	outcome, err := decodeMatchingApplyOutcome(evidence)
	if err != nil || outcome.GroupID != intent.GroupID {
		return ErrIncomingMatchConflict
	}
	if err := rejectManualOnlyMatchingEvaluation(evidence); err != nil {
		return err
	}
	result := CurrentArtistCalculationResult{Evidence: evidence}
	for _, capture := range input.Captures {
		if capture.VariantID == nil {
			return ErrIncomingMatchConflict
		}
		if !slices.Contains(result.MemberIDs, *capture.VariantID) {
			result.MemberIDs = append(result.MemberIDs, *capture.VariantID)
		}
	}
	members, err := validateCurrentArtistResult(input, result, outcome)
	if err != nil {
		return err
	}
	publication := currentMatchingPublication{
		kind: intent.Mode, order: order, live: input, members: members, evidence: evidence,
		outcome: outcome.Outcome, recheck: true,
	}
	if header.CurrentArtistInput != nil {
		witness := input.Witness
		witness.Recovery = header.CurrentArtistInput.Recovery
		publication.artistWitness, err = json.Marshal(witness)
	} else {
		publication.fallbackWitness, err = refreshedFallbackWitness(input, header, outcome)
	}
	if err != nil {
		return err
	}
	return repository.storeCurrentMatchingResult(ctx, tx, intent.ParentRunID, check.generation, publication)
}

// Search facts retain their provenance. Recompute the graph and rank witnesses
// for each original stage, including all losing candidates.
func refreshedFallbackWitness(input CurrentArtistCalculationInput, header IncomingMatchEvaluationHeader, outcome persistedMatchingOutcome) (json.RawMessage, error) {
	w := *header.CurrentFallbackInput
	w.ScoredStages = slices.Clone(w.ScoredStages)
	w.ActiveGroupRevision = input.Witness.ActiveGroupRevision
	w.TargetSHA256 = input.Witness.TargetSHA256
	w.SelectedStageIndex = nil
	var selected string
	if outcome.Outcome == "unique" {
		decision, err := decodePersistedMatchingDecision(header.EvaluationEvidence)
		if err != nil {
			return nil, err
		}
		selected = decision.SelectedRelease.ProviderReleaseKey
	}
	indices := make(map[string]int, len(input.Projection.Releases))
	for i, release := range input.Projection.Releases {
		indices[release.ProviderKey] = i
	}
	for i := range w.ScoredStages {
		stage := &w.ScoredStages[i]
		part := input
		part.Materializations = nil
		part.Projection.Releases = nil
		for _, key := range stage.RankedReleaseIDs {
			j, ok := indices[key]
			if !ok {
				return nil, ErrIncomingMatchConflict
			}
			if key == selected && w.SelectedStageIndex == nil {
				w.SelectedStageIndex = &stage.StageIndex
			}
			part.Materializations = append(part.Materializations, input.Materializations[j])
			part.Projection.Releases = append(part.Projection.Releases, input.Projection.Releases[j])
		}
		var err error
		stage.EffectiveGraphSHA256, err = currentArtistGraphDigest(part)
		if err != nil {
			return nil, err
		}
		stage.RankInputsSHA256, err = currentFallbackRankInputsSHA256(input.ScoringCaptures, part.Projection.Releases)
		if err != nil {
			return nil, err
		}
	}
	if selected != "" && w.SelectedStageIndex == nil {
		return nil, ErrIncomingMatchConflict
	}
	return json.Marshal(w)
}

var ErrAutomaticScoreBlocked = errors.New("matching calculation already started for these inputs")

func (repository *SetupManagerRepository) ReserveAutomaticScore(ctx context.Context, groupID uuid.UUID, key string, jobID int64) error {
	if groupID == uuid.Nil || jobID < 1 || !validSHA256(key) {
		return ErrIncomingMatchConflict
	}
	ok, err := reserveAutomaticScore(ctx, repository.db, groupID, key, jobID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrAutomaticScoreBlocked
	}
	return nil
}

func releaseAutomaticScore(ctx context.Context, db bun.IDB, groupID uuid.UUID, jobID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE incoming_matching_generation g SET blocked_mb_scores=(
		SELECT COALESCE(jsonb_object_agg(k,v),'{}'::jsonb) FROM jsonb_each(g.blocked_mb_scores) e(k,v)
		WHERE v<>to_jsonb(?::bigint)) WHERE group_id=? AND blocked_mb_scores<>'{}'::jsonb`, jobID, groupID)
	return err
}

func (repository *SetupManagerRepository) ReleaseAutomaticScore(ctx context.Context, groupID uuid.UUID, jobID int64) error {
	return releaseAutomaticScore(ctx, repository.db, groupID, jobID)
}
