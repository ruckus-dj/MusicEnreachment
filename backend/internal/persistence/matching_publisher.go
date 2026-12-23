package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublishMatchingEvaluationForDelivery atomically publishes evaluated results
// and completes the matching parent only for its registered current delivery.
// Delivery claiming/recovery and worker wiring intentionally remain separate.
func (repository *SetupManagerRepository) PublishMatchingEvaluationForDelivery(
	ctx context.Context,
	operationID uuid.UUID,
	attempt int,
	riverJobID int64,
	executionEpoch int64,
	evaluation IncomingMatchEvaluation,
	expected map[uuid.UUID]*string,
) (bool, error) {
	if expected == nil {
		return false, fmt.Errorf("publish matching evaluation: expected evaluation revisions are required")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Acquire the output gate before reading or locking any source/output rows.
		// This preserves the admission lock order shared with publication.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("publish matching evaluation: lock output gate: %w", err)
		}
		if err := validateIncomingMatchEvaluationStructure(evaluation, false); err != nil {
			return err
		}
		// Take the mutation gate before validation locks provider source rows.
		if err := lockMatchingEvaluationSources(ctx, tx, evaluation); err != nil {
			return fmt.Errorf("publish matching evaluation: lock source fingerprint mutations: %w", err)
		}
		if err := validateMatchingPlanEvaluation(ctx, tx, operationID, &evaluation); err != nil {
			return err
		}
		if err := validateIncomingMatchEvaluation(evaluation); err != nil {
			return err
		}
		// The shared helper locks source/group, authority, provider, and evaluation
		// state before replacing any published result.
		if err := replaceIncomingMatchesTx(ctx, tx, evaluation, expected, "manual_review", lockAndValidateMatchProvider); err != nil {
			return err
		}
		var targetIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT group_id FROM matching_run_target WHERE run_id=? ORDER BY group_id`, operationID).Scan(ctx, &targetIDs); err != nil {
			return fmt.Errorf("publish matching evaluation: read targets: %w", err)
		}
		if len(targetIDs) != len(evaluation.Groups) {
			return fmt.Errorf("publish matching evaluation: evaluated groups do not match the admitted targets")
		}
		generations := make([]matchingPublisherGeneration, 0, len(targetIDs))
		if err := tx.NewRaw(`SELECT generation.group_id, generation.high_water, generation.current_run_id,
			target.target_generation FROM incoming_matching_generation generation
			JOIN matching_run_target target ON target.group_id=generation.group_id AND target.run_id=?
			ORDER BY generation.group_id FOR UPDATE OF generation`, operationID).Scan(ctx, &generations); err != nil {
			return fmt.Errorf("publish matching evaluation: lock target generations: %w", err)
		}
		if len(generations) != len(targetIDs) {
			return fmt.Errorf("publish matching evaluation: target generation is unavailable")
		}
		for i := range generations {
			if generations[i].GroupID != targetIDs[i] || generations[i].CurrentRunID == nil || *generations[i].CurrentRunID != operationID || generations[i].HighWater != generations[i].TargetGeneration {
				return fmt.Errorf("publish matching evaluation: admitted target was superseded")
			}
		}

		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != "matching_evaluation_v1" || operation.State != "running" || operation.Attempt != attempt || operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
			return fmt.Errorf("publish matching evaluation: operation delivery is no longer current")
		}
		var run matchingPublisherRun
		if err := tx.NewRaw(`SELECT state, execution_epoch, current_river_job_id, active_river_job_id, active_execution_epoch
			FROM matching_run WHERE id=? AND operation_id=? FOR UPDATE`, operationID, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("publish matching evaluation: lock matching run: %w", err)
		}
		if run.State != "running" || run.ExecutionEpoch != executionEpoch || run.CurrentRiverJobID == nil || *run.CurrentRiverJobID != riverJobID || run.ActiveRiverJobID == nil || *run.ActiveRiverJobID != riverJobID || run.ActiveExecutionEpoch == nil || *run.ActiveExecutionEpoch != executionEpoch {
			return fmt.Errorf("publish matching evaluation: matching execution is no longer current")
		}
		var registered bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL)`, operationID, riverJobID, attempt).Scan(ctx, &registered); err != nil {
			return fmt.Errorf("publish matching evaluation: validate registered delivery: %w", err)
		}
		if !registered {
			return fmt.Errorf("publish matching evaluation: delivery is not registered or was already consumed")
		}
		var unsettled int
		if err := countPendingNonRecordingWaveDependencies(ctx, tx, operationID, &unsettled); err != nil {
			return fmt.Errorf("publish matching evaluation: validate provider dependencies: %w", err)
		}
		if unsettled != 0 {
			return fmt.Errorf("publish matching evaluation: provider dependencies are still pending")
		}
		now := time.Now().UTC()
		operation.State, operation.Stage = "succeeded", "succeeded"
		operation.SafeError = nil
		operation.FinishedAt = &now
		operation.ProviderDeliveryClaimedAt = nil
		operation.UpdatedAt = now
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "provider_delivery_claimed_at", "updated_at").WherePK()); err != nil {
			return fmt.Errorf("publish matching evaluation: complete operation: %w", err)
		}
		result, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='succeeded', active_river_job_id=NULL,
			active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, executionEpoch).Exec(ctx)
		if err != nil {
			return fmt.Errorf("publish matching evaluation: complete matching run: %w", err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("publish matching evaluation: matching run completion was not applied")
		}
		result, err = artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND consumed_at IS NULL`, now, operationID, riverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("publish matching evaluation: consume delivery: %w", err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("publish matching evaluation: delivery consumption was not applied")
		}
		changed = true
		return nil
	})
	return changed, err
}

type matchingPublisherGeneration struct {
	GroupID          uuid.UUID  `bun:"group_id"`
	HighWater        int64      `bun:"high_water"`
	CurrentRunID     *uuid.UUID `bun:"current_run_id"`
	TargetGeneration int64      `bun:"target_generation"`
}

type matchingPublisherRun struct {
	State                string `bun:"state"`
	ExecutionEpoch       int64  `bun:"execution_epoch"`
	CurrentRiverJobID    *int64 `bun:"current_river_job_id"`
	ActiveRiverJobID     *int64 `bun:"active_river_job_id"`
	ActiveExecutionEpoch *int64 `bun:"active_execution_epoch"`
}

type matchingPublisherRunPlan struct {
	Plan                  json.RawMessage `bun:"immutable_plan"`
	GroupingEpoch         int64           `bun:"grouping_epoch"`
	PolicyVersion         string          `bun:"policy_version"`
	ProviderSourceID      uuid.UUID       `bun:"provider_source_id"`
	ConfigurationIdentity string          `bun:"provider_configuration_identity"`
	FenceVersion          int             `bun:"fence_version"`
}

func validateMatchingPlanEvaluation(ctx context.Context, tx bun.Tx, runID uuid.UUID, evaluation *IncomingMatchEvaluation) error {
	if evaluation == nil {
		return fmt.Errorf("publish matching evaluation: evaluation is missing")
	}
	var run matchingPublisherRunPlan
	if err := tx.NewRaw(`SELECT immutable_plan, grouping_epoch, policy_version, provider_source_id, provider_configuration_identity, fence_version
		FROM matching_run WHERE id=?`, runID).Scan(ctx, &run); err != nil {
		return fmt.Errorf("publish matching evaluation: load admitted plan: %w", err)
	}
	if err := validateManualMatchingPlanEvaluation(ctx, tx, runID, run, *evaluation); err != nil {
		return err
	}
	evaluation.MatchingAuthorityMode = "manual_review"
	return captureMatchingRunTargetAuthorities(ctx, tx, runID, evaluation)
}

func captureMatchingRunTargetAuthorities(ctx context.Context, tx bun.Tx, runID uuid.UUID, evaluation *IncomingMatchEvaluation) error {
	var rows []struct {
		GroupID  uuid.UUID `bun:"group_id"`
		Revision int64     `bun:"authority_revision"`
	}
	// Read the captured authority revisions unlocked; replaceIncomingMatchesTx
	// re-locks each group authority under the source-mutation gate and rejects a
	// group whose revision no longer matches, so the target row lock belongs
	// after the gate, never before it.
	if err := tx.NewRaw(`SELECT group_id,authority_revision FROM matching_run_target WHERE run_id=? ORDER BY group_id`, runID).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("publish matching evaluation: read captured authority revisions: %w", err)
	}
	if len(rows) != len(evaluation.Groups) {
		return fmt.Errorf("publish matching evaluation: captured authority scope differs from evaluation")
	}
	evaluation.MatchingAuthorityRevisions = make(map[uuid.UUID]int64, len(rows))
	for _, row := range rows {
		evaluation.MatchingAuthorityRevisions[row.GroupID] = row.Revision
	}
	return nil
}

func validateManualMatchingPlanEvaluation(ctx context.Context, tx bun.Tx, runID uuid.UUID, run matchingPublisherRunPlan, evaluation IncomingMatchEvaluation) error {
	var plan struct {
		SchemaVersion int             `json:"schema_version"`
		Mode          string          `json:"mode"`
		RequestID     uuid.UUID       `json:"request_id"`
		GroupID       uuid.UUID       `json:"group_id"`
		GroupRevision string          `json:"group_revision"`
		Evaluation    *string         `json:"evaluation_revision"`
		ReleaseMBID   uuid.UUID       `json:"selected_release_mbid"`
		Plan          json.RawMessage `json:"plan"`
		GroupContext  json.RawMessage `json:"group_context"`
		SourceContext json.RawMessage `json:"source_context"`
		LookupID      uuid.UUID       `json:"lookup_operation_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(run.Plan))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil || decoder.Decode(new(any)) != io.EOF || plan.SchemaVersion != 1 || plan.Mode != "manual_review" || plan.RequestID == uuid.Nil || plan.GroupID == uuid.Nil || plan.GroupRevision == "" || plan.Evaluation != nil && *plan.Evaluation == "" || plan.ReleaseMBID == uuid.Nil || plan.LookupID == uuid.Nil || !jsonObject(plan.Plan) || !jsonObject(plan.GroupContext) || !jsonObject(plan.SourceContext) {
		return fmt.Errorf("publish matching evaluation: manual plan is invalid")
	}
	if run.FenceVersion != 1 || evaluation.ScopeVersion != 4 || evaluation.ExpectedGroupingEpoch != run.GroupingEpoch || evaluation.PolicyVersion != run.PolicyVersion || len(evaluation.Groups) != 1 || evaluation.Groups[0].GroupID != plan.GroupID || evaluation.Groups[0].GroupRevision != plan.GroupRevision || evaluation.Provider.ProviderSourceID != run.ProviderSourceID || evaluation.Provider.ConfigurationIdentity != run.ConfigurationIdentity {
		return fmt.Errorf("publish matching evaluation: manual evaluation differs from admitted scope")
	}
	var capturedSource struct {
		ProviderID            uuid.UUID `json:"provider_id"`
		ProviderSourceID      uuid.UUID `json:"provider_source_id"`
		Endpoint              string    `json:"endpoint"`
		ConfigurationIdentity string    `json:"configuration_identity"`
	}
	if err := json.Unmarshal(plan.SourceContext, &capturedSource); err != nil || capturedSource.ProviderID == uuid.Nil || capturedSource.ProviderSourceID != run.ProviderSourceID || capturedSource.Endpoint == "" || capturedSource.ConfigurationIdentity != run.ConfigurationIdentity {
		return fmt.Errorf("publish matching evaluation: captured manual provider scope is invalid")
	}
	var providerSource struct {
		ProviderID            uuid.UUID `bun:"provider_id"`
		Endpoint              string    `bun:"endpoint"`
		ConfigurationIdentity string    `bun:"configuration_identity"`
	}
	if err := tx.NewRaw(`SELECT provider_id,endpoint,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, capturedSource.ProviderSourceID).Scan(ctx, &providerSource); err != nil || providerSource.ProviderID != capturedSource.ProviderID || providerSource.Endpoint != capturedSource.Endpoint || providerSource.ConfigurationIdentity != capturedSource.ConfigurationIdentity || evaluation.Provider.ProviderID != capturedSource.ProviderID || evaluation.Provider.Endpoint != capturedSource.Endpoint {
		return fmt.Errorf("publish matching evaluation: captured manual provider source changed")
	}
	var admission struct {
		RunID              uuid.UUID       `bun:"run_id"`
		GroupID            uuid.UUID       `bun:"group_id"`
		GroupRevision      string          `bun:"group_revision"`
		EvaluationRevision *string         `bun:"evaluation_revision"`
		ReleaseMBID        uuid.UUID       `bun:"selected_release_mbid"`
		LookupID           uuid.UUID       `bun:"lookup_operation_id"`
		CacheKey           string          `bun:"cache_key"`
		Members            json.RawMessage `bun:"original_members"`
	}
	if err := tx.NewRaw(`SELECT run_id,group_id,group_revision,evaluation_revision,selected_release_mbid,lookup_operation_id,cache_key,original_members FROM manual_matching_admission WHERE request_id=? FOR SHARE`, plan.RequestID).Scan(ctx, &admission); err != nil {
		return fmt.Errorf("publish matching evaluation: read manual authority: %w", err)
	}
	if admission.RunID != runID || admission.GroupID != plan.GroupID || admission.GroupRevision != plan.GroupRevision || !equalOptionalString(admission.EvaluationRevision, plan.Evaluation) || admission.ReleaseMBID != plan.ReleaseMBID || admission.LookupID != plan.LookupID || admission.CacheKey != "release-lookup:"+strings.ToLower(plan.ReleaseMBID.String()) {
		return fmt.Errorf("publish matching evaluation: manual plan differs from immutable admission")
	}
	var authority struct {
		Version             int       `json:"version"`
		ExecutionMode       string    `json:"execution_mode"`
		SelectedReleaseMBID uuid.UUID `json:"selected_release_mbid"`
	}
	var evidence map[string]json.RawMessage
	if json.Unmarshal(evaluation.Groups[0].Evidence, &evidence) != nil {
		return fmt.Errorf("publish matching evaluation: manual evidence is invalid")
	}
	rawAuthority, exists := evidence["manual_authority"]
	if !exists {
		return fmt.Errorf("publish matching evaluation: manual authority evidence is missing")
	}
	decoder = json.NewDecoder(bytes.NewReader(rawAuthority))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&authority); err != nil || decoder.Decode(new(any)) != io.EOF || authority.Version != 1 || authority.ExecutionMode != "manual_review" || authority.SelectedReleaseMBID != plan.ReleaseMBID {
		return fmt.Errorf("publish matching evaluation: manual authority evidence differs from admission")
	}
	var lookupEvidence struct {
		RequestID        uuid.UUID `json:"request_id"`
		GroupID          uuid.UUID `json:"group_id"`
		ProjectionSHA256 string    `json:"projection_sha256"`
		PayloadSHA256    string    `json:"payload_sha256"`
	}
	rawLookup, exists := evidence["manual_lookup"]
	if !exists {
		return fmt.Errorf("publish matching evaluation: accepted manual lookup evidence is missing")
	}
	decoder = json.NewDecoder(bytes.NewReader(rawLookup))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&lookupEvidence); err != nil || decoder.Decode(new(any)) != io.EOF || lookupEvidence.RequestID != plan.RequestID || lookupEvidence.GroupID != plan.GroupID || len(lookupEvidence.ProjectionSHA256) != 64 || len(lookupEvidence.PayloadSHA256) != 64 {
		return fmt.Errorf("publish matching evaluation: accepted manual lookup evidence differs from admission")
	}
	var lookupSeal struct {
		RequestID             uuid.UUID      `bun:"request_id"`
		LookupID              uuid.UUID      `bun:"lookup_operation_id"`
		ProviderSourceID      uuid.UUID      `bun:"provider_source_id"`
		ConfigurationIdentity string         `bun:"configuration_identity"`
		CacheKey              string         `bun:"cache_key"`
		PayloadSHA256         []byte         `bun:"payload_sha256"`
		CacheRevision         *string        `bun:"cache_revision"`
		ProjectionSHA256      []byte         `bun:"projection_sha256"`
		CanonicalJSON         sql.NullString `bun:"canonical_dependencies"`
	}
	if err := tx.NewRaw(`SELECT seal.request_id,seal.lookup_operation_id,seal.provider_source_id,seal.configuration_identity,
		seal.cache_key,seal.payload_sha256,seal.cache_revision,seal.projection_sha256,seal.canonical_dependencies::text AS canonical_dependencies
		FROM manual_matching_lookup_seal seal
		JOIN manual_matching_admission admission ON admission.request_id=seal.request_id
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=admission.run_id AND dependency.request_id=seal.lookup_operation_id AND dependency.cache_key=seal.cache_key
		WHERE seal.request_id=? AND seal.lookup_operation_id=? AND seal.sealed_at IS NOT NULL
		AND dependency.terminal_outcome='succeeded'
		FOR SHARE OF seal,dependency`, plan.RequestID, plan.LookupID).Scan(ctx, &lookupSeal); err != nil {
		return fmt.Errorf("publish matching evaluation: read sealed manual lookup: %w", err)
	}
	evidencePayloadDigest := mustDecodeSHA256(lookupEvidence.PayloadSHA256)
	if lookupSeal.RequestID != plan.RequestID || lookupSeal.LookupID != plan.LookupID || lookupSeal.ProviderSourceID != capturedSource.ProviderSourceID ||
		lookupSeal.ConfigurationIdentity != capturedSource.ConfigurationIdentity || lookupSeal.CacheKey != admission.CacheKey ||
		len(lookupSeal.PayloadSHA256) != sha256.Size || len(lookupSeal.ProjectionSHA256) != sha256.Size ||
		!equalDigest(lookupSeal.ProjectionSHA256, mustDecodeSHA256(lookupEvidence.ProjectionSHA256)) ||
		len(evidencePayloadDigest) != sha256.Size || !equalDigest(lookupSeal.PayloadSHA256, evidencePayloadDigest) {
		return fmt.Errorf("publish matching evaluation: manual lookup does not match its immutable seal")
	}
	if !lookupSeal.CanonicalJSON.Valid || evaluation.Groups[0].CanonicalDependencies == nil {
		return fmt.Errorf("publish matching evaluation: manual canonical receipt is stale; reacquire the release: %w", ErrMatchingCanonicalDependenciesStale)
	}
	var sealed MatchingCanonicalDependencies
	decoder = json.NewDecoder(strings.NewReader(lookupSeal.CanonicalJSON.String))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&sealed); err != nil || decoder.Decode(new(any)) != io.EOF ||
		!canonicalDependenciesValid(sealed) || !reflect.DeepEqual(&sealed, evaluation.Groups[0].CanonicalDependencies) ||
		sealed.Scope.ProviderSourceID != capturedSource.ProviderSourceID || sealed.Scope.ConfigurationIdentity != capturedSource.ConfigurationIdentity {
		return fmt.Errorf("publish matching evaluation: manual canonical receipt differs from evaluation: %w", ErrMatchingCanonicalDependenciesStale)
	}
	selected := false
	for _, ref := range sealed.Entities {
		if ref.Kind == "release" && ref.MBID == plan.ReleaseMBID.String() && !ref.Absent && ref.ContentRevision > 0 {
			selected = true
		}
	}
	if !selected {
		return fmt.Errorf("publish matching evaluation: manual canonical receipt does not include selected release: %w", ErrMatchingCanonicalDependenciesStale)
	}
	cacheRevisions := evaluation.Provider.CacheRevisions
	_, hasCacheRevision := cacheRevisions[lookupSeal.CacheKey]
	if len(cacheRevisions) != 1 || !hasCacheRevision || len(evaluation.Provider.ReleaseKeys) != 1 || evaluation.Provider.ReleaseKeys[0] != plan.ReleaseMBID.String() {
		return fmt.Errorf("publish matching evaluation: manual provider scope differs from sealed lookup")
	}
	var captured []IncomingMatchMemberFence
	if json.Unmarshal(admission.Members, &captured) != nil || !sameManualMemberFences(captured, evaluation.Groups[0].Members) {
		return fmt.Errorf("publish matching evaluation: captured manual member scope changed")
	}
	return nil
}

func mustDecodeSHA256(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size {
		return nil
	}
	return decoded
}
