package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

type FallbackArtistCatalogArgs struct {
	RunID uuid.UUID `json:"run_id"`
}

func (FallbackArtistCatalogArgs) Kind() string { return "matching_fallback_artist_catalog_v1" }

type FallbackArtistDelivery struct {
	FallbackArtistCatalogArgs
	JobID       int64
	Attempt     int
	AttemptedAt time.Time
}

type FallbackArtistInput struct {
	Deadline time.Time
	Source   AutomaticFallbackProviderSource
	Members  []MatchingAcquisitionCapturedMember
	Stage    policy.TypedFallbackQueryStage
}

// River can reuse an attempt number after rescue. Record only the exact
// dispatched execution, never an exception string or a provider response.
func (repository *SetupManagerRepository) RecordFallbackArtistOutage(ctx context.Context, job FallbackArtistDelivery) error {
	_, err := repository.db.NewRaw(`UPDATE river_job j SET metadata=jsonb_set(j.metadata,'{artist_catalog_outage}',
		jsonb_build_object('attempt',j.attempt,'started_us',(extract(epoch FROM j.attempted_at)*1000000)::bigint,
			'operation_attempt',parent.attempt,'sends',d.attempts))
		FROM operation parent, provider_musicbrainz_delivery d
		WHERE parent.id=? AND parent.state IN ('queued','running') AND j.id=? AND j.kind=? AND j.queue=?
			AND j.args=jsonb_build_object('run_id',parent.id::text) AND j.state='running'
			AND j.attempt=? AND j.attempted_at=? AND d.obligation=j.metadata->>'mb_scope'
			AND d.job_id=j.id AND d.state='failed' AND d.unavailable AND d.attempts=?`,
		job.RunID, job.JobID, job.Kind(), MusicBrainzFetchQueue, job.Attempt, job.AttemptedAt, MusicBrainzLookupAttemptLimit).Exec(ctx)
	return err
}

type artistCatalogJob struct {
	State       string
	Attempt     int
	AttemptedAt *time.Time
	Outage      json.RawMessage
}

func (job artistCatalogJob) exhaustedOutage(operationAttempt int) bool {
	var marker struct {
		Sends            int   `json:"sends"`
		Attempt          int   `json:"attempt"`
		StartedUS        int64 `json:"started_us"`
		OperationAttempt int   `json:"operation_attempt"`
	}
	return job.State == "cancelled" && job.Attempt > 0 &&
		job.AttemptedAt != nil && json.Unmarshal(job.Outage, &marker) == nil &&
		marker.Sends == MusicBrainzLookupAttemptLimit && marker.Attempt == job.Attempt && marker.StartedUS == job.AttemptedAt.UnixMicro() &&
		marker.OperationAttempt == operationAttempt && operationAttempt > 0
}

// The discovery job owns only its stage fact. Recheck the exact running
// attempt and target on both sides of HTTP, without holding locks during I/O.
func (repository *SetupManagerRepository) FallbackArtistCatalog(ctx context.Context, job FallbackArtistDelivery, result *MatchingFallbackStageFact) (*FallbackArtistInput, error) {
	var input *FallbackArtistInput
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, job.RunID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && route.Phase != MatchingAcquisitionCurrentFallbackWait {
			return nil
		}
		if err != nil {
			return err
		}
		var intent MatchingAcquisitionIntent
		var plan policy.TypedFallbackQueryPlan
		if json.Unmarshal(route.Intent, &intent) != nil || intent.FallbackProviderSource == nil || json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil {
			return errors.New("invalid artist catalog intent")
		}
		selection, err := route.selection(plan)
		if err != nil || selection.ArtistJobID != job.JobID || selection.StageIndex == nil {
			return err
		}
		index := *selection.StageIndex
		stage := plan.Stages[index]
		if stage.Kind != policy.ArtistCatalogStage {
			return errors.New("unexpected artist catalog stage")
		}
		target, err := readFallbackTarget(ctx, tx, job.RunID, route, intent, plan)
		if err != nil {
			return err
		}
		if target.Witness.TargetSHA256 != selection.ArtistTarget {
			return nil
		}
		generation, err := lockCurrentFallbackGeneration(ctx, tx, job.RunID, route.GroupID)
		if err != nil || !generation.Owned || generation.Superseded {
			return err
		}
		var claimed int64
		err = tx.NewRaw(`SELECT j.id FROM river_job j JOIN matching_acquisition a ON a.run_id=? AND a.current_phase=?
			JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision
				AND p.input->>'artist_job_id'=j.id::text AND p.input->>'artist_target'=? AND p.input->>'stage_index'=?::text
			JOIN matching_run r ON r.id=a.run_id AND r.quiesced_at IS NULL
			JOIN operation parent ON parent.id=r.operation_id AND parent.attempt=? AND parent.state IN ('queued','running')
			WHERE j.id=? AND j.kind=? AND j.queue=? AND j.state='running' AND j.attempt=? AND j.attempted_at=?
			AND j.args=jsonb_build_object('run_id',a.run_id::text) FOR UPDATE OF j,a`,
			job.RunID, route.Phase, selection.ArtistTarget, index, selection.ArtistOperationAttempt, job.JobID, job.Kind(), MusicBrainzFetchQueue, job.Attempt, job.AttemptedAt).Scan(ctx, &claimed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		saved, err := readMatchingFallbackStageFact(ctx, tx, job.RunID, index)
		if err != nil || saved != nil {
			return err
		}
		// Artist discovery has no independent lookup budget. Fence both
		// the initial dispatch and acceptance of its stage fact.
		if route.StartedAt == nil {
			return nil
		}
		deadline := route.StartedAt.Add(matchingRecordingHydrationTimeout)
		if !time.Now().Before(deadline) {
			return nil
		}
		if result == nil {
			input = &FallbackArtistInput{Deadline: deadline,
				Source: AutomaticFallbackProviderSource(*intent.FallbackProviderSource), Members: MatchingMembersFromCaptures(target.Captures), Stage: stage}
			return nil
		}
		if result.Stage != stage || result.validate() != nil {
			return errors.New("artist catalog result differs from the accepted plan")
		}
		if err := validateArtistCatalogTarget(ctx, tx, target, result.Artist); err != nil {
			if errors.Is(err, ErrCurrentFallbackScopeChanged) {
				// No fact has been accepted yet. Retry discovery on the provider queue.
				return ErrMatchingCanonicalDependenciesStale
			}
			return err
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		return insertMatchingFallbackStageFact(ctx, tx, job.RunID, index, *result)
	})
	if errors.Is(err, ErrCurrentFallbackScopeChanged) || errors.Is(err, ErrIncomingMatchConflict) {
		// The durable fallback wake owns replanning.
		return nil, nil
	}
	return input, err
}

func validateArtistCatalogTarget(ctx context.Context, tx bun.Tx, target CurrentArtistCalculationInput, artist *policy.ArtistCatalogEvidence) error {
	if artist.Reason == "artist_search_no_results" {
		tags, err := MatchingCapturedTagSets(MatchingMembersFromCaptures(target.Captures))
		if err != nil {
			return err
		}
		stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, tags)
		if (len(stages) > 0) != (artist.Recovery != nil) || artist.Recovery != nil && !policy.MatchRecoveryReceipts(stages, artist.Recovery.Receipts[1:]) {
			return ErrCurrentFallbackScopeChanged
		}
	}
	if deps := artist.Dependencies; deps != nil {
		source := target.Projection.Source
		if deps.Scope.ProviderSourceID != source.ID || deps.Scope.ConfigurationIdentity != source.ConfigurationIdentity {
			return ErrCurrentFallbackScopeChanged
		}
		if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
			if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
				return ErrCurrentFallbackScopeChanged
			}
			return err
		}
	}
	return nil
}
