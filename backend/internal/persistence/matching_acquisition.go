package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/matchingfit"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

const matchingAcquisitionIntentVersion = 1
const matchingAutomaticAcquisitionIntentVersion = 2
const matchingAutomaticFallbackAcquisitionIntentVersion = 3

const (
	MatchingAcquisitionArtistCatalogPage     = "artist_catalog_page"
	MatchingAcquisitionArtistCardLookup      = "artist_card_lookup"
	MatchingAcquisitionReleaseHydration      = "release_hydration"
	MatchingAcquisitionFallbackHydration     = "fallback_release_hydration"
	MatchingAcquisitionFallbackSearch        = "fallback_search"
	MatchingAcquisitionFallbackApplicability = "fallback_applicability"
)

type MatchingFallbackSearchProof struct {
	StageIndex    int
	RequestID     uuid.UUID
	PayloadSHA256 string
}

// StartMatchingReleaseHydration atomically records an explicit catalog shortlist
// and admits its release-lookup children. It is deliberately separate from the
// delivery-driven catalog cursor: policy callers must provide the shortlist.
func (repository *SetupManagerRepository) StartMatchingReleaseHydration(
	ctx context.Context,
	client RiverInserter,
	runID uuid.UUID,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
	children []MatchingProviderRequest,
) (bool, error) {
	return repository.startMatchingReleaseHydration(ctx, client, runID, expectedRevision, phase, children, nil)
}

// StartMatchingReleaseHydrationForDelivery atomically admits selected release
// lookups while consuming the currently claimed catalog-ranking delivery.
func (repository *SetupManagerRepository) StartMatchingReleaseHydrationForDelivery(
	ctx context.Context,
	client RiverInserter,
	runID uuid.UUID,
	attempt int,
	riverJobID int64,
	claim MatchingDeliveryClaim,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
	children []MatchingProviderRequest,
) (bool, error) {
	if attempt < 1 || riverJobID < 1 || claim.ExecutionEpoch < 1 || claim.RiverAttempt < 1 {
		return false, fmt.Errorf("start matching release hydration: invalid delivery fence")
	}
	delivery := &matchingHydrationDelivery{attempt: attempt, riverJobID: riverJobID, claim: claim}
	return repository.startMatchingReleaseHydration(ctx, client, runID, expectedRevision, phase, children, delivery)
}

type matchingHydrationDelivery struct {
	attempt    int
	riverJobID int64
	claim      MatchingDeliveryClaim
}

func (repository *SetupManagerRepository) startMatchingReleaseHydration(
	ctx context.Context,
	client RiverInserter,
	runID uuid.UUID,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
	children []MatchingProviderRequest,
	delivery *matchingHydrationDelivery,
) (bool, error) {
	if client == nil || runID == uuid.Nil || expectedRevision < 0 || phase.Revision != expectedRevision+1 || phase.Phase != MatchingAcquisitionReleaseHydration {
		return false, fmt.Errorf("start matching release hydration: invalid transition fence")
	}
	if err := validateAcquisitionJSON(phase.Input, "input"); err != nil {
		return false, err
	}
	if err := validateAcquisitionJSON(phase.Output, "output"); err != nil {
		return false, err
	}
	if string(phase.ResponseProvenance) != "[]" {
		return false, fmt.Errorf("start matching release hydration: initial provenance must be empty")
	}
	var input struct {
		ReleaseIDs []string `json:"release_ids"`
		Mode       string   `json:"canonical_mode"`
		RankedIDs  []string `json:"ranked_release_ids"`
	}
	if err := json.Unmarshal(phase.Input, &input); err != nil {
		return false, fmt.Errorf("start matching release hydration: shortlist is invalid")
	}
	canonical := input.Mode == "canonical_artist_v1"
	if canonical && delivery == nil {
		return false, fmt.Errorf("start matching release hydration: invalid canonical mode or delivery")
	}
	if canonical {
		input.ReleaseIDs = append([]string(nil), input.RankedIDs...)
		sort.Strings(input.ReleaseIDs)
	}
	if len(input.ReleaseIDs) == 0 || len(input.ReleaseIDs) > 10 || len(children) != len(input.ReleaseIDs) {
		return false, fmt.Errorf("start matching release hydration: shortlist is invalid")
	}
	var output struct {
		Lookups []struct {
			ReleaseID string    `json:"release_id"`
			RequestID uuid.UUID `json:"request_id"`
			CacheKey  string    `json:"cache_key"`
		} `json:"lookups"`
	}
	if err := json.Unmarshal(phase.Output, &output); err != nil || len(output.Lookups) != len(children) {
		return false, fmt.Errorf("start matching release hydration: lookup descriptors are invalid")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return err
		}
		var source matchingAcquisitionSourceFence
		var fenceVersion int
		if err := tx.NewRaw(`SELECT run.provider_source_id, run.provider_configuration_identity, source.provider_id, source.endpoint, run.fence_version
			FROM matching_run run JOIN provider_source source ON source.id=run.provider_source_id WHERE run.id=?`, runID).Scan(ctx,
			&source.SourceID, &source.Identity, &source.ProviderID, &source.Endpoint, &fenceVersion); err != nil {
			return err
		}
		var configIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &configIdentity); err != nil || configIdentity != source.Identity {
			return fmt.Errorf("start matching release hydration: provider configuration changed")
		}
		var sourceIdentity string
		if err := tx.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=? FOR SHARE`, source.SourceID).Scan(ctx, &sourceIdentity); err != nil || sourceIdentity != source.Identity {
			return fmt.Errorf("start matching release hydration: provider source configuration changed")
		}
		// Target groups/generations are the outer row-lock fence for matching
		// delivery work. Acquire them before locking acquisition, operation, or
		// run rows so a hydration wake cannot invert the claim lock order.
		var lockedGroups []uuid.UUID
		if err := tx.NewRaw(`SELECT generation.group_id FROM incoming_matching_generation generation
			JOIN matching_run_target target ON target.group_id=generation.group_id AND target.run_id=?
			JOIN incoming_group current_group ON current_group.id=target.group_id
			ORDER BY generation.group_id FOR UPDATE OF generation, current_group`, runID).Scan(ctx, &lockedGroups); err != nil {
			return err
		}
		var currentSource matchingAcquisitionSourceFence
		if err := tx.NewRaw(`SELECT run.provider_source_id, run.provider_configuration_identity, source.provider_id, source.endpoint
			FROM matching_run run JOIN provider_source source ON source.id=run.provider_source_id WHERE run.id=?`, runID).Scan(ctx, &currentSource); err != nil {
			return err
		}
		if currentSource != source {
			return nil
		}
		var acquisition struct {
			Phase    string `bun:"current_phase"`
			Revision int64  `bun:"revision"`
		}
		if err := tx.NewRaw(`SELECT current_phase, revision FROM matching_acquisition WHERE run_id=? FOR UPDATE`, runID).Scan(ctx, &acquisition); err != nil {
			return err
		}
		expectedPhase := "catalog_ready"
		if canonical {
			expectedPhase = "artist_release_headers"
		}
		if acquisition.Phase != expectedPhase || acquisition.Revision != expectedRevision {
			return nil
		}
		var stale bool
		switch fenceVersion {
		case 2:
			if err := validateMatchingRunFence(ctx, tx, runID, fenceVersion); err != nil {
				return err
			}
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM matching_run_target target
				LEFT JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
				LEFT JOIN incoming_group current_group ON current_group.id=target.group_id
				WHERE target.run_id=? AND (generation.current_run_id IS DISTINCT FROM target.run_id OR
					generation.high_water IS DISTINCT FROM target.target_generation OR current_group.revision IS DISTINCT FROM target.captured_group_revision))`, runID).Scan(ctx, &stale); err != nil {
				return err
			}
		case 1:
			if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_run_target target
			LEFT JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
			LEFT JOIN incoming_group current_group ON current_group.id=target.group_id
			WHERE target.run_id=? AND (generation.current_run_id IS DISTINCT FROM target.run_id OR
				generation.high_water IS DISTINCT FROM target.target_generation OR current_group.revision IS DISTINCT FROM target.captured_group_revision))
			OR EXISTS (SELECT 1 FROM incoming_grouping_state WHERE singleton=true AND needs_refresh=true)`, runID).Scan(ctx, &stale); err != nil {
				return err
			}
		default:
			return fmt.Errorf("start matching release hydration: unsupported fence version %d", fenceVersion)
		}
		if stale {
			return fmt.Errorf("start matching release hydration: captured targets are stale")
		}
		var catalogIDs map[string]struct{}
		if canonical {
			proof, err := validateCanonicalArtistHydrationProof(ctx, tx, runID, expectedRevision, phase.Input, source)
			if err != nil {
				return err
			}
			catalogIDs = proof.ReleaseIDs
		} else {
			var err error
			_, catalogIDs, err = matchingAcquisitionCatalogManifest(ctx, tx, runID)
			if err != nil {
				return err
			}
		}
		seen := make(map[string]bool, len(input.ReleaseIDs))
		seenOperations := make(map[uuid.UUID]bool, len(children))
		seenCacheKeys := make(map[string]bool, len(children))
		for index, id := range input.ReleaseIDs {
			parsed, parseErr := uuid.Parse(id)
			if parseErr != nil || parsed.String() != id || seen[id] {
				return fmt.Errorf("start matching release hydration: release ids must be canonical and unique")
			}
			if index > 0 && input.ReleaseIDs[index-1] >= id {
				return fmt.Errorf("start matching release hydration: shortlist must be canonically ordered")
			}
			if _, ok := catalogIDs[id]; !ok {
				return fmt.Errorf("start matching release hydration: selected release is outside accepted catalog")
			}
			seen[id] = true
			child := children[index].Operation
			if child == nil || child.Kind != "provider_release_lookup" || child.ProviderSourceID == nil || *child.ProviderSourceID != source.SourceID || child.ProviderConfigurationIdentity == nil || *child.ProviderConfigurationIdentity != source.Identity || child.ProviderID == nil || *child.ProviderID != source.ProviderID || child.ProviderEndpoint != source.Endpoint || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "release-lookup:"+id || child.ProviderExplicitRefresh {
				return fmt.Errorf("start matching release hydration: lookup child fence is invalid")
			}
			if child.ID == uuid.Nil || seenOperations[child.ID] || seenCacheKeys[*child.ProviderCacheKey] {
				return fmt.Errorf("start matching release hydration: duplicate lookup child")
			}
			seenOperations[child.ID] = true
			seenCacheKeys[*child.ProviderCacheKey] = true
			if output.Lookups[index].ReleaseID != id || output.Lookups[index].RequestID != child.ID || output.Lookups[index].CacheKey != *child.ProviderCacheKey {
				return fmt.Errorf("start matching release hydration: lookup descriptor differs from prepared child")
			}
			var intent struct {
				MBID string `json:"mbid"`
			}
			if json.Unmarshal(child.InputSnapshot, &intent) != nil || !strings.EqualFold(intent.MBID, id) || children[index].Args == nil || children[index].Args.Kind() != "provider_fetch_v1" {
				return fmt.Errorf("start matching release hydration: lookup child identity is invalid")
			}
			var args struct {
				OperationID uuid.UUID `json:"operation_id"`
			}
			encodedArgs, err := json.Marshal(children[index].Args)
			if err != nil || json.Unmarshal(encodedArgs, &args) != nil || args.OperationID != child.ID {
				return fmt.Errorf("start matching release hydration: lookup child delivery identity is invalid")
			}
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, runID)
		if err != nil {
			return err
		}
		if operation.Kind != "matching_evaluation_v1" || (delivery == nil && operation.State != "running" && operation.State != "queued") || (delivery != nil && (operation.State != "running" || operation.Attempt != delivery.attempt || operation.RiverJobID == nil || *operation.RiverJobID != delivery.riverJobID)) {
			return fmt.Errorf("start matching release hydration: parent operation is not waiting for policy")
		}
		var runState string
		if err := tx.NewRaw(`SELECT state FROM matching_run WHERE id=? FOR UPDATE`, runID).Scan(ctx, &runState); err != nil {
			return err
		}
		if delivery == nil {
			if runState != "waiting_policy" {
				return fmt.Errorf("start matching release hydration: matching run is not waiting for policy")
			}
		} else if runState != "running" {
			return nil
		}
		if delivery != nil {
			var run matchingClaimRun
			if err := tx.NewRaw(`SELECT state, execution_epoch, active_river_job_id, active_river_attempt FROM matching_run WHERE id=? FOR UPDATE`, runID).Scan(ctx, &run); err != nil {
				return err
			}
			if run.State != "running" || run.ExecutionEpoch != delivery.claim.ExecutionEpoch || run.ActiveRiverJobID == nil || *run.ActiveRiverJobID != delivery.riverJobID || run.ActiveRiverAttempt == nil || *run.ActiveRiverAttempt != delivery.claim.RiverAttempt {
				return nil
			}
			var registered bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL)`, runID, delivery.riverJobID, delivery.attempt).Scan(ctx, &registered); err != nil {
				return err
			}
			if !registered {
				return nil
			}
		}
		var pending int
		if err := tx.NewRaw(`SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND terminal_outcome IS NULL`, runID).Scan(ctx, &pending); err != nil {
			return err
		}
		if pending != 0 {
			return fmt.Errorf("start matching release hydration: previous provider children are still pending")
		}
		if delivery != nil {
			result, err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`, time.Now().UTC(), runID, delivery.riverJobID, delivery.attempt).Exec(ctx)
			if err != nil {
				return err
			}
			if affected, err := result.RowsAffected(); err != nil || affected != 1 {
				return nil
			}
		}
		for _, child := range children {
			if err := repository.createOperationAndEnqueueTx(ctx, tx, child.Operation, client, child.Args, nil); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id, request_id, cache_key) VALUES (?, ?, ?)`, runID, child.Operation.ID, *child.Operation.ProviderCacheKey).Exec(ctx); err != nil {
				return err
			}
		}
		result, err := tx.NewRaw(`UPDATE matching_acquisition SET current_phase=?, revision=? WHERE run_id=? AND revision=? AND current_phase=?`, phase.Phase, phase.Revision, runID, expectedRevision, expectedPhase).Exec(ctx)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			return fmt.Errorf("start matching release hydration: acquisition revision changed during admission")
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_acquisition_phase(run_id, revision, phase, input, output, response_provenance) VALUES (?, ?, ?, ?::jsonb, ?::jsonb, '[]'::jsonb)`, runID, phase.Revision, phase.Phase, string(phase.Input), string(phase.Output)).Exec(ctx); err != nil {
			return err
		}
		now := time.Now().UTC()
		var runUpdate string
		if delivery == nil {
			runUpdate = `UPDATE matching_run SET state='waiting_provider', updated_at=? WHERE id=?`
		} else {
			runUpdate = `UPDATE matching_run SET state='waiting_provider', active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND state='running' AND execution_epoch=? AND active_river_job_id=? AND active_river_attempt=?`
		}
		var runResult sql.Result
		if delivery == nil {
			runResult, err = tx.NewRaw(runUpdate, now, runID).Exec(ctx)
		} else {
			runResult, err = tx.NewRaw(runUpdate, now, runID, delivery.claim.ExecutionEpoch, delivery.riverJobID, delivery.claim.RiverAttempt).Exec(ctx)
		}
		if err != nil {
			return err
		}
		if delivery != nil {
			if affected, err := runResult.RowsAffected(); err != nil || affected != 1 {
				return fmt.Errorf("start matching release hydration: delivery claim changed during admission")
			}
		}
		operation.Stage, operation.UpdatedAt = "waiting_provider", now
		if _, err := tx.NewUpdate().Model(operation).Column("stage", "updated_at").WherePK().Exec(ctx); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

type MatchingAcquisitionIntent struct {
	SchemaVersion int `json:"schema_version"`
	FenceVersion  int `json:"fence_version,omitempty"`
	// EvaluationRevisionCaptured confirms that automatic artist admission read
	// the current evaluation; a nil expected revision means none existed.
	EvaluationRevisionCaptured bool                                 `json:"evaluation_revision_captured,omitempty"`
	ExpectedEvaluationRevision *string                              `json:"expected_evaluation_revision,omitempty"`
	GroupingEpoch              int64                                `json:"grouping_epoch"`
	PlanDigest                 string                               `json:"evaluation_plan_digest"`
	CaptureDigest              string                               `json:"capture_digest"`
	CapturedMembers            []MatchingAcquisitionCapturedMember  `json:"captured_members"`
	PolicyVersion              string                               `json:"policy_version"`
	TargetCaptureDigest        string                               `json:"target_capture_digest,omitempty"`
	LayoutTarget               json.RawMessage                      `json:"layout_target,omitempty"`
	QueryDescriptor            json.RawMessage                      `json:"query_descriptor,omitempty"`
	ArtistQueryPlanVersion     int                                  `json:"artist_query_plan_version,omitempty"`
	FallbackQueryPlan          json.RawMessage                      `json:"fallback_query_plan,omitempty"`
	FallbackProviderSource     *MatchingFallbackProviderSource      `json:"fallback_provider_source,omitempty"`
	Targets                    []MatchingTarget                     `json:"targets"`
	InitialProviderInputs      []MatchingAcquisitionProviderRequest `json:"initial_provider_inputs"`
}

// MatchingFallbackProviderSource is the provider identity captured when an
// automatic fallback run is admitted. The provider_source registry is mutable
// and must not be used to reconstruct this authority later.
type MatchingFallbackProviderSource struct {
	ID                    uuid.UUID `json:"id"`
	ProviderID            uuid.UUID `json:"provider_id"`
	Endpoint              string    `json:"endpoint"`
	ConfigurationIdentity string    `json:"configuration_identity"`
}

// MatchingAcquisitionCapturedMember is the exact persisted metadata snapshot
// attached to one selected group member at admission. It is intentionally
// neutral data: later matching stages must not reread source files or metadata.
type MatchingAcquisitionCapturedMember struct {
	MemberID            uuid.UUID       `json:"member_id"`
	WorkID              uuid.UUID       `json:"work_id"`
	CaptureAnalysisID   *uuid.UUID      `json:"capture_analysis_id,omitempty"`
	AnalysisInputSHA256 string          `json:"analysis_input_sha256,omitempty"`
	Tags                json.RawMessage `json:"tags"`
}

type MatchingAcquisitionProviderRequest struct {
	OperationID uuid.UUID       `json:"operation_id"`
	Kind        string          `json:"kind"`
	CacheKey    string          `json:"cache_key"`
	Input       json.RawMessage `json:"input"`
}

type matchingAcquisitionSourceFence struct {
	SourceID   uuid.UUID `bun:"provider_source_id"`
	Identity   string    `bun:"provider_configuration_identity"`
	ProviderID uuid.UUID `bun:"provider_id"`
	Endpoint   string    `bun:"endpoint"`
}

// MatchingAcquisitionPhase is an append-only record of one response-driven
// acquisition transition. Its child requests are prepared, typed operations;
// persistence admits them only after validating their captured provider fences.
type MatchingAcquisitionPhase struct {
	Revision           int64
	Phase              string
	Input              json.RawMessage
	Output             json.RawMessage
	ResponseProvenance json.RawMessage
}

type MatchingAcquisitionSnapshot struct {
	Intent   MatchingAcquisitionIntent
	Revision int64
	Phase    string
	Input    json.RawMessage
	Output   json.RawMessage
	// FailedProviderDependency reports whether any provider child registered to
	// this run settled with a terminal failure. It is a read-only ledger check:
	// a failed dependency must fence the parent, never be read as success.
	FailedProviderDependency bool
}

func (repository *SetupManagerRepository) GetMatchingAcquisition(ctx context.Context, runID uuid.UUID) (MatchingAcquisitionSnapshot, bool, error) {
	var snapshot MatchingAcquisitionSnapshot
	var intent, intentDigest, planDigest, planBytes []byte
	var intentVersion int
	err := repository.db.NewRaw(`SELECT acquisition.intent, acquisition.revision, acquisition.current_phase,
		phase.input, phase.output,
		EXISTS (SELECT 1 FROM matching_provider_dependency dependency
			WHERE dependency.parent_run_id=acquisition.run_id AND dependency.terminal_outcome='failed'),
		acquisition.intent_digest, run.plan_digest, run.immutable_plan, acquisition.intent_version
		FROM matching_acquisition acquisition
		JOIN matching_run run ON run.id=acquisition.run_id
		JOIN matching_acquisition_phase phase ON phase.run_id=acquisition.run_id AND phase.revision=acquisition.revision
		WHERE acquisition.run_id=?`, runID).Scan(ctx, &intent, &snapshot.Revision, &snapshot.Phase, &snapshot.Input, &snapshot.Output,
		&snapshot.FailedProviderDependency, &intentDigest, &planDigest, &planBytes, &intentVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return MatchingAcquisitionSnapshot{}, false, nil
	}
	if err != nil {
		return MatchingAcquisitionSnapshot{}, false, fmt.Errorf("read matching acquisition: %w", err)
	}
	if err := json.Unmarshal(intent, &snapshot.Intent); err != nil || intentVersion != snapshot.Intent.SchemaVersion {
		return MatchingAcquisitionSnapshot{}, false, fmt.Errorf("read matching acquisition: saved intent is invalid")
	}
	if snapshot.Phase == MatchingAcquisitionFallbackEvaluationSealed {
		var plan struct {
			SchemaVersion int `json:"schema_version"`
		}
		if snapshot.Intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion || json.Unmarshal(planBytes, &plan) != nil || plan.SchemaVersion != 5 {
			return MatchingAcquisitionSnapshot{}, false, fmt.Errorf("read matching acquisition: fallback evaluation phase is not bound to a version-5 fallback plan")
		}
	}
	if err := repository.validateMatchingAcquisitionRead(ctx, runID, snapshot.Intent, intentDigest, planDigest, planBytes); err != nil {
		return MatchingAcquisitionSnapshot{}, false, fmt.Errorf("read matching acquisition: %w", err)
	}
	return snapshot, true, nil
}

// GetMatchingAcquisitionPhase reads only the durable phase header. Workers use
// it to route manual plans before decoding/validating the automatic acquisition
// intent, whose digest contract is intentionally different.
func (repository *SetupManagerRepository) GetMatchingAcquisitionPhase(ctx context.Context, runID uuid.UUID) (string, bool, error) {
	if runID == uuid.Nil {
		return "", false, fmt.Errorf("read matching acquisition phase: run is required")
	}
	var phase string
	err := repository.db.NewRaw(`SELECT current_phase FROM matching_acquisition WHERE run_id=?`, runID).Scan(ctx, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read matching acquisition phase: %w", err)
	}
	return phase, true, nil
}

// GetMatchingAcquisitionCatalogCacheKeys returns the exact accepted response
// keys recorded by the durable artist catalog phases.
func (repository *SetupManagerRepository) GetMatchingAcquisitionCatalogCacheKeys(ctx context.Context, runID uuid.UUID) ([]string, error) {
	tx, err := repository.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("read matching acquisition catalog response keys: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var canonical bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_acquisition_phase WHERE run_id=? AND phase='artist_release_headers' AND output->>'canonical_mode'='canonical_artist_v1')`, runID).Scan(ctx, &canonical); err != nil {
		return nil, fmt.Errorf("read matching acquisition catalog response keys: inspect catalog mode: %w", err)
	}
	phases := "'artist_catalog_page','catalog_ready'"
	revisionFilter := ""
	if canonical {
		if _, _, err := matchingCanonicalArtistCatalogManifest(ctx, tx, runID); err != nil {
			return nil, fmt.Errorf("read matching acquisition catalog response keys: %w", err)
		}
		phases = "'artist_card_lookup','artist_catalog_page','artist_release_headers'"
		revisionFilter = " AND revision BETWEEN 1 AND 3"
	}
	var rows []struct {
		Provenance []byte `bun:"response_provenance"`
	}
	if err := tx.NewRaw(`SELECT response_provenance FROM matching_acquisition_phase WHERE run_id=? AND phase IN (`+phases+`)`+revisionFilter+` ORDER BY revision`, runID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read matching acquisition catalog response keys: %w", err)
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		var provenance []matchingAcquisitionResponseProvenance
		if json.Unmarshal(row.Provenance, &provenance) != nil || len(provenance) != 1 || provenance[0].CacheKey == "" {
			return nil, fmt.Errorf("read matching acquisition catalog response keys: provenance is invalid")
		}
		keys = append(keys, provenance[0].CacheKey)
	}
	sort.Strings(keys)
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("read matching acquisition catalog response keys: commit snapshot: %w", err)
	}
	return keys, nil
}

// GetMatchingAcquisitionMetadataCapture returns the immutable metadata captured
// at admission only when the durable acquisition is in the requested phase.
func (repository *SetupManagerRepository) GetMatchingAcquisitionMetadataCapture(ctx context.Context, runID uuid.UUID, expectedPhase string) ([]MatchingAcquisitionCapturedMember, string, bool, error) {
	if runID == uuid.Nil || expectedPhase == "" {
		return nil, "", false, fmt.Errorf("read matching metadata capture: run and expected phase are required")
	}
	var intentBytes, intentDigest, planDigest, planBytes []byte
	var intentVersion int
	var phase string
	err := repository.db.NewRaw(`SELECT acquisition.intent, acquisition.intent_digest, acquisition.current_phase,
		run.plan_digest, run.immutable_plan, acquisition.intent_version
		FROM matching_acquisition acquisition
		JOIN matching_run run ON run.id=acquisition.run_id
		WHERE acquisition.run_id=?`, runID).Scan(ctx, &intentBytes, &intentDigest, &phase, &planDigest, &planBytes, &intentVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, fmt.Errorf("read matching metadata capture: %w", err)
	}
	if phase != expectedPhase {
		return nil, "", false, fmt.Errorf("read matching metadata capture: acquisition phase changed")
	}
	var intent MatchingAcquisitionIntent
	if err := json.Unmarshal(intentBytes, &intent); err != nil || !supportedMatchingAcquisitionIntentVersion(intent.SchemaVersion) ||
		intentVersion != intent.SchemaVersion || intent.CaptureDigest == "" {
		return nil, "", false, fmt.Errorf("read matching metadata capture: saved capture is invalid")
	}
	if err := repository.validateMatchingAcquisitionRead(ctx, runID, intent, intentDigest, planDigest, planBytes); err != nil {
		return nil, "", false, fmt.Errorf("read matching metadata capture: %w", err)
	}
	return append([]MatchingAcquisitionCapturedMember(nil), intent.CapturedMembers...), intent.CaptureDigest, true, nil
}

// validateMatchingAcquisitionRead verifies only durable, immutable run inputs.
// It deliberately does not inspect mutable grouping/source tables: readers must
// continue to expose the original capture even when a later fence will reject it.
func (repository *SetupManagerRepository) validateMatchingAcquisitionRead(
	ctx context.Context,
	runID uuid.UUID,
	intent MatchingAcquisitionIntent,
	intentDigest, planDigest, planBytes []byte,
) error {
	if err := validateCanonicalMatchingAcquisitionIntent(intent, intentDigest, planDigest, planBytes); err != nil {
		return err
	}
	type immutableTarget struct {
		GroupID       uuid.UUID       `bun:"group_id"`
		Revision      string          `bun:"captured_group_revision"`
		Capture       json.RawMessage `bun:"target_capture"`
		CaptureDigest []byte          `bun:"target_capture_digest"`
	}
	var stored []immutableTarget
	if err := repository.db.NewRaw(`SELECT group_id,captured_group_revision,target_capture,target_capture_digest
		FROM matching_run_target WHERE run_id=? ORDER BY group_id`, runID).Scan(ctx, &stored); err != nil {
		return fmt.Errorf("read immutable targets: %w", err)
	}
	targets := make([]MatchingTarget, 0, len(stored))
	for _, target := range stored {
		targets = append(targets, MatchingTarget{GroupID: target.GroupID, Revision: target.Revision})
	}
	if !equalMatchingTargets(intent.Targets, targets) {
		return fmt.Errorf("saved targets differ from immutable run targets")
	}
	if intent.SchemaVersion != matchingAutomaticAcquisitionIntentVersion {
		return nil
	}
	if intent.FenceVersion != 2 || len(stored) != 1 || len(stored[0].Capture) == 0 || len(stored[0].CaptureDigest) != sha256.Size {
		return fmt.Errorf("version-2 immutable target capture is missing")
	}
	canonicalCapture, captureHash, err := automaticArtistTargetCaptureDigest(stored[0].Capture)
	if err != nil || !equalDigest(captureHash[:], stored[0].CaptureDigest) || fmt.Sprintf("%x", captureHash[:]) != intent.TargetCaptureDigest {
		return fmt.Errorf("immutable target capture digest changed")
	}
	var capture automaticArtistTargetCapture
	if json.Unmarshal(canonicalCapture, &capture) != nil || capture.SchemaVersion != 2 ||
		capture.GroupID != stored[0].GroupID || capture.GroupRevision != stored[0].Revision {
		return fmt.Errorf("immutable target capture is invalid")
	}
	return nil
}

func validateCanonicalMatchingAcquisitionIntent(intent MatchingAcquisitionIntent, intentDigest, planDigest, planBytes []byte) error {
	if !supportedMatchingAcquisitionIntentVersion(intent.SchemaVersion) {
		return fmt.Errorf("saved intent schema version is unsupported")
	}
	canonicalIntent := intent
	var err error
	canonicalIntent.CapturedMembers, err = normalizeCapturedMatchingMembers(intent.CapturedMembers)
	if err != nil {
		return fmt.Errorf("saved capture is invalid")
	}
	canonicalIntent.InitialProviderInputs = append([]MatchingAcquisitionProviderRequest(nil), intent.InitialProviderInputs...)
	for index := range canonicalIntent.InitialProviderInputs {
		request := &canonicalIntent.InitialProviderInputs[index]
		if intent.SchemaVersion == matchingAutomaticFallbackAcquisitionIntentVersion {
			if (request.Kind != "provider_release_search" && request.Kind != "provider_recording_search") || request.CacheKey == "" {
				return fmt.Errorf("saved initial provider input is invalid")
			}
		} else if request.Kind != "provider_artist_search" {
			return fmt.Errorf("saved initial provider input is invalid")
		}
		canonicalInput, err := canonicalMatchingJSON(request.Input)
		if err != nil {
			return fmt.Errorf("saved initial provider input is invalid")
		}
		request.Input = canonicalInput
	}
	encodedIntent, err := canonicalMatchingAcquisitionIntentBytes(canonicalIntent)
	if err != nil {
		return fmt.Errorf("saved intent is invalid")
	}
	actualIntentDigest := sha256.Sum256(encodedIntent)
	if !equalDigest(intentDigest, actualIntentDigest[:]) {
		return fmt.Errorf("saved intent digest changed")
	}
	actualCaptureDigest, err := matchingMetadataCaptureDigest(canonicalIntent.CapturedMembers)
	if err != nil || intent.CaptureDigest != actualCaptureDigest {
		return fmt.Errorf("saved capture digest changed")
	}
	canonicalPlan, err := canonicalMatchingJSON(planBytes)
	if err != nil {
		return fmt.Errorf("immutable matching plan is invalid")
	}
	actualPlanDigest := sha256.Sum256(canonicalPlan)
	if !equalDigest(planDigest, actualPlanDigest[:]) || intent.PlanDigest != fmt.Sprintf("%x", actualPlanDigest[:]) {
		return fmt.Errorf("saved intent does not match immutable matching plan")
	}
	var planEnvelope struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(planBytes, &planEnvelope); err != nil {
		return fmt.Errorf("immutable matching plan is invalid")
	}
	switch planEnvelope.SchemaVersion {
	case 1:
		if intent.SchemaVersion != matchingAcquisitionIntentVersion || intent.FenceVersion != 0 {
			return fmt.Errorf("saved intent scope differs from immutable matching plan")
		}
	case 2, 3:
		var plan matchingPublisherPlan
		if intent.SchemaVersion != matchingAcquisitionIntentVersion || intent.FenceVersion != 0 ||
			json.Unmarshal(planBytes, &plan) != nil || plan.GroupingEpoch != intent.GroupingEpoch ||
			plan.PolicyVersion != intent.PolicyVersion || !equalMatchingTargets(plan.Targets, intent.Targets) {
			return fmt.Errorf("saved intent scope differs from immutable matching plan")
		}
	case 4:
		var plan struct {
			SchemaVersion          int             `json:"schema_version"`
			Intent                 string          `json:"intent"`
			Mode                   string          `json:"mode"`
			TargetCaptureDigest    string          `json:"target_capture_digest"`
			LayoutTargetSHA256     string          `json:"layout_target_sha256,omitempty"`
			PolicyVersion          string          `json:"policy_version"`
			ArtistQueryPlanVersion int             `json:"artist_query_plan_version"`
			QueryDescriptor        json.RawMessage `json:"query_descriptor"`
		}
		if json.Unmarshal(planBytes, &plan) != nil || intent.SchemaVersion != 2 || intent.FenceVersion != 2 ||
			plan.Intent != "automatic_artist_acquisition" || plan.Mode != "automatic" ||
			intent.TargetCaptureDigest == "" || intent.TargetCaptureDigest != plan.TargetCaptureDigest ||
			intent.PolicyVersion != plan.PolicyVersion || intent.ArtistQueryPlanVersion != plan.ArtistQueryPlanVersion ||
			len(intent.QueryDescriptor) == 0 || len(plan.QueryDescriptor) == 0 {
			return fmt.Errorf("saved intent scope differs from immutable matching plan")
		}
		intentQuery, intentQueryErr := canonicalMatchingJSON(intent.QueryDescriptor)
		planQuery, planQueryErr := canonicalMatchingJSON(plan.QueryDescriptor)
		if intentQueryErr != nil || planQueryErr != nil || !equalDigest(intentQuery, planQuery) {
			return fmt.Errorf("saved intent query differs from immutable matching plan")
		}
		if err := validateMatchingAcquisitionLayoutTarget(intent, plan.LayoutTargetSHA256, plan.TargetCaptureDigest); err != nil {
			return err
		}
	case 5:
		var plan struct {
			Intent                 string                          `json:"intent"`
			Mode                   string                          `json:"mode"`
			TargetCaptureDigest    string                          `json:"target_capture_digest"`
			MetadataDigest         string                          `json:"metadata_capture_digest"`
			LayoutTargetSHA256     string                          `json:"layout_target_sha256,omitempty"`
			PolicyVersion          string                          `json:"policy_version"`
			FallbackQueryPlan      json.RawMessage                 `json:"fallback_query_plan"`
			FallbackProviderSource *MatchingFallbackProviderSource `json:"fallback_provider_source,omitempty"`
		}
		if json.Unmarshal(planBytes, &plan) != nil || intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion || intent.FenceVersion != 2 ||
			plan.Intent != "automatic_fallback_acquisition" || plan.Mode != "automatic" ||
			intent.TargetCaptureDigest == "" || intent.TargetCaptureDigest != plan.TargetCaptureDigest ||
			intent.CaptureDigest != plan.MetadataDigest || intent.PolicyVersion != plan.PolicyVersion || len(intent.FallbackQueryPlan) == 0 || len(plan.FallbackQueryPlan) == 0 {
			return fmt.Errorf("saved intent scope differs from immutable matching plan")
		}
		if err := validateMatchingAcquisitionLayoutTarget(intent, plan.LayoutTargetSHA256, plan.TargetCaptureDigest); err != nil {
			return err
		}
		intentPlan, intentPlanErr := policy.CanonicalFallbackQueryPlan(intent.FallbackQueryPlan)
		planPlan, planPlanErr := policy.CanonicalFallbackQueryPlan(plan.FallbackQueryPlan)
		if intentPlanErr != nil || planPlanErr != nil || !equalDigest(intentPlan, planPlan) {
			return fmt.Errorf("saved intent fallback plan differs from immutable plan")
		}
		if !matchingFallbackProviderSourcesEqual(intent.FallbackProviderSource, plan.FallbackProviderSource) {
			return fmt.Errorf("saved intent fallback provider source differs from immutable plan")
		}
		var typedPlan policy.TypedFallbackQueryPlan
		if json.Unmarshal(intentPlan, &typedPlan) != nil || (len(typedPlan.Stages) == 0 && len(intent.InitialProviderInputs) != 0) || (len(typedPlan.Stages) > 0 && len(intent.InitialProviderInputs) != 1) {
			return fmt.Errorf("saved fallback initial provider scope is invalid")
		}
		if len(typedPlan.Stages) > 0 && validateFallbackProviderInput(typedPlan.Stages[0], &Operation{Kind: intent.InitialProviderInputs[0].Kind, InputSnapshot: intent.InitialProviderInputs[0].Input, ProviderCacheKey: fallbackStringPointer(intent.InitialProviderInputs[0].CacheKey)}) != nil {
			return fmt.Errorf("saved fallback initial provider scope is invalid")
		}
	default:
		return fmt.Errorf("immutable matching plan version is unsupported")
	}
	return nil
}

// validateMatchingAcquisitionLayoutTarget verifies the optional frozen layout
// target against the immutable plan fields that bind it. Artist and fallback
// admissions share this evidence shape and both require symmetric presence.
func validateMatchingAcquisitionLayoutTarget(intent MatchingAcquisitionIntent, layoutTargetSHA256, targetCaptureDigest string) error {
	if (len(intent.LayoutTarget) != 0) != (layoutTargetSHA256 != "") {
		return fmt.Errorf("saved layout target binding is incomplete")
	}
	if len(intent.LayoutTarget) == 0 {
		return nil
	}
	// The layout target digest is part of the canonical plan, whose digest is
	// already bound to the intent. Checking the raw capture against that field
	// keeps the optional preparatory plumbing tamper-evident.
	canonicalLayoutTarget, err := canonicalMatchingJSON(intent.LayoutTarget)
	if err != nil {
		return fmt.Errorf("saved layout target is invalid")
	}
	layoutDigest := sha256.Sum256(canonicalLayoutTarget)
	if layoutTargetSHA256 != fmt.Sprintf("%x", layoutDigest[:]) {
		return fmt.Errorf("saved layout target differs from immutable plan")
	}
	if len(intent.Targets) != 1 {
		return fmt.Errorf("saved layout target scope is invalid")
	}
	var evidence matchingLayoutTargetEvidence
	if json.Unmarshal(canonicalLayoutTarget, &evidence) != nil ||
		evidence.SchemaVersion != matchingLayoutTargetEvidenceVersion ||
		evidence.Target.SchemaVersion != 2 ||
		evidence.Target.GroupID != intent.Targets[0].GroupID ||
		evidence.Target.GroupRevision != intent.Targets[0].Revision ||
		evidence.GroupingRevision != intent.GroupingEpoch ||
		evidence.PolicyVersion != MatchingLayoutPolicyVersion {
		return fmt.Errorf("saved layout target differs from its group snapshot")
	}
	targetBytes, err := json.Marshal(evidence.Target)
	if err != nil {
		return fmt.Errorf("saved layout target is invalid")
	}
	_, targetHash, err := automaticArtistTargetCaptureDigest(targetBytes)
	if err != nil || fmt.Sprintf("%x", targetHash[:]) != targetCaptureDigest {
		return fmt.Errorf("saved layout target differs from immutable target capture")
	}
	return nil
}

func fallbackStringPointer(value string) *string { return &value }

func supportedMatchingAcquisitionIntentVersion(version int) bool {
	return version == matchingAcquisitionIntentVersion || version == matchingAutomaticAcquisitionIntentVersion || version == matchingAutomaticFallbackAcquisitionIntentVersion
}

func canonicalMatchingAcquisitionIntentBytes(intent MatchingAcquisitionIntent) ([]byte, error) {
	if len(intent.QueryDescriptor) != 0 {
		canonicalQuery, err := canonicalMatchingJSON(intent.QueryDescriptor)
		if err != nil {
			return nil, err
		}
		intent.QueryDescriptor = canonicalQuery
	}
	if len(intent.FallbackQueryPlan) != 0 {
		canonicalPlan, err := policy.CanonicalFallbackQueryPlan(intent.FallbackQueryPlan)
		if err != nil {
			return nil, err
		}
		intent.FallbackQueryPlan = canonicalPlan
	}
	if len(intent.LayoutTarget) != 0 {
		canonicalLayoutTarget, err := canonicalMatchingJSON(intent.LayoutTarget)
		if err != nil {
			return nil, err
		}
		intent.LayoutTarget = canonicalLayoutTarget
	}
	intent.CapturedMembers = append([]MatchingAcquisitionCapturedMember(nil), intent.CapturedMembers...)
	for index := range intent.CapturedMembers {
		canonicalTags, err := canonicalMatchingJSON(intent.CapturedMembers[index].Tags)
		if err != nil {
			return nil, err
		}
		intent.CapturedMembers[index].Tags = canonicalTags
	}
	intent.InitialProviderInputs = append([]MatchingAcquisitionProviderRequest(nil), intent.InitialProviderInputs...)
	for index := range intent.InitialProviderInputs {
		canonicalInput, err := canonicalMatchingJSON(intent.InitialProviderInputs[index].Input)
		if err != nil {
			return nil, err
		}
		intent.InitialProviderInputs[index].Input = canonicalInput
	}
	return json.Marshal(intent)
}

func matchingFallbackProviderSourcesEqual(left, right *MatchingFallbackProviderSource) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func canonicalMatchingJSON(value json.RawMessage) (json.RawMessage, error) {
	var decoded any
	decoder := json.NewDecoder(strings.NewReader(string(value)))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("JSON has trailing data")
	}
	encoded, err := json.Marshal(decoded)
	return encoded, err
}

func equalMatchingTargets(left, right []MatchingTarget) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// AdvanceMatchingAcquisitionForDelivery atomically appends an evidence-backed
// phase, admits its prepared provider children, registers their dependencies,
// and consumes the current parent delivery into waiting_provider. A failed
// River insert rolls back every part of that transition.
func (repository *SetupManagerRepository) AdvanceMatchingAcquisitionForDelivery(
	ctx context.Context,
	client RiverInserter,
	operationID uuid.UUID,
	attempt int,
	riverJobID int64,
	claim MatchingDeliveryClaim,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
	children []MatchingProviderRequest,
) (bool, error) {
	return repository.advanceMatchingAcquisitionForDelivery(ctx, client, operationID, attempt, riverJobID, claim, expectedRevision, phase, children, nil)
}

func (repository *SetupManagerRepository) advanceMatchingAcquisitionForDelivery(
	ctx context.Context,
	client RiverInserter,
	operationID uuid.UUID,
	attempt int,
	riverJobID int64,
	claim MatchingDeliveryClaim,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
	children []MatchingProviderRequest,
	fallbackProof *MatchingFallbackSearchProof,
) (bool, error) {
	if client == nil || operationID == uuid.Nil || attempt < 1 || riverJobID < 1 || claim.ExecutionEpoch < 1 || claim.RiverAttempt < 1 ||
		expectedRevision < 0 || phase.Revision != expectedRevision+1 || phase.Phase == "" {
		return false, fmt.Errorf("advance matching acquisition: invalid transition fence")
	}
	if err := validateAcquisitionJSON(phase.Input, "input"); err != nil {
		return false, fmt.Errorf("advance matching acquisition: %w", err)
	}
	if err := validateAcquisitionJSON(phase.Output, "output"); err != nil {
		return false, fmt.Errorf("advance matching acquisition: %w", err)
	}
	if len(phase.ResponseProvenance) == 0 || !json.Valid(phase.ResponseProvenance) || phase.ResponseProvenance[0] != '[' {
		return false, fmt.Errorf("advance matching acquisition: response provenance must be a JSON array")
	}
	var provenance []matchingAcquisitionResponseProvenance
	if err := json.Unmarshal(phase.ResponseProvenance, &provenance); err != nil {
		return false, fmt.Errorf("advance matching acquisition: decode response provenance: %w", err)
	}
	if len(provenance) != 1 {
		return false, fmt.Errorf("advance matching acquisition: exactly one accepted page response is required")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("advance matching acquisition: lock output gate: %w", err)
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return fmt.Errorf("advance matching acquisition: lock source mutation gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("advance matching acquisition: lock provider configuration: %w", err)
		}
		var sourceFence matchingAcquisitionSourceFence
		var fenceVersion int
		if err := tx.NewRaw(`SELECT run.provider_source_id, run.provider_configuration_identity, source.provider_id, source.endpoint, run.fence_version
			FROM matching_run run JOIN provider_source source ON source.id=run.provider_source_id WHERE run.id=?`, operationID).Scan(ctx,
			&sourceFence.SourceID, &sourceFence.Identity, &sourceFence.ProviderID, &sourceFence.Endpoint, &fenceVersion); err != nil {
			return fmt.Errorf("advance matching acquisition: read run source fence: %w", err)
		}
		var configIdentity, sourceIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &configIdentity); err != nil || configIdentity != sourceFence.Identity {
			return nil
		}
		if err := tx.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=? FOR SHARE`, sourceFence.SourceID).Scan(ctx, &sourceIdentity); err != nil || sourceIdentity != sourceFence.Identity {
			return nil
		}
		var lockedGroups []uuid.UUID
		if err := tx.NewRaw(`SELECT generation.group_id FROM incoming_matching_generation generation
			JOIN matching_run_target target ON target.group_id=generation.group_id AND target.run_id=?
			JOIN incoming_group current_group ON current_group.id=target.group_id
			ORDER BY generation.group_id FOR UPDATE OF generation, current_group`, operationID).Scan(ctx, &lockedGroups); err != nil {
			return fmt.Errorf("advance matching acquisition: lock target groups: %w", err)
		}
		var stale bool
		switch fenceVersion {
		case 2:
			if err := validateMatchingRunFence(ctx, tx, operationID, fenceVersion); err != nil {
				return err
			}
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM matching_run_target target
				LEFT JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
				LEFT JOIN incoming_group current_group ON current_group.id=target.group_id
				WHERE target.run_id=? AND (generation.current_run_id IS DISTINCT FROM target.run_id OR
					generation.high_water IS DISTINCT FROM target.target_generation OR
					current_group.revision IS DISTINCT FROM target.captured_group_revision))`, operationID).Scan(ctx, &stale); err != nil {
				return fmt.Errorf("advance matching acquisition: validate target generations: %w", err)
			}
		case 1:
			if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_run_target target
			LEFT JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
			LEFT JOIN incoming_group current_group ON current_group.id=target.group_id
			WHERE target.run_id=? AND (generation.current_run_id IS DISTINCT FROM target.run_id OR
				generation.high_water IS DISTINCT FROM target.target_generation OR
				current_group.revision IS DISTINCT FROM target.captured_group_revision)
			) OR EXISTS (SELECT 1 FROM incoming_grouping_state WHERE singleton=true AND needs_refresh=true)`, operationID).Scan(ctx, &stale); err != nil {
				return fmt.Errorf("advance matching acquisition: validate target generations: %w", err)
			}
		default:
			return fmt.Errorf("advance matching acquisition: unsupported fence version %d", fenceVersion)
		}
		if stale {
			return nil
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != "matching_evaluation_v1" || operation.State != "running" || operation.Attempt != attempt || operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
			return nil
		}
		var run struct {
			State                string `bun:"state"`
			ExecutionEpoch       int64  `bun:"execution_epoch"`
			ActiveRiverJobID     *int64 `bun:"active_river_job_id"`
			ActiveRiverAttempt   *int   `bun:"active_river_attempt"`
			ActiveExecutionEpoch *int64 `bun:"active_execution_epoch"`
		}
		if err := tx.NewRaw(`SELECT state, execution_epoch, active_river_job_id, active_river_attempt, active_execution_epoch
			FROM matching_run WHERE id=? FOR NO KEY UPDATE`, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("advance matching acquisition: lock run: %w", err)
		}
		if run.State != "running" || run.ExecutionEpoch != claim.ExecutionEpoch || run.ActiveRiverJobID == nil || *run.ActiveRiverJobID != riverJobID ||
			run.ActiveRiverAttempt == nil || *run.ActiveRiverAttempt != claim.RiverAttempt || run.ActiveExecutionEpoch == nil || *run.ActiveExecutionEpoch != claim.ExecutionEpoch {
			return nil
		}
		var registered bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL)`, operationID, riverJobID, attempt).Scan(ctx, &registered); err != nil {
			return err
		}
		if !registered {
			return nil
		}
		var acquisition struct {
			Version  int    `bun:"intent_version"`
			Phase    string `bun:"current_phase"`
			Revision int64  `bun:"revision"`
			Intent   []byte `bun:"intent"`
		}
		if err := tx.NewRaw(`SELECT intent_version, current_phase, revision, intent FROM matching_acquisition WHERE run_id=? FOR UPDATE`, operationID).Scan(ctx, &acquisition); err != nil {
			return fmt.Errorf("advance matching acquisition: lock acquisition intent: %w", err)
		}
		if !supportedMatchingAcquisitionIntentVersion(acquisition.Version) || acquisition.Revision != expectedRevision {
			return nil
		}
		var intent MatchingAcquisitionIntent
		if err := json.Unmarshal(acquisition.Intent, &intent); err != nil || intent.SchemaVersion != acquisition.Version {
			return fmt.Errorf("advance matching acquisition: saved acquisition intent is invalid")
		}
		var previous MatchingAcquisitionPhase
		if err := tx.NewRaw(`SELECT revision, phase, input, output, response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision=?`, operationID, acquisition.Revision).Scan(ctx, &previous); err != nil {
			return fmt.Errorf("advance matching acquisition: read previous phase: %w", err)
		}
		if previous.Phase != acquisition.Phase {
			return fmt.Errorf("advance matching acquisition: saved phase cursor is inconsistent")
		}
		fallbackCompletion := acquisition.Phase == MatchingAcquisitionFallbackHydration && phase.Phase == MatchingAcquisitionFallbackApplicability &&
			fallbackProof == nil && intent.SchemaVersion == matchingAutomaticFallbackAcquisitionIntentVersion
		var pending int
		if fallbackCompletion {
			var hydrationInput struct {
				StageIndex int `json:"stage_index"`
			}
			var hydrationOutput struct {
				Lookups []struct {
					RequestID uuid.UUID `json:"request_id"`
				} `json:"lookups"`
			}
			if json.Unmarshal(previous.Input, &hydrationInput) != nil || json.Unmarshal(previous.Output, &hydrationOutput) != nil || hydrationInput.StageIndex < 0 || len(hydrationOutput.Lookups) == 0 {
				return fmt.Errorf("complete fallback hydration: registered lookup manifest is invalid")
			}
			requestIDs := make([]uuid.UUID, 0, len(hydrationOutput.Lookups))
			seenRequestIDs := make(map[uuid.UUID]struct{}, len(hydrationOutput.Lookups))
			for _, lookup := range hydrationOutput.Lookups {
				if lookup.RequestID == uuid.Nil {
					return fmt.Errorf("complete fallback hydration: registered lookup manifest is invalid")
				}
				if _, exists := seenRequestIDs[lookup.RequestID]; exists {
					return fmt.Errorf("complete fallback hydration: registered lookup manifest is invalid")
				}
				seenRequestIDs[lookup.RequestID] = struct{}{}
				requestIDs = append(requestIDs, lookup.RequestID)
			}
			var registeredChildren int
			if err := tx.NewRaw(`SELECT count(*) FROM matching_fallback_request_registration
				WHERE run_id=? AND stage_index=? AND role='lookup' AND request_id IN (?)`, operationID, hydrationInput.StageIndex, bun.List(requestIDs)).Scan(ctx, &registeredChildren); err != nil {
				return fmt.Errorf("complete fallback hydration: verify registered lookup membership: %w", err)
			}
			if registeredChildren != len(requestIDs) {
				return fmt.Errorf("complete fallback hydration: lookup manifest is not registered for current stage")
			}
			if err := tx.NewRaw(`SELECT count(*) FROM matching_provider_dependency dependency
				JOIN matching_fallback_request_registration registration ON registration.run_id=dependency.parent_run_id
					AND registration.request_id=dependency.request_id AND registration.stage_index=? AND registration.role='lookup'
				WHERE dependency.parent_run_id=? AND dependency.request_id IN (?) AND dependency.terminal_outcome IS NULL`,
				hydrationInput.StageIndex, operationID, bun.List(requestIDs)).Scan(ctx, &pending); err != nil {
				return fmt.Errorf("complete fallback hydration: check registered provider children: %w", err)
			}
		} else if err := tx.NewRaw(`SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND terminal_outcome IS NULL`, operationID).Scan(ctx, &pending); err != nil {
			return fmt.Errorf("advance matching acquisition: check previous provider children: %w", err)
		}
		if pending != 0 {
			if !fallbackCompletion {
				return fmt.Errorf("advance matching acquisition: previous provider children are still pending")
			}
			// A provider child always registers its own wake at settlement. Consume
			// only this intermediate wake and leave any other child wake intact.
			now := time.Now().UTC()
			result, err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`, now, operationID, riverJobID, attempt).Exec(ctx)
			if err != nil {
				return fmt.Errorf("complete fallback hydration: consume pending wake: %w", err)
			}
			if rows, err := result.RowsAffected(); err != nil || rows != 1 {
				return fmt.Errorf("complete fallback hydration: delivery is no longer registered")
			}
			if _, err := tx.NewRaw(`UPDATE matching_run SET state='waiting_provider', active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
				return fmt.Errorf("complete fallback hydration: park run: %w", err)
			}
			operation.Stage, operation.UpdatedAt = "waiting_provider", now
			if _, err := tx.NewUpdate().Model(operation).Column("stage", "updated_at").WherePK().Exec(ctx); err != nil {
				return fmt.Errorf("complete fallback hydration: park operation: %w", err)
			}
			changed = true
			return nil
		}
		if !supportedMatchingAcquisitionIntentVersion(acquisition.Version) || acquisition.Revision != expectedRevision ||
			!validMatchingAcquisitionTransition(acquisition.Phase, phase.Phase, children) {
			return nil
		}
		if len(intent.InitialProviderInputs) != 1 {
			return fmt.Errorf("advance matching acquisition: saved acquisition intent is invalid")
		}
		var admittedMode struct {
			CanonicalMode string `json:"canonical_mode"`
		}
		if acquisition.Phase == "admitted" && json.Unmarshal(previous.Output, &admittedMode) != nil {
			return fmt.Errorf("advance matching acquisition: admitted mode is invalid")
		}
		canonicalArtistSearch := acquisition.Phase == "admitted" && admittedMode.CanonicalMode == "canonical_artist_v1"
		canonicalArtistCard := acquisition.Phase == MatchingAcquisitionArtistCardLookup
		canonicalHeaders := acquisition.Phase == MatchingAcquisitionArtistCatalogPage && phase.Phase == "artist_release_headers"
		if canonicalArtistSearch && (acquisition.Version != matchingAutomaticAcquisitionIntentVersion || phase.Phase != MatchingAcquisitionArtistCardLookup) {
			return fmt.Errorf("advance matching acquisition: canonical artist admission requires an artist card")
		}
		if phase.Phase == MatchingAcquisitionArtistCardLookup && !canonicalArtistSearch {
			return fmt.Errorf("advance matching acquisition: artist card requires canonical artist admission")
		}
		if fallbackProof != nil {
			var currentInput, currentOutput struct {
				StageIndex       int       `json:"stage_index"`
				RequestID        uuid.UUID `json:"request_id"`
				PreviousRevision int64     `json:"previous_calculation_revision"`
				PreviousInput    string    `json:"previous_input_digest"`
				PreviousDecision string    `json:"previous_decision_digest"`
			}
			if len(previous.Input) > 0 && json.Unmarshal(previous.Input, &currentInput) != nil || json.Unmarshal(previous.Output, &currentOutput) != nil {
				return fmt.Errorf("advance matching acquisition: current fallback search identity is invalid")
			}
			stageIndex := currentInput.StageIndex
			if stageIndex == 0 {
				stageIndex = currentOutput.StageIndex
			}
			requestID := currentOutput.RequestID
			if stageIndex == 0 {
				requestID = intent.InitialProviderInputs[0].OperationID
			} else {
				prior, err := getMatchingFallbackCalculationReceipt(ctx, tx, operationID, currentInput.PreviousRevision)
				if err != nil || prior == nil || currentInput.PreviousRevision != previous.Revision-1 ||
					prior.StageIndex != stageIndex-1 || prior.LayoutDecision.Status != MatchingLayoutDecisionNone ||
					prior.InputDigest != currentInput.PreviousInput || prior.DecisionDigest != currentInput.PreviousDecision {
					return fmt.Errorf("advance matching acquisition: fallback search lacks its prior proved negative")
				}
			}
			if acquisition.Version != matchingAutomaticFallbackAcquisitionIntentVersion || acquisition.Phase != MatchingAcquisitionFallbackSearch ||
				fallbackProof.StageIndex != stageIndex || requestID == uuid.Nil || provenance[0].RequestID != requestID ||
				fallbackProof.RequestID != requestID || provenance[0].PayloadSHA != fallbackProof.PayloadSHA256 {
				return fmt.Errorf("advance matching acquisition: fallback proof does not match current search stage")
			}
			receipt, err := getMatchingFallbackSearchReceipt(ctx, tx, operationID, fallbackProof.RequestID)
			var registration fallbackRequestRegistration
			if err == nil && receipt != nil {
				registration, err = loadFallbackRequestRegistration(ctx, tx, operationID, stageIndex, "search", requestID)
			}
			if err != nil || receipt == nil || receipt.StageIndex != stageIndex || receipt.PayloadSHA256 != fallbackProof.PayloadSHA256 ||
				receipt.CacheKey != provenance[0].CacheKey || registration.RequestID != requestID ||
				!queryStageIdentity(intent, stageIndex, registration.Kind, receipt.CacheKey, receipt.RequestInput) {
				return fmt.Errorf("advance matching acquisition: immutable fallback search receipt does not match proof")
			}
			if err := validateFallbackHydrationChildren(children, sourceFence, intent, phase); err != nil {
				return err
			}
			if _, err := validateCanonicalFallbackSearchProof(phase, registration.Kind, *receipt, len(children)); err != nil {
				return err
			}
		} else if fallbackCompletion {
			if acquisition.Version != matchingAutomaticFallbackAcquisitionIntentVersion {
				return fmt.Errorf("complete fallback hydration: unsupported acquisition intent")
			}
			var input struct {
				StageIndex     int             `json:"stage_index"`
				ReleaseIDs     []string        `json:"release_ids"`
				SearchManifest json.RawMessage `json:"search_manifest"`
			}
			var oldOutput struct {
				Lookups []struct {
					ReleaseID string    `json:"release_id"`
					RequestID uuid.UUID `json:"request_id"`
					CacheKey  string    `json:"cache_key"`
				} `json:"lookups"`
			}
			var finalOutput struct {
				SearchReceipt  matchingAcquisitionResponseProvenance `json:"search_receipt"`
				SearchManifest json.RawMessage                       `json:"search_manifest"`
				LookupReceipts []struct {
					ReleaseID     string    `json:"release_id"`
					RequestID     uuid.UUID `json:"request_id"`
					CacheKey      string    `json:"cache_key"`
					PayloadSHA    string    `json:"payload_sha256"`
					ProjectionSHA string    `json:"projection_sha256"`
				} `json:"lookup_receipts"`
			}
			if json.Unmarshal(previous.Input, &input) != nil || json.Unmarshal(previous.Output, &oldOutput) != nil || json.Unmarshal(phase.Output, &finalOutput) != nil ||
				input.StageIndex < 0 || len(input.ReleaseIDs) == 0 || len(input.ReleaseIDs) != len(oldOutput.Lookups) || len(oldOutput.Lookups) != len(finalOutput.LookupReceipts) ||
				!matchingJSONEqual(phase.Input, previous.Input) || len(finalOutput.SearchManifest) == 0 || !matchingJSONEqual(finalOutput.SearchManifest, input.SearchManifest) {
				return fmt.Errorf("complete fallback hydration: persisted receipt manifest is invalid")
			}
			var searchProvenance []matchingAcquisitionResponseProvenance
			if json.Unmarshal(previous.ResponseProvenance, &searchProvenance) != nil || len(searchProvenance) != 1 || finalOutput.SearchReceipt != searchProvenance[0] {
				return fmt.Errorf("complete fallback hydration: accepted search evidence changed")
			}
			searchReceipt, err := getMatchingFallbackSearchReceipt(ctx, tx, operationID, searchProvenance[0].RequestID)
			if err != nil || searchReceipt == nil || searchReceipt.StageIndex != input.StageIndex || searchReceipt.PayloadSHA256 != searchProvenance[0].PayloadSHA {
				return fmt.Errorf("complete fallback hydration: immutable search receipt is unavailable")
			}
			var dependencyCount int
			if err := tx.NewRaw(`SELECT count(*) FROM matching_provider_dependency dependency
				JOIN matching_fallback_request_registration registration ON registration.run_id=dependency.parent_run_id
					AND registration.request_id=dependency.request_id AND registration.stage_index=? AND registration.role='lookup'
				JOIN operation ON operation.id=dependency.request_id
				WHERE dependency.parent_run_id=? AND operation.kind='provider_release_lookup'`, input.StageIndex, operationID).Scan(ctx, &dependencyCount); err != nil {
				return err
			}
			if dependencyCount != len(oldOutput.Lookups) {
				return fmt.Errorf("complete fallback hydration: registered dependency set differs from manifest")
			}
			for index, lookup := range oldOutput.Lookups {
				accepted := finalOutput.LookupReceipts[index]
				if lookup.ReleaseID != input.ReleaseIDs[index] || lookup.CacheKey != "release-lookup:"+lookup.ReleaseID || lookup.RequestID == uuid.Nil ||
					accepted.ReleaseID != lookup.ReleaseID || accepted.RequestID != lookup.RequestID || accepted.CacheKey != lookup.CacheKey || accepted.PayloadSHA == "" || accepted.ProjectionSHA == "" {
					return fmt.Errorf("complete fallback hydration: receipt list differs from registered manifest")
				}
				var succeeded bool
				if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=? AND cache_key=? AND terminal_outcome='succeeded')`, operationID, lookup.RequestID, lookup.CacheKey).Scan(ctx, &succeeded); err != nil || !succeeded {
					return fmt.Errorf("complete fallback hydration: lookup dependency is not successful")
				}
				receipt, err := getMatchingFallbackLookupReceipt(ctx, tx, operationID, lookup.RequestID)
				if err != nil || receipt == nil || receipt.StageIndex != input.StageIndex || receipt.CacheKey != lookup.CacheKey || receipt.PayloadSHA256 != accepted.PayloadSHA || receipt.ProjectionSHA256 != accepted.ProjectionSHA {
					return fmt.Errorf("complete fallback hydration: lookup receipt evidence is unavailable or changed")
				}
			}
		} else if canonicalHeaders {
			if acquisition.Version != matchingAutomaticAcquisitionIntentVersion {
				return fmt.Errorf("advance matching acquisition: release headers intent version is invalid")
			}
			if err := validateCanonicalArtistHeadersAdvance(ctx, tx, operationID, previous, phase, provenance[0], sourceFence, children); err != nil {
				return err
			}
		} else if canonicalArtistCard {
			if acquisition.Version != matchingAutomaticAcquisitionIntentVersion {
				return fmt.Errorf("advance matching acquisition: artist card intent version is invalid")
			}
			var childInput struct {
				Discography bool `json:"discography"`
			}
			if phase.Revision != 2 || children[0].Operation == nil ||
				json.Unmarshal(children[0].Operation.InputSnapshot, &childInput) != nil || !childInput.Discography {
				return fmt.Errorf("advance matching acquisition: artist card requires a compound browse")
			}
			if err := validateCanonicalArtistCardAdvance(ctx, tx, operationID, intent, previous, phase, provenance[0], sourceFence); err != nil {
				return err
			}
		} else if canonicalArtistSearch {
			initial := intent.InitialProviderInputs[0]
			if initial.Kind != "provider_artist_search" || initial.OperationID != provenance[0].RequestID || initial.CacheKey != provenance[0].CacheKey {
				return fmt.Errorf("advance matching acquisition: canonical artist search differs from admitted request")
			}
			if err := validateCanonicalArtistLookupChild(children, sourceFence, phase); err != nil {
				return err
			}
		} else if acquisition.Phase == "admitted" {
			var input struct {
				Offset int `json:"offset"`
			}
			var output struct {
				ArtistMBID string `json:"artist_mbid"`
				NextOffset int    `json:"next_offset"`
			}
			if json.Unmarshal(phase.Input, &input) != nil || json.Unmarshal(phase.Output, &output) != nil || input.Offset != 0 || output.NextOffset != 0 ||
				provenance[0].RequestID != intent.InitialProviderInputs[0].OperationID || provenance[0].CacheKey != intent.InitialProviderInputs[0].CacheKey {
				return fmt.Errorf("advance matching acquisition: initial browse must start at the first catalog page of the captured top artist")
			}
		} else {
			var priorOutput struct {
				ArtistMBID string    `json:"artist_mbid"`
				NextOffset int       `json:"next_offset"`
				RequestID  uuid.UUID `json:"next_request_id"`
				CacheKey   string    `json:"next_cache_key"`
			}
			var nextInput struct {
				ArtistMBID string `json:"artist_mbid"`
				Offset     int    `json:"offset"`
				Limit      int    `json:"limit"`
			}
			if json.Unmarshal(previous.Output, &priorOutput) != nil || json.Unmarshal(phase.Input, &nextInput) != nil ||
				!strings.EqualFold(nextInput.ArtistMBID, priorOutput.ArtistMBID) || nextInput.Offset != priorOutput.NextOffset || nextInput.Limit < 1 || nextInput.Limit > 100 ||
				priorOutput.RequestID != uuid.Nil && priorOutput.RequestID != provenance[0].RequestID || priorOutput.CacheKey != "" && priorOutput.CacheKey != provenance[0].CacheKey {
				return fmt.Errorf("advance matching acquisition: browse page does not continue the persisted artist cursor")
			}
			var precedingRequestIDs []uuid.UUID
			if err := tx.NewRaw(`SELECT operation.id FROM matching_provider_dependency dependency
				JOIN operation ON operation.id=dependency.request_id
				WHERE dependency.parent_run_id=? AND dependency.terminal_outcome='succeeded' AND operation.kind='provider_artist_release_browse'
				AND operation.input_snapshot->>'mbid'=? AND COALESCE((operation.input_snapshot->>'offset')::integer, 0)=?
				AND ((operation.input_snapshot->>'limit')::integer=? OR
					(operation.input_snapshot->>'discography'='true' AND dependency.cache_key=?))
				AND dependency.cache_key=?`, operationID, strings.ToLower(priorOutput.ArtistMBID), priorOutput.NextOffset, nextInput.Limit,
				"artist-discography:"+strings.ToLower(priorOutput.ArtistMBID), provenance[0].CacheKey).Scan(ctx, &precedingRequestIDs); err != nil {
				return fmt.Errorf("advance matching acquisition: resolve persisted preceding child: %w", err)
			}
			if len(precedingRequestIDs) != 1 || precedingRequestIDs[0] != provenance[0].RequestID {
				return fmt.Errorf("advance matching acquisition: response is not the exact persisted preceding browse child")
			}
		}
		for _, response := range provenance {
			if fallbackCompletion {
				continue
			}
			kind, payload, err := "", json.RawMessage(nil), error(nil)
			if fallbackProof != nil {
				receipt, receiptErr := getMatchingFallbackSearchReceipt(ctx, tx, operationID, response.RequestID)
				if receiptErr != nil || receipt == nil || receipt.PayloadSHA256 != response.PayloadSHA {
					return fmt.Errorf("advance matching acquisition: fallback proof receipt is invalid")
				}
				kind, payload = intent.InitialProviderInputs[0].Kind, receipt.Payload
			} else {
				kind, payload, err = validateMatchingAcquisitionResponse(ctx, tx, operationID, response)
			}
			if err != nil {
				return err
			}
			if fallbackProof != nil {
				if kind != "provider_release_search" && kind != "provider_recording_search" {
					return fmt.Errorf("advance matching acquisition: initial fallback request kind is invalid")
				}
			} else if canonicalHeaders {
				if kind != "provider_artist_release_browse" {
					return fmt.Errorf("advance matching acquisition: accepted discography kind is invalid")
				}
			} else if canonicalArtistCard {
				if kind != "provider_artist_lookup" {
					return fmt.Errorf("advance matching acquisition: accepted artist card kind is invalid")
				}
			} else if acquisition.Phase == "admitted" {
				if kind != "provider_artist_search" || !responseIsTopArtist(payload, phase.Output) {
					return fmt.Errorf("advance matching acquisition: first browse target is not the top artist from accepted search")
				}
			} else if kind != "provider_artist_release_browse" {
				return fmt.Errorf("advance matching acquisition: next browse response kind is invalid")
			} else if strings.HasPrefix(response.CacheKey, "artist-discography:") {
				if acquisition.Revision != 1 || phase.Revision != 2 || phase.Phase != "catalog_ready" ||
					!matchingDiscographyReceiptMatches(payload, phase.Input, phase.Output, previous.Output, response, sourceFence.SourceID, sourceFence.Identity) {
					return fmt.Errorf("advance matching acquisition: compound catalog receipt is invalid")
				}
			} else if !responseCursorMatches(payload, phase.Input, phase.Output, previous.Output) {
				return fmt.Errorf("advance matching acquisition: next browse cursor does not follow the accepted page")
			}
		}
		var phaseOutput struct {
			Complete bool `json:"complete"`
		}
		if err := json.Unmarshal(phase.Output, &phaseOutput); err != nil {
			return fmt.Errorf("advance matching acquisition: decode page completion state: %w", err)
		}
		if fallbackProof != nil {
			// The initial fallback handoff is intentionally a lookup-only stage;
			// later applicability, scoring, and sealing are separate transitions.
			if (len(children) == 0 && phase.Phase != MatchingAcquisitionFallbackApplicability) || (len(children) > 0 && phase.Phase != MatchingAcquisitionFallbackHydration) {
				return fmt.Errorf("advance matching acquisition: fallback handoff phase does not match its release set")
			}
		} else if fallbackCompletion {
			if len(children) != 0 || phase.Phase != MatchingAcquisitionFallbackApplicability {
				return fmt.Errorf("complete fallback hydration: applicability transition is invalid")
			}
		} else if canonicalArtistSearch || canonicalHeaders {
			// The lookup child was checked against the selected artist above.
		} else if phaseOutput.Complete {
			if phase.Phase != "catalog_ready" || len(children) != 0 || acquisition.Phase != MatchingAcquisitionArtistCatalogPage {
				return fmt.Errorf("advance matching acquisition: completed catalog page must enter catalog_ready without children")
			}
		} else {
			if phase.Phase != MatchingAcquisitionArtistCatalogPage || len(children) != 1 {
				return fmt.Errorf("advance matching acquisition: incomplete catalog page must admit exactly one next page")
			}
			if phase.Revision == 2 && !canonicalArtistCard {
				var childInput struct {
					Discography bool `json:"discography"`
				}
				if children[0].Operation != nil && json.Unmarshal(children[0].Operation.InputSnapshot, &childInput) == nil && childInput.Discography {
					return fmt.Errorf("advance matching acquisition: compound browse requires the canonical artist card")
				}
			}
			if err := validateMatchingAcquisitionChildren(children, sourceFence, phase); err != nil {
				return err
			}
		}
		for _, child := range children {
			if err := repository.createOperationAndEnqueueTx(ctx, tx, child.Operation, client, child.Args, nil); err != nil {
				return fmt.Errorf("advance matching acquisition: admit provider child: %w", err)
			}
			if _, err := tx.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id, request_id, cache_key) VALUES (?, ?, ?)`, operationID, child.Operation.ID, *child.Operation.ProviderCacheKey).Exec(ctx); err != nil {
				return fmt.Errorf("advance matching acquisition: register provider child: %w", err)
			}
			if fallbackProof != nil {
				if err := registerFallbackRequest(ctx, tx, operationID, fallbackProof.StageIndex, "lookup", sourceFence.SourceID, sourceFence.Identity, child.Operation); err != nil {
					return fmt.Errorf("advance matching acquisition: register fallback lookup: %w", err)
				}
			}
		}
		result, err := tx.NewRaw(`UPDATE matching_acquisition SET current_phase=?, revision=?
			WHERE run_id=? AND revision=? AND current_phase=?`, phase.Phase, phase.Revision, operationID, expectedRevision, acquisition.Phase).Exec(ctx)
		if err != nil {
			return fmt.Errorf("advance matching acquisition: update phase cursor: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			return fmt.Errorf("advance matching acquisition: phase changed during admission")
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_acquisition_phase(run_id, revision, phase, input, output, response_provenance)
			VALUES (?, ?, ?, ?::jsonb, ?::jsonb, ?::jsonb)`, operationID, phase.Revision, phase.Phase, string(phase.Input), string(phase.Output), string(phase.ResponseProvenance)).Exec(ctx); err != nil {
			return fmt.Errorf("advance matching acquisition: append phase: %w", err)
		}
		now := time.Now().UTC()
		consume, err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`, now, operationID, riverJobID, attempt).Exec(ctx)
		if err != nil {
			return fmt.Errorf("advance matching acquisition: consume parent delivery: %w", err)
		}
		if affected, err := consume.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("advance matching acquisition: parent delivery is no longer registered")
		}
		runState, operationStage := "waiting_provider", "waiting_provider"
		switch phase.Phase {
		case "catalog_ready":
			inserted, err := client.InsertTx(ctx, tx.Tx, MatchingEvaluationWakeArgs{OperationID: operationID}, nil)
			if err != nil {
				return fmt.Errorf("advance matching acquisition: enqueue catalog evaluation wake: %w", err)
			}
			if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 {
				return fmt.Errorf("advance matching acquisition: catalog evaluation wake has no River job")
			}
			if _, err := tx.NewRaw(`INSERT INTO matching_delivery(run_id, river_job_id, operation_attempt)
				VALUES (?, ?, ?)`, operationID, inserted.Job.ID, attempt).Exec(ctx); err != nil {
				return fmt.Errorf("advance matching acquisition: register catalog evaluation wake: %w", err)
			}
			runState, operationStage = "queued", "ranking_pending"
		case MatchingAcquisitionFallbackApplicability:
			inserted, err := client.InsertTx(ctx, tx.Tx, MatchingEvaluationWakeArgs{OperationID: operationID}, nil)
			if err != nil {
				return fmt.Errorf("advance matching acquisition: enqueue fallback applicability wake: %w", err)
			}
			if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 {
				return fmt.Errorf("advance matching acquisition: fallback applicability wake has no River job")
			}
			if _, err := tx.NewRaw(`INSERT INTO matching_delivery(run_id, river_job_id, operation_attempt) VALUES (?, ?, ?)`, operationID, inserted.Job.ID, attempt).Exec(ctx); err != nil {
				return fmt.Errorf("advance matching acquisition: register fallback applicability wake: %w", err)
			}
			runState, operationStage = "queued", "applicability_pending"
		case "artist_release_headers":
			if len(children) == 0 {
				inserted, err := client.InsertTx(ctx, tx.Tx, MatchingEvaluationWakeArgs{OperationID: operationID}, nil)
				if err != nil {
					return fmt.Errorf("advance matching acquisition: enqueue release headers wake: %w", err)
				}
				if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 {
					return fmt.Errorf("advance matching acquisition: release headers wake has no River job")
				}
				if _, err := tx.NewRaw(`INSERT INTO matching_delivery(run_id, river_job_id, operation_attempt) VALUES (?, ?, ?)`, operationID, inserted.Job.ID, attempt).Exec(ctx); err != nil {
					return fmt.Errorf("advance matching acquisition: register release headers wake: %w", err)
				}
				runState, operationStage = "queued", "waiting_provider"
			}
		}
		if _, err := tx.NewRaw(`UPDATE matching_run SET state=?, active_river_job_id=NULL,
			active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=?
			WHERE id=? AND execution_epoch=?`, runState, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
			return fmt.Errorf("advance matching acquisition: park matching run: %w", err)
		}
		operation.Stage, operation.UpdatedAt = operationStage, now
		if _, err := tx.NewUpdate().Model(operation).Column("stage", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("advance matching acquisition: park parent operation: %w", err)
		}
		changed = true
		return nil
	})
	return changed, err
}

type matchingAcquisitionResponseProvenance struct {
	RequestID  uuid.UUID `json:"request_id"`
	CacheKey   string    `json:"cache_key"`
	PayloadSHA string    `json:"payload_sha256"`
}

func validateMatchingAcquisitionResponse(ctx context.Context, tx bun.Tx, runID uuid.UUID, response matchingAcquisitionResponseProvenance) (string, json.RawMessage, error) {
	if response.RequestID == uuid.Nil || response.CacheKey == "" || len(response.PayloadSHA) != 64 {
		return "", nil, fmt.Errorf("advance matching acquisition: response provenance is incomplete")
	}
	frozen, err := hasAcceptedArtistResponses(ctx, tx, runID)
	if err != nil {
		return "", nil, err
	}
	if frozen {
		accepted, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, response)
		if err != nil {
			return "", nil, err
		}
		return accepted.Kind, accepted.Payload, nil
	}
	return "", nil, fmt.Errorf("advance matching acquisition: owned response receipt is unavailable; replan required")
}

func validMatchingAcquisitionTransition(current, next string, children []MatchingProviderRequest) bool {
	if current == MatchingAcquisitionArtistCatalogPage && next == "artist_release_headers" {
		return true
	}
	if current == "admitted" && next == MatchingAcquisitionArtistCardLookup && len(children) == 1 {
		return children[0].Operation != nil && children[0].Operation.Kind == "provider_artist_lookup"
	}
	if current == MatchingAcquisitionArtistCardLookup && next == MatchingAcquisitionArtistCatalogPage && len(children) == 1 {
		return children[0].Operation != nil && children[0].Operation.Kind == "provider_artist_release_browse"
	}
	if current == MatchingAcquisitionFallbackSearch && next == MatchingAcquisitionFallbackHydration && len(children) > 0 {
		return true
	}
	if current == MatchingAcquisitionFallbackSearch && next == MatchingAcquisitionFallbackApplicability && len(children) == 0 {
		return true
	}
	if current == MatchingAcquisitionFallbackHydration && next == MatchingAcquisitionFallbackApplicability && len(children) == 0 {
		return true
	}
	if current == MatchingAcquisitionArtistCatalogPage && next == "catalog_ready" && len(children) == 0 {
		return true
	}
	if next != MatchingAcquisitionArtistCatalogPage || len(children) != 1 {
		return false
	}
	if current != "admitted" && current != MatchingAcquisitionArtistCatalogPage {
		return false
	}
	for _, child := range children {
		if child.Operation == nil || child.Operation.Kind != "provider_artist_release_browse" {
			return false
		}
	}
	return true
}

func validateCanonicalArtistCardAdvance(ctx context.Context, tx bun.Tx, runID uuid.UUID, intent MatchingAcquisitionIntent, previous, phase MatchingAcquisitionPhase, provenance matchingAcquisitionResponseProvenance, source matchingAcquisitionSourceFence) error {
	var cursor struct {
		CanonicalMode string    `json:"canonical_mode"`
		ArtistMBID    string    `json:"artist_mbid"`
		RequestID     uuid.UUID `json:"next_request_id"`
		CacheKey      string    `json:"next_cache_key"`
	}
	var output struct {
		CanonicalMode string                     `json:"canonical_mode"`
		ArtistMBID    string                     `json:"artist_mbid"`
		ArtistRef     MatchingCanonicalEntityRef `json:"artist_ref"`
	}
	if json.Unmarshal(previous.Output, &cursor) != nil || json.Unmarshal(phase.Output, &output) != nil ||
		cursor.CanonicalMode != "canonical_artist_v1" || !validCanonicalID(cursor.ArtistMBID) ||
		cursor.RequestID != provenance.RequestID || cursor.CacheKey != provenance.CacheKey ||
		cursor.CacheKey != "artist-lookup:"+cursor.ArtistMBID ||
		output.CanonicalMode != cursor.CanonicalMode || output.ArtistMBID != cursor.ArtistMBID {
		return fmt.Errorf("advance matching acquisition: artist card cursor is invalid")
	}
	receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance)
	if err != nil || receipt.Kind != "provider_artist_lookup" || receipt.Canonical == nil {
		return fmt.Errorf("advance matching acquisition: accepted artist card is unavailable")
	}
	deps := receipt.Canonical
	if deps.Scope.ProviderSourceID != source.SourceID || deps.Scope.ConfigurationIdentity != source.Identity ||
		len(deps.Entities) != 1 || len(deps.Discographies) != 0 ||
		deps.Entities[0] != output.ArtistRef || output.ArtistRef.Kind != "artist" ||
		output.ArtistRef.MBID != cursor.ArtistMBID || output.ArtistRef.Absent || output.ArtistRef.ContentRevision <= 0 ||
		musicbrainz.ValidateLookupPayload("artist", cursor.ArtistMBID, receipt.Payload) != nil {
		return fmt.Errorf("advance matching acquisition: accepted artist card proof is invalid")
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
		return fmt.Errorf("advance matching acquisition: artist card revision changed: %w", err)
	}
	var artist struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(receipt.Payload, &artist) != nil || strings.TrimSpace(artist.Name) == "" || len(intent.CapturedMembers) == 0 {
		return fmt.Errorf("advance matching acquisition: artist card or metadata capture is invalid")
	}
	tags := make([]json.RawMessage, 0, len(intent.CapturedMembers))
	for _, member := range intent.CapturedMembers {
		tags = append(tags, member.Tags)
	}
	fit, available, err := matchingfit.Fit(tags, artist.Name)
	if err != nil {
		return fmt.Errorf("advance matching acquisition: evaluate artist card fit: %w", err)
	}
	if !available || fit < 0.70 {
		return fmt.Errorf("advance matching acquisition: artist card does not satisfy fit policy")
	}
	return nil
}

func validateCanonicalArtistLookupChild(children []MatchingProviderRequest, source matchingAcquisitionSourceFence, phase MatchingAcquisitionPhase) error {
	var input struct {
		ArtistMBID string `json:"artist_mbid"`
	}
	var output struct {
		CanonicalMode string    `json:"canonical_mode"`
		ArtistMBID    string    `json:"artist_mbid"`
		RequestID     uuid.UUID `json:"next_request_id"`
		CacheKey      string    `json:"next_cache_key"`
	}
	if len(children) != 1 || json.Unmarshal(phase.Input, &input) != nil || json.Unmarshal(phase.Output, &output) != nil ||
		output.CanonicalMode != "canonical_artist_v1" || !validCanonicalID(output.ArtistMBID) || input.ArtistMBID != output.ArtistMBID {
		return fmt.Errorf("advance matching acquisition: canonical artist lookup output is invalid")
	}
	child := children[0]
	op := child.Operation
	if op == nil || op.ID == uuid.Nil || op.Kind != "provider_artist_lookup" || op.State != "queued" ||
		op.ProviderSourceID == nil || *op.ProviderSourceID != source.SourceID ||
		op.ProviderConfigurationIdentity == nil || *op.ProviderConfigurationIdentity != source.Identity ||
		op.ProviderID == nil || *op.ProviderID != source.ProviderID || op.ProviderEndpoint != source.Endpoint ||
		op.ProviderCacheKey == nil || *op.ProviderCacheKey != "artist-lookup:"+output.ArtistMBID ||
		op.ProviderExplicitRefresh || output.RequestID != op.ID || output.CacheKey != *op.ProviderCacheKey ||
		child.Args == nil || child.Args.Kind() != "provider_fetch_v1" {
		return fmt.Errorf("advance matching acquisition: canonical artist lookup child fence is invalid")
	}
	var request struct {
		SchemaVersion int    `json:"schema_version"`
		MBID          string `json:"mbid"`
		Query         string `json:"query"`
		Offset        int    `json:"offset"`
		Limit         int    `json:"limit"`
		Discography   bool   `json:"discography"`
	}
	if json.Unmarshal(op.InputSnapshot, &request) != nil || request.SchemaVersion != 1 || request.MBID != output.ArtistMBID ||
		request.Query != "" || request.Offset != 0 || request.Limit != 0 || request.Discography {
		return fmt.Errorf("advance matching acquisition: canonical artist lookup request is invalid")
	}
	argsJSON, err := json.Marshal(child.Args)
	if err != nil {
		return fmt.Errorf("advance matching acquisition: encode artist lookup arguments: %w", err)
	}
	var args struct {
		OperationID uuid.UUID `json:"operation_id"`
		Discography bool      `json:"discography"`
	}
	if json.Unmarshal(argsJSON, &args) != nil || args.OperationID != op.ID || args.Discography {
		return fmt.Errorf("advance matching acquisition: canonical artist lookup arguments are invalid")
	}
	return nil
}

func validateFallbackHydrationChildren(children []MatchingProviderRequest, source matchingAcquisitionSourceFence, intent MatchingAcquisitionIntent, phase MatchingAcquisitionPhase) error {
	var plan policy.TypedFallbackQueryPlan
	if len(intent.FallbackQueryPlan) == 0 || json.Unmarshal(intent.FallbackQueryPlan, &plan) != nil || len(plan.Stages) == 0 {
		return fmt.Errorf("advance matching acquisition: immutable fallback plan is invalid")
	}
	var input struct {
		ReleaseIDs []string `json:"release_ids"`
	}
	var output struct {
		Lookups []struct {
			ReleaseID string    `json:"release_id"`
			RequestID uuid.UUID `json:"request_id"`
			CacheKey  string    `json:"cache_key"`
		} `json:"lookups"`
	}
	if json.Unmarshal(phase.Input, &input) != nil || json.Unmarshal(phase.Output, &output) != nil || len(input.ReleaseIDs) != len(children) || len(output.Lookups) != len(children) {
		return fmt.Errorf("advance matching acquisition: fallback release lookup manifest is invalid")
	}
	seen := make(map[string]bool, len(children))
	for i, id := range input.ReleaseIDs {
		parsed, err := uuid.Parse(id)
		child := children[i].Operation
		if err != nil || parsed.String() != id || (i > 0 && input.ReleaseIDs[i-1] >= id) || seen[id] || child == nil || child.ID == uuid.Nil ||
			child.Kind != "provider_release_lookup" || child.ProviderSourceID == nil || *child.ProviderSourceID != source.SourceID ||
			child.ProviderConfigurationIdentity == nil || *child.ProviderConfigurationIdentity != source.Identity || child.ProviderID == nil || *child.ProviderID != source.ProviderID ||
			child.ProviderEndpoint != source.Endpoint || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "release-lookup:"+id || child.ProviderExplicitRefresh {
			return fmt.Errorf("advance matching acquisition: fallback lookup child fence is invalid")
		}
		var lookup struct {
			SchemaVersion int    `json:"schema_version"`
			MBID          string `json:"mbid"`
		}
		if json.Unmarshal(child.InputSnapshot, &lookup) != nil || lookup.SchemaVersion != 1 || lookup.MBID != id || children[i].Args == nil || children[i].Args.Kind() != "provider_fetch_v1" {
			return fmt.Errorf("advance matching acquisition: fallback lookup child intent is invalid")
		}
		var args struct {
			OperationID uuid.UUID `json:"operation_id"`
		}
		encoded, err := json.Marshal(children[i].Args)
		if err != nil || json.Unmarshal(encoded, &args) != nil || args.OperationID != child.ID || output.Lookups[i].ReleaseID != id || output.Lookups[i].RequestID != child.ID || output.Lookups[i].CacheKey != *child.ProviderCacheKey {
			return fmt.Errorf("advance matching acquisition: fallback lookup descriptor differs from child")
		}
		seen[id] = true
	}
	return nil
}

func fallbackReceiptReleaseIDs(kind string, payload json.RawMessage) ([]string, error) {
	var envelope struct {
		Count      *int `json:"count"`
		Offset     *int `json:"offset"`
		Recordings *[]struct {
			ID       string `json:"id"`
			Releases *[]struct {
				ID string `json:"id"`
			} `json:"releases"`
		} `json:"recordings"`
		Releases *[]struct {
			ID string `json:"id"`
		} `json:"releases"`
	}
	if json.Unmarshal(payload, &envelope) != nil || envelope.Count == nil || envelope.Offset == nil || *envelope.Count < 0 || *envelope.Offset != 0 {
		return nil, fmt.Errorf("search response envelope is invalid")
	}
	set := make(map[string]struct{})
	add := func(value string) error {
		id, err := uuid.Parse(value)
		if err != nil {
			return fmt.Errorf("search response MBID is invalid")
		}
		set[id.String()] = struct{}{}
		return nil
	}
	switch kind {
	case "provider_release_search":
		if envelope.Releases == nil || len(*envelope.Releases) > 10 || *envelope.Count < len(*envelope.Releases) {
			return nil, fmt.Errorf("release result list is invalid")
		}
		for _, hit := range *envelope.Releases {
			if err := add(hit.ID); err != nil {
				return nil, err
			}
		}
	case "provider_recording_search":
		if envelope.Recordings == nil || len(*envelope.Recordings) > 10 || *envelope.Count < len(*envelope.Recordings) {
			return nil, fmt.Errorf("recording result list is invalid")
		}
		for _, hit := range *envelope.Recordings {
			if _, err := uuid.Parse(hit.ID); err != nil {
				return nil, fmt.Errorf("recording identity is invalid")
			}
			if hit.Releases == nil {
				return nil, fmt.Errorf("recording releases are missing")
			}
			for _, release := range *hit.Releases {
				if err := add(release.ID); err != nil {
					return nil, err
				}
			}
		}
	default:
		return nil, fmt.Errorf("search operation kind is invalid")
	}
	result := make([]string, 0, len(set))
	for id := range set {
		result = append(result, id)
	}
	sort.Strings(result)
	return result, nil
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func validateMatchingAcquisitionChildren(children []MatchingProviderRequest, source matchingAcquisitionSourceFence, phase MatchingAcquisitionPhase) error {
	type browseIntent struct {
		SchemaVersion int    `json:"schema_version"`
		MBID          string `json:"mbid"`
		Offset        int    `json:"offset"`
		Limit         int    `json:"limit"`
		Discography   bool   `json:"discography"`
	}
	var output struct {
		ArtistMBID string    `json:"artist_mbid"`
		NextOffset int       `json:"next_offset"`
		Complete   bool      `json:"complete"`
		RequestID  uuid.UUID `json:"next_request_id"`
		CacheKey   string    `json:"next_cache_key"`
	}
	if err := json.Unmarshal(phase.Output, &output); err != nil || output.ArtistMBID == "" || output.NextOffset < 0 || output.Complete {
		return fmt.Errorf("advance matching acquisition: artist catalog page output is invalid or already complete")
	}
	var input struct {
		ArtistMBID string `json:"artist_mbid"`
		Offset     int    `json:"offset"`
		Limit      int    `json:"limit"`
	}
	if err := json.Unmarshal(phase.Input, &input); err != nil || !strings.EqualFold(input.ArtistMBID, output.ArtistMBID) || input.Offset < 0 || input.Limit < 1 || input.Limit > 100 {
		return fmt.Errorf("advance matching acquisition: artist catalog page input is invalid")
	}
	seenCacheKeys := make(map[string]struct{}, len(children))
	seenIDs := make(map[uuid.UUID]struct{}, len(children))
	for _, child := range children {
		operation := child.Operation
		if operation == nil || operation.ID == uuid.Nil || operation.State != "queued" || operation.ProviderSourceID == nil || *operation.ProviderSourceID != source.SourceID ||
			operation.ProviderConfigurationIdentity == nil || *operation.ProviderConfigurationIdentity != source.Identity || operation.ProviderID == nil || *operation.ProviderID != source.ProviderID ||
			operation.ProviderEndpoint != source.Endpoint || operation.ProviderCacheKey == nil || strings.TrimSpace(*operation.ProviderCacheKey) == "" || child.Args == nil || child.Args.Kind() != "provider_fetch_v1" {
			return fmt.Errorf("advance matching acquisition: provider child fence is invalid")
		}
		if _, exists := seenCacheKeys[*operation.ProviderCacheKey]; exists {
			return fmt.Errorf("advance matching acquisition: duplicate provider child cache key")
		}
		seenCacheKeys[*operation.ProviderCacheKey] = struct{}{}
		if _, exists := seenIDs[operation.ID]; exists {
			return fmt.Errorf("advance matching acquisition: duplicate provider child operation id")
		}
		seenIDs[operation.ID] = struct{}{}
		encodedArgs, err := json.Marshal(child.Args)
		if err != nil {
			return fmt.Errorf("advance matching acquisition: encode provider child River arguments: %w", err)
		}
		var args struct {
			OperationID uuid.UUID `json:"operation_id"`
			Discography bool      `json:"discography"`
		}
		if err := json.Unmarshal(encodedArgs, &args); err != nil || args.OperationID != operation.ID {
			return fmt.Errorf("advance matching acquisition: provider child River arguments do not match operation")
		}
		var request browseIntent
		if err := json.Unmarshal(operation.InputSnapshot, &request); err != nil || request.SchemaVersion != 1 || !strings.EqualFold(request.MBID, output.ArtistMBID) {
			return fmt.Errorf("advance matching acquisition: browse child does not follow the saved artist cursor")
		}
		if request.Discography {
			id, err := uuid.Parse(request.MBID)
			var mode struct {
				CanonicalMode string `json:"canonical_mode"`
			}
			if json.Unmarshal(phase.Output, &mode) != nil {
				return fmt.Errorf("advance matching acquisition: invalid catalog mode")
			}
			if err != nil || id == uuid.Nil || id.String() != request.MBID || input.ArtistMBID != request.MBID ||
				(phase.Revision != 1 && (phase.Revision != 2 || mode.CanonicalMode != "canonical_artist_v1")) || input.Offset != 0 || input.Limit != 100 || output.NextOffset != 0 ||
				request.Offset != 0 || request.Limit != 100 || !args.Discography || operation.ProviderExplicitRefresh ||
				output.RequestID != operation.ID || output.CacheKey != *operation.ProviderCacheKey ||
				*operation.ProviderCacheKey != "artist-discography:"+request.MBID {
				return fmt.Errorf("advance matching acquisition: compound browse child is invalid")
			}
			continue
		}
		if args.Discography || request.Offset != output.NextOffset || request.Limit != input.Limit || output.RequestID != uuid.Nil && output.RequestID != operation.ID || output.CacheKey != "" && output.CacheKey != *operation.ProviderCacheKey {
			return fmt.Errorf("advance matching acquisition: browse child does not follow the saved artist cursor")
		}
		expectedCacheKey := fmt.Sprintf("artist-release-browse:%s:%d:%d", strings.ToLower(request.MBID), request.Offset, request.Limit)
		if *operation.ProviderCacheKey != expectedCacheKey {
			return fmt.Errorf("advance matching acquisition: browse child cache key does not match its saved cursor")
		}
	}
	return nil
}

func responseIsTopArtist(payload, phaseOutput json.RawMessage) bool {
	var response struct {
		Artists []struct {
			ID string `json:"id"`
		} `json:"artists"`
	}
	var output struct {
		ArtistMBID string `json:"artist_mbid"`
	}
	return json.Unmarshal(payload, &response) == nil && json.Unmarshal(phaseOutput, &output) == nil &&
		len(response.Artists) > 0 && strings.EqualFold(response.Artists[0].ID, output.ArtistMBID)
}

func responseCursorMatches(payload, phaseInput, phaseOutput, previousOutput json.RawMessage) bool {
	// The cached payload is the raw MusicBrainz artist release browse envelope,
	// which reports hyphenated release-count/release-offset keys. Parse them
	// strictly so an absent or null count/offset is never read as a real zero.
	var response struct {
		Offset   *int               `json:"release-offset"`
		Count    *int               `json:"release-count"`
		Releases *[]json.RawMessage `json:"releases"`
	}
	var input struct {
		Offset int `json:"offset"`
		Limit  int `json:"limit"`
	}
	var output struct {
		NextOffset   int      `json:"next_offset"`
		Complete     bool     `json:"complete"`
		CatalogCount *int     `json:"catalog_count"`
		Covered      int      `json:"covered_releases"`
		ReleaseIDs   []string `json:"release_ids"`
	}
	var previous struct {
		ReleaseIDs   []string `json:"release_ids"`
		CatalogCount *int     `json:"catalog_count"`
	}
	if json.Unmarshal(payload, &response) != nil || json.Unmarshal(phaseInput, &input) != nil || json.Unmarshal(phaseOutput, &output) != nil ||
		json.Unmarshal(previousOutput, &previous) != nil ||
		response.Offset == nil || response.Count == nil || response.Releases == nil ||
		input.Offset < 0 || input.Limit < 1 || *response.Offset != input.Offset || *response.Count < 0 || len(*response.Releases) > input.Limit ||
		len(*response.Releases) == 0 && *response.Offset < *response.Count || output.NextOffset != *response.Offset+len(*response.Releases) ||
		output.NextOffset > *response.Count || output.Complete != (output.NextOffset >= *response.Count) {
		return false
	}
	// Every appended catalog page must seal the accepted raw release count. An
	// omitted or null catalog_count is not a valid zero, and a sealed count that
	// differs from the accepted browse envelope is a tampered manifest.
	if output.CatalogCount == nil || *output.CatalogCount != *response.Count {
		return false
	}
	// The prior page's sealed count is the same catalog the accepted raw response
	// reports. It is legitimately absent only before the first browse establishes
	// it (offset zero with no prior releases); any continuation at a nonzero
	// offset must carry it, so a dropped count cannot silently reset the accepted
	// catalog size while keeping an exact release-id prefix.
	if previous.CatalogCount == nil {
		if input.Offset != 0 {
			return false
		}
	} else if *previous.CatalogCount != *response.Count {
		return false
	}
	if output.Covered != output.NextOffset || len(output.ReleaseIDs) != output.NextOffset || input.Offset != len(previous.ReleaseIDs) {
		return false
	}
	if len(output.ReleaseIDs) != len(previous.ReleaseIDs)+len(*response.Releases) {
		return false
	}
	seen := make(map[string]struct{}, len(output.ReleaseIDs))
	for index, id := range previous.ReleaseIDs {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id || output.ReleaseIDs[index] != id {
			return false
		}
		if _, duplicate := seen[id]; duplicate {
			return false
		}
		seen[id] = struct{}{}
	}
	for index, release := range *response.Releases {
		var item struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(release, &item) != nil {
			return false
		}
		parsed, err := uuid.Parse(item.ID)
		if err != nil || parsed.String() != strings.ToLower(item.ID) || output.ReleaseIDs[len(previous.ReleaseIDs)+index] != parsed.String() {
			return false
		}
		if _, duplicate := seen[parsed.String()]; duplicate {
			return false
		}
		seen[parsed.String()] = struct{}{}
	}
	return true
}

func validateAcquisitionJSON(value json.RawMessage, name string) error {
	var object map[string]json.RawMessage
	if len(value) == 0 || json.Unmarshal(value, &object) != nil || object == nil {
		return fmt.Errorf("matching acquisition %s must be a JSON object", name)
	}
	return nil
}
