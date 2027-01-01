package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// ErrCurrentFallbackScopeChanged means the current provider or logical query
// no longer matches the scope in which this run's search facts were accepted.
var ErrCurrentFallbackScopeChanged = fmt.Errorf("current fallback query scope changed: %w", ErrIncomingMatchConflict)

type CurrentFallbackRanker func([]IncomingGroupingCapture, []catalogdb.MatchingRelease) ([]string, error)

type CurrentFallbackStageInput struct {
	Index      int
	Fact       MatchingFallbackStageFact
	Shortlist  []string
	Projection ProviderMatchingSnapshot
	Witness    CurrentFallbackScoredStageV1
	Target     CurrentArtistCalculationInput // Selected graph and materialization for the common writer.
}

// CurrentFallbackCalculationInput is detached from its delivery. On exhaustion
// all stages have complete scoring cards. The final stage's release/track
// inventory is retained separately for review.
type CurrentFallbackCalculationInput struct {
	Target          CurrentArtistCalculationInput
	Stages          []CurrentFallbackStageInput
	ReviewInventory []catalogdb.MatchingRelease
	Exhausted       bool
	PlanSHA256      string
	NextStage       *policy.TypedFallbackQueryStage
}

type CurrentFallbackCalculationStart struct {
	CurrentFallbackCalculationInput
	Pending  *ArtistScoreDecision `json:"-"`
	Order    int64
	Revision int64
}

type CurrentFallbackCalculationResult struct {
	Scored     *ArtistScoreDecision `json:"-"`
	RecheckKey FallbackScoreKey     `json:"-"`
	Witness    CurrentFallbackInputV1
	MemberIDs  []domain.MediaVariantID
	Evidence   json.RawMessage
}

type currentFallbackStageRanker func(int, []IncomingGroupingCapture, []catalogdb.MatchingRelease) ([]string, error)

func currentFallbackRanker(rank CurrentFallbackRanker) currentFallbackStageRanker {
	if rank == nil {
		return nil
	}
	return func(_ int, captures []IncomingGroupingCapture, releases []catalogdb.MatchingRelease) ([]string, error) {
		return rank(captures, releases)
	}
}

type currentFallbackCalculationRoute struct {
	commitRead bool
	decision   *pendingArtistDecision
	Pending    json.RawMessage `bun:"pending_artist_decision"`
	Generation int64           `bun:"target_generation"`
	Authority  int64           `bun:"authority_revision"`
	Attempt    int             `bun:"attempt"`
	CurrentJob *int64          `bun:"current_river_job_id"`
	StartedAt  *time.Time      `bun:"started_at"`
	GroupID    uuid.UUID       `bun:"group_id"`
	Phase      string          `bun:"phase"`
	Revision   int64           `bun:"revision"`
	PhaseInput json.RawMessage `bun:"input"`
	Intent     json.RawMessage `bun:"intent"`
}

type currentFallbackSelection struct {
	StageIndex             *int   `json:"stage_index"`
	FinalRecheck           int    `json:"final_recheck,omitempty"`
	ArtistJobID            int64  `json:"artist_job_id,omitempty"`
	ArtistOperationAttempt int    `json:"artist_operation_attempt,omitempty"`
	ArtistTarget           string `json:"artist_target,omitempty"`
}

func (route currentFallbackCalculationRoute) selection(plan policy.TypedFallbackQueryPlan) (currentFallbackSelection, error) {
	var selection currentFallbackSelection
	if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
		return selection, fmt.Errorf("decode current fallback stage: %w", err)
	}
	if selection.StageIndex == nil {
		if len(plan.Stages) == 0 {
			return selection, nil
		}
	} else if *selection.StageIndex >= 0 && *selection.StageIndex < len(plan.Stages) {
		return selection, nil
	}
	return selection, errors.New("current fallback stage is outside the logical query plan")
}

func readCurrentFallbackCalculationRoute(ctx context.Context, tx bun.Tx, runID uuid.UUID) (currentFallbackCalculationRoute, error) {
	var route currentFallbackCalculationRoute
	err := tx.NewRaw(`SELECT parent.started_at,target.group_id,phase.phase,phase.revision,phase.input,acquisition.intent,
		run.pending_artist_decision,target.target_generation,target.authority_revision,parent.attempt,run.current_river_job_id
		FROM matching_acquisition acquisition
		JOIN matching_run run ON run.id=acquisition.run_id
		JOIN operation parent ON parent.id=run.operation_id
		JOIN matching_acquisition_phase phase ON phase.run_id=run.id AND phase.revision=acquisition.revision AND phase.phase=acquisition.current_phase
		JOIN matching_run_target target ON target.run_id=run.id
		WHERE run.id=? AND run.operation_id=run.id AND run.quiesced_at IS NULL
			AND acquisition.intent_version=3 AND run.immutable_plan->>'mode'='automatic'
			AND (SELECT count(*) FROM matching_run_target WHERE run_id=run.id)=1`, runID).Scan(ctx, &route)
	if err == nil && len(route.Pending) != 0 && currentFallbackDeliveryKind(route.Phase) != "" {
		route.decision, err = route.decodeDecision(runID)
	}
	return route, err
}

type CurrentFallbackInputMissing struct {
	StageIndex  int
	Search      bool
	Releases    []string
	Recordings  []string
	Layouts     []catalogdb.MatchingRelease
	Unqueued    []string
	Browse      bool
	ReplayProbe bool
	factSHA256  string
	rankSHA256  string
	required    []string
}

func (missing CurrentFallbackInputMissing) Error() string {
	return "current fallback calculation inputs are not ready"
}

func (repository *SetupManagerRepository) ReadCurrentFallbackCalculationStart(ctx context.Context, runID uuid.UUID, rank CurrentFallbackRanker) (CurrentFallbackCalculationStart, error) {
	return repository.readCurrentFallbackInputs(ctx, runID, rank, true)
}

func (repository *SetupManagerRepository) ReadCurrentFallbackReadiness(ctx context.Context, runID uuid.UUID, rank CurrentFallbackRanker) (CurrentFallbackCalculationStart, error) {
	return repository.readCurrentFallbackInputs(ctx, runID, rank, false)
}

func (repository *SetupManagerRepository) readCurrentFallbackInputs(ctx context.Context, runID uuid.UUID, rank CurrentFallbackRanker, scoring bool) (CurrentFallbackCalculationStart, error) {
	var start CurrentFallbackCalculationStart
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if err != nil {
			return fmt.Errorf("read current fallback calculation route: %w", err)
		}
		if scoring && route.Phase != MatchingAcquisitionCurrentFallbackCalculation || !scoring && route.Phase != MatchingAcquisitionCurrentFallbackWait {
			return ErrIncomingMatchConflict
		}
		start.Revision = route.Revision
		if route.decision != nil {
			start.Order = route.decision.Order
			if scoring {
				start.Pending = &route.decision.ArtistScoreDecision
			}
		}
		start.CurrentFallbackCalculationInput, err = readCurrentFallbackCalculationInputTx(ctx, tx, runID, route, currentFallbackRanker(rank))
		if err != nil {
			return err
		}
		// A ready nonterminal wake advances under its own order. Terminal
		// scoring reads current inputs regardless of time spent in the queue.
		// The dispatcher alone enforces the acquisition cutoff.
		if route.decision == nil && (scoring || !start.Exhausted) {
			if err := tx.NewRaw(`SELECT nextval('public.incoming_match_calculation_start_seq')`).Scan(ctx, &start.Order); err != nil {
				return fmt.Errorf("allocate current fallback calculation order: %w", err)
			}
		}
		return nil
	})
	return start, err
}

func readCurrentFallbackCalculationForCommitTx(ctx context.Context, tx bun.Tx, runID uuid.UUID, start CurrentFallbackCalculationStart) (CurrentFallbackCalculationInput, error) {
	route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (route.Phase != MatchingAcquisitionCurrentFallbackCalculation && route.Phase != MatchingAcquisitionCurrentFallbackWait || route.Revision != start.Revision) {
		return CurrentFallbackCalculationInput{}, ErrIncomingMatchConflict
	}
	if err != nil {
		return CurrentFallbackCalculationInput{}, err
	}
	if route.Phase == MatchingAcquisitionCurrentFallbackCalculation && !route.matchesStart(start) {
		return CurrentFallbackCalculationInput{}, ErrIncomingMatchConflict
	}
	route.commitRead = true
	return readCurrentFallbackCalculationInputTx(ctx, tx, runID, route, func(index int, _ []IncomingGroupingCapture, releases []catalogdb.MatchingRelease) ([]string, error) {
		for _, stage := range start.Stages {
			if stage.Index != index {
				continue
			}
			ids := make([]string, 0, len(releases))
			for _, release := range releases {
				ids = append(ids, release.ProviderKey)
			}
			slices.Sort(ids)
			if !slices.Equal(ids, stage.Witness.RankedReleaseIDs) {
				return nil, ErrCurrentFallbackCalculationInputsChanged
			}
			return stage.Shortlist, nil
		}
		return nil, ErrCurrentFallbackScopeChanged
	})
}

func readCurrentFallbackCalculationInputTx(ctx context.Context, tx bun.Tx, runID uuid.UUID, route currentFallbackCalculationRoute, rank currentFallbackStageRanker) (CurrentFallbackCalculationInput, error) {
	var input CurrentFallbackCalculationInput
	var intent MatchingAcquisitionIntent
	var plan policy.TypedFallbackQueryPlan
	if json.Unmarshal(route.Intent, &intent) != nil || intent.FallbackProviderSource == nil || json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil || rank == nil {
		return input, errors.New("invalid current fallback calculation intent")
	}
	selection, err := route.selection(plan)
	if err != nil {
		return input, err
	}
	input.Target, err = readFallbackTarget(ctx, tx, runID, route, intent, plan)
	if err != nil {
		return input, err
	}
	source := input.Target.Projection.Source
	input.PlanSHA256, err = digestCurrentArtistValues(fallbackPlanDomain, plan)
	if err != nil {
		return input, err
	}
	if selection.StageIndex == nil {
		input.Exhausted = true // An actual no-query plan, not an absent result.
		return input, nil
	}
	lastStage := *selection.StageIndex
	if plan.Stages[lastStage].Kind == policy.ArtistCatalogStage &&
		(selection.ArtistJobID < 1 || selection.ArtistTarget != input.Target.Witness.TargetSHA256) {
		return input, ErrCurrentFallbackScopeChanged
	}
	input.Exhausted = lastStage+1 == len(plan.Stages)
	if !input.Exhausted {
		input.NextStage = &plan.Stages[lastStage+1]
	}
	firstStage := lastStage
	if input.Exhausted {
		firstStage = 0 // Recalculate earlier stages with their effective inputs.
	}
	// Another writer may already have filled every gap. Settle the one-shot
	// probe before changing the phase revision that owns its journal.
	if route.Phase == MatchingAcquisitionCurrentFallbackWait {
		var blocked bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_delivery d
			JOIN operation op ON op.id=d.run_id AND op.attempt=d.operation_attempt
			WHERE d.run_id=? AND d.recording_probe_mbid IS NOT NULL AND NOT d.recording_probe_accepted)`,
			runID).Scan(ctx, &blocked); err != nil {
			return input, err
		}
		if blocked {
			facts, err := readFallbackStageFacts(ctx, tx, runID, lastStage)
			if err != nil {
				return input, err
			}
			var releases []string
			for i := firstStage; i <= lastStage; i++ {
				raw, ok := facts[i]
				if !ok {
					// The last search can still be pending while the final
					// cursor revisits a gap in an earlier accepted stage.
					continue
				}
				fact, err := decodeMatchingFallbackStageFact(raw)
				if err != nil {
					return input, err
				}
				if fact.Stage != plan.Stages[i] {
					return input, ErrCurrentFallbackScopeChanged
				}
				releases = append(releases, fact.Result.ReleaseIDs...)
			}
			return input, CurrentFallbackProviderFailure{Recording: true, ProbeReleases: releases}
		}
	}
	// A commit reread must build from its own evidence, even in the same transaction.
	var pass *fallbackMaterializationPass
	var facts map[int]string
	var observation *fallbackPassObservation
	if firstStage < lastStage {
		now := time.Now()
		observation = &fallbackPassObservation{start: now, since: now}
		defer observation.finish(ctx, &input, lastStage+1, route.Phase, route.commitRead)
		facts, err = readFallbackStageFacts(ctx, tx, runID, lastStage)
		if err != nil {
			return input, err
		}
		pass = newFallbackMaterializationPass(materializeAcceptedProjection)
	}
	for i := firstStage; i <= lastStage; i++ {
		observation.next(fallbackFacts)
		var fact *MatchingFallbackStageFact
		if raw, ok := facts[i]; ok {
			fact, err = decodeMatchingFallbackStageFact(raw)
		} else {
			// Single-stage read, or a gap that may have been filled since
			// the batch SELECT under READ COMMITTED.
			fact, err = readMatchingFallbackStageFact(ctx, tx, runID, i)
		}
		if err != nil {
			return input, err
		}
		if fact == nil {
			return input, CurrentFallbackInputMissing{StageIndex: i, Search: true}
		}
		if fact.Stage != plan.Stages[i] {
			return input, ErrCurrentFallbackScopeChanged
		}
		if fact.Artist != nil {
			if err := validateArtistCatalogTarget(ctx, tx, input.Target, fact.Artist); err != nil {
				return input, err
			}
		}
		observation.next(fallbackReleases)
		releases, missing, err := readCurrentFallbackReleaseUniverse(ctx, tx, source, fact.Result.ReleaseIDs)
		if err != nil {
			return input, err
		}
		if len(missing) != 0 {
			return input, CurrentFallbackInputMissing{StageIndex: i, Releases: missing}
		}
		observation.next(fallbackRanking)
		shortlist, err := rank(i, input.Target.ScoringCaptures, releases)
		if err != nil {
			return input, err
		}
		if input.Exhausted && i == lastStage {
			input.ReviewInventory = releases
		}
		stage := CurrentFallbackStageInput{Index: i, Fact: *fact, Shortlist: shortlist}
		stage.Witness.StageIndex = i
		stage.Witness.Recovery = fact.Artist != nil && fact.Artist.Recovery != nil
		stage.Witness.RankedReleaseIDs = append([]string{}, shortlist...)
		slices.Sort(stage.Witness.RankedReleaseIDs)
		if !slices.Equal(stage.Witness.RankedReleaseIDs, fact.Result.ReleaseIDs) {
			return input, errors.New("current fallback calculation must score the entire accepted release universe")
		}
		stage.Witness.StageFactSHA256, err = fact.Digest()
		if err != nil {
			return input, err
		}
		stage.Witness.RankInputsSHA256, err = currentFallbackRankInputsSHA256(input.Target.ScoringCaptures, releases)
		if err != nil {
			return input, err
		}
		stage.Projection.Source = source
		stage.Projection.Releases = make([]catalogdb.MatchingRelease, 0, len(releases))
		for _, release := range releases {
			release.Tracks = slices.Clone(release.Tracks)
			stage.Projection.Releases = append(stage.Projection.Releases, release)
		}
		required, err := MatchingRequiredRecordingIDs(stage.Projection.Releases)
		if err != nil {
			return input, err
		}
		observation.next(fallbackRecordings)
		recordings, missing, err := readMatchingRecordingCards(ctx, tx, source, required, fallbackScoringCards)
		if err != nil {
			return input, err
		}
		if len(missing) != 0 {
			gap := CurrentFallbackInputMissing{StageIndex: i, Recordings: missing, factSHA256: stage.Witness.StageFactSHA256,
				rankSHA256: stage.Witness.RankInputsSHA256, required: required}
			if route.Phase == MatchingAcquisitionCurrentFallbackWait {
				// Periodic wakes must not browse again while D owns the remainder.
				gap.Layouts = stage.Projection.Releases
				if err := tx.NewRaw(`SELECT id FROM unnest(?::text[]) AS targets(id)
					WHERE NOT EXISTS (SELECT 1 FROM matching_provider_dependency
						WHERE parent_run_id=? AND cache_key='recording-lookup:' || targets.id)
					ORDER BY id`, pgdialect.Array(missing), runID).Scan(ctx, &gap.Unqueued); err != nil {
					return input, err
				}
			}
			return input, gap
		}
		observation.next(fallbackProjection)
		tracks := applyCanonicalMatchingTrackProjections(stage.Projection.Releases, recordings)
		stage.Projection.ProjectionEntities = recordings
		stage.Target = input.Target
		stage.Target.Projection = stage.Projection
		stage.Target.Witness.ReleaseIDs = stage.Witness.RankedReleaseIDs
		observation.next(fallbackMaterializationStep)
		if err := readArtistMaterializations(ctx, tx, &stage.Target, pass, tracks); err != nil {
			return input, err
		}
		observation.next(fallbackDigest)
		stage.Witness.EffectiveGraphSHA256, err = currentArtistGraphDigest(stage.Target)
		if err != nil {
			return input, err
		}
		input.Stages = append(input.Stages, stage)
	}
	return input, nil
}

// The target digest already binds the source text and member count. Bind the
// remaining source rank hints here, together with the direct release headers.
func currentFallbackRankInputsSHA256(captures []IncomingGroupingCapture, releases []catalogdb.MatchingRelease) (string, error) {
	type hints struct {
		Dates, CatalogNumbers []string
	}
	tagSets, err := MatchingCapturedTagSets(MatchingMembersFromCaptures(captures))
	if err != nil {
		return "", err
	}
	source := make([]hints, 0, len(tagSets))
	for _, tags := range tagSets {
		dates, catalogs := policy.ReleaseRankHints(tags)
		source = append(source, hints{Dates: dates, CatalogNumbers: catalogs})
	}
	type header struct {
		ID, Title, Disambiguation, Date string
		Artists                         []struct {
			Name       string `json:"name"`
			JoinPhrase string `json:"joinphrase"`
		}
		Labels []struct {
			CatalogNumber string `json:"catalog-number"`
		}
		Positions int
	}
	headers := make([]header, 0, len(releases))
	for _, release := range releases {
		var raw struct {
			Title          string          `json:"title"`
			Disambiguation string          `json:"disambiguation"`
			Date           string          `json:"date"`
			Artists        json.RawMessage `json:"artist-credit"`
			Labels         json.RawMessage `json:"label-info"`
		}
		if err := json.Unmarshal(release.Fields, &raw); err != nil {
			return "", fmt.Errorf("decode current fallback rank header: %w", err)
		}
		value := header{ID: release.ProviderKey, Title: domain.ReleaseTitle(raw.Title, raw.Disambiguation), Disambiguation: raw.Disambiguation, Date: raw.Date, Positions: len(release.Tracks)}
		if raw.Artists != nil {
			if err := json.Unmarshal(raw.Artists, &value.Artists); err != nil {
				return "", fmt.Errorf("decode current fallback rank artists: %w", err)
			}
		}
		if raw.Labels != nil {
			if err := json.Unmarshal(raw.Labels, &value.Labels); err != nil {
				return "", fmt.Errorf("decode current fallback rank labels: %w", err)
			}
		}
		headers = append(headers, value)
	}
	return digestCurrentArtistValues("melo:matching:fallback:rank:v1", struct {
		Source  []hints
		Headers []header
	}{Source: source, Headers: headers})
}

func readFallbackTarget(ctx context.Context, tx bun.Tx, runID uuid.UUID, route currentFallbackCalculationRoute, intent MatchingAcquisitionIntent, plan policy.TypedFallbackQueryPlan) (CurrentArtistCalculationInput, error) {
	target, err := readCurrentMatchingCalculationTargetTx(ctx, tx, runID, route.GroupID)
	if err != nil {
		return target, err
	}
	var owned bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM incoming_matching_generation generation JOIN matching_run_target target ON target.group_id=generation.group_id
		WHERE target.group_id=? AND target.run_id=? AND generation.current_run_id=target.run_id
		  AND generation.high_water=target.target_generation
	)`, route.GroupID, runID).Scan(ctx, &owned); err != nil {
		return target, err
	}
	if !owned {
		return target, ErrIncomingMatchConflict
	}
	source, err := readCurrentArtistSource(ctx, tx, true)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return target, ErrCurrentFallbackScopeChanged
	}
	if err != nil {
		return target, err
	}
	acceptedSource := intent.FallbackProviderSource
	if acceptedSource.ID != source.ID || acceptedSource.Endpoint != source.Endpoint ||
		acceptedSource.ProviderID != source.ProviderID || acceptedSource.ConfigurationIdentity != source.ConfigurationIdentity {
		return target, ErrCurrentFallbackScopeChanged
	}
	target.Projection.Source = source
	if err := (currentSearchScope{plan: &plan}).validate(target.Captures); err != nil {
		return target, err
	}
	return target, nil
}

const fallbackPlanDomain = "melo:matching:fallback:plan:v1"

// A fallback delivery has its original plan, while deferred apply has only
// the plan digest. An artist-only search has neither.
type currentSearchScope struct {
	plan    *policy.TypedFallbackQueryPlan
	witness *CurrentFallbackInputV1
}

// An unchanged target can require a different search after a planner change.
func (scope currentSearchScope) validate(captures []IncomingGroupingCapture) error {
	members := MatchingMembersFromCaptures(captures)
	tags, err := MatchingCapturedTagSets(members)
	if err != nil {
		return fmt.Errorf("project current search tags: %w", err)
	}
	live, artist := policy.PlanIdentifiedQueries(tags, members)
	switch {
	case scope.plan != nil:
		if artist || live.SchemaVersion != scope.plan.SchemaVersion || !slices.Equal(live.Stages, scope.plan.Stages) {
			return ErrCurrentFallbackScopeChanged
		}
	case scope.witness != nil:
		digest, err := digestCurrentArtistValues(fallbackPlanDomain, live)
		if err != nil {
			return err
		}
		if artist || digest != scope.witness.PlanSHA256 {
			return ErrCurrentFallbackScopeChanged
		}
	default:
		// Check late identification on every observation, including duplicates.
		for _, capture := range captures {
			if len(capture.Identification.Recordings)+len(capture.Identification.Releases) != 0 {
				return errArtistIdentificationChanged
			}
		}
		for _, stage := range live.Stages {
			if stage.Kind == "recording_id" {
				return errArtistIdentificationChanged
			}
		}
	}
	return nil
}

func readCurrentFallbackReleaseUniverse(ctx context.Context, tx bun.Tx, source ProviderSource, ids []string) ([]catalogdb.MatchingRelease, []string, error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}
	var releases []catalogdb.MatchingRelease
	if err := readMatchingReleaseRows(ctx, tx, source.ID, source.ProviderID, ids, &releases, domain.ReleaseMatching(), fallbackScoringCards); err != nil {
		return nil, nil, fmt.Errorf("read current fallback release universe: %w", err)
	}
	present := make(map[string]bool, len(releases))
	for i := range releases {
		release := &releases[i]
		usable, err := canonicalizeFallbackRelease(release)
		if err != nil {
			return nil, nil, err
		}
		if usable {
			present[release.ProviderKey] = true
		}
	}
	var missing []string
	for _, id := range ids {
		if !present[id] {
			missing = append(missing, id)
		}
	}
	return releases, missing, nil
}

// Decode the large release object once for completeness, authority filtering
// and credit projection. The evidence was already decoded from this SQL row.
func canonicalizeFallbackRelease(release *catalogdb.MatchingRelease) (bool, error) {
	if !release.Complete {
		return false, nil
	}
	fields, ok := matchingRawObject(release.Fields)
	if !ok || !completeMatchingReleaseFields(*release, fields) {
		return false, nil
	}
	encoded, usable, err := filterCanonicalFields("release", release.Name, fields, release.FieldEvidence, release.Complete)
	if err != nil || !usable {
		return false, err
	}
	release.Fields = encoded
	applyCanonicalReleaseCredits(release, fields["artist-credit"])
	return true, nil
}
