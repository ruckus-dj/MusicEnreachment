package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

type AutomaticFallbackMatchingAdmission struct {
	Parent                *Operation
	ParentArgs            river.JobArgs
	Provider              MatchingProviderRequest
	Source                AutomaticFallbackProviderSource
	GroupID               uuid.UUID
	ExpectedGroupRevision string
	Plan                  policy.TypedFallbackQueryPlan
	EventID               uuid.UUID
	EventRiverJobID       int64
	EventRiverAttempt     int
	EventDeliveryEpoch    int64
	RequestGeneration     int64
	ScheduledSearchID     uuid.UUID
}

// AutomaticFallbackProviderSource binds a fallback run to the saved provider
// configuration even when its initial plan has no provider child.
type AutomaticFallbackProviderSource struct {
	ID                    uuid.UUID
	ProviderID            uuid.UUID
	Endpoint              string
	ConfigurationIdentity string
}

// AdmitAutomaticFallbackMatchingRun stores the source-bound finite plan,
// current dispatcher wake, and optional first search in one transaction.
// An empty plan has no provider child and is settled by the current worker.
func (repository *SetupManagerRepository) AdmitAutomaticFallbackMatchingRun(ctx context.Context, client RiverInserter, admission AutomaticFallbackMatchingAdmission) (AutomaticArtistMatchingAdmissionResult, error) {
	if client == nil || admission.Parent == nil || admission.Parent.Kind != "matching_evaluation_v1" || admission.GroupID == uuid.Nil || admission.ExpectedGroupRevision == "" || admission.EventID == uuid.Nil || admission.EventRiverJobID < 1 || admission.EventRiverAttempt < 1 || admission.EventDeliveryEpoch < 1 || admission.RequestGeneration < 0 {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic fallback matching admission is incomplete")
	}
	planBytes, err := json.Marshal(admission.Plan)
	if err != nil {
		return AutomaticArtistMatchingAdmissionResult{}, err
	}
	planBytes, err = policy.CanonicalFallbackQueryPlan(planBytes)
	if err != nil {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic fallback matching plan is invalid: %w", err)
	}
	var plan policy.TypedFallbackQueryPlan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		return AutomaticArtistMatchingAdmissionResult{}, err
	}
	provider := admission.Provider.Operation
	if (len(plan.Stages) == 0) != (provider == nil) {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic fallback matching provider does not match plan")
	}
	if provider != nil {
		if err := validateFallbackProviderInput(plan.Stages[0], provider); err != nil {
			return AutomaticArtistMatchingAdmissionResult{}, err
		}
		if admission.Source.ID == uuid.Nil {
			if provider.ProviderSourceID == nil || provider.ProviderID == nil || provider.ProviderConfigurationIdentity == nil || provider.ProviderEndpoint == "" {
				return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic fallback matching provider source is incomplete")
			}
			admission.Source = AutomaticFallbackProviderSource{
				ID: *provider.ProviderSourceID, ProviderID: *provider.ProviderID,
				Endpoint: provider.ProviderEndpoint, ConfigurationIdentity: *provider.ProviderConfigurationIdentity,
			}
		}
	}
	if admission.Source.ID == uuid.Nil || admission.Source.ProviderID == uuid.Nil || admission.Source.Endpoint == "" || admission.Source.ConfigurationIdentity == "" {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic fallback matching source is incomplete")
	}
	if provider != nil && (admission.Source.ID != fallbackProviderUUID(provider) || admission.Source.ProviderID != fallbackProviderID(provider) || admission.Source.Endpoint != fallbackProviderEndpoint(provider) || admission.Source.ConfigurationIdentity != fallbackProviderConfiguration(provider)) {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic fallback matching provider differs from source")
	}
	var result AutomaticArtistMatchingAdmissionResult
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("automatic fallback matching admission: lock output gate: %w", err)
		}
		if err := lockMatchingGroupSourceEvidence(ctx, tx, admission.GroupID); err != nil {
			return err
		}
		if err := lockToolsMoveGateShared(ctx, tx); err != nil {
			return fmt.Errorf("automatic fallback matching admission: lock layout settings: %w", err)
		}
		pairThreshold, err := matchingLayoutTargetPairThreshold(ctx, tx)
		if err != nil {
			return fmt.Errorf("automatic fallback matching admission: read layout settings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return err
		}
		if err := validateAutomaticFallbackProviderSourceFence(ctx, tx, admission.Source); err != nil {
			return err
		}
		if provider != nil {
			if err := validateAutomaticArtistProviderFence(ctx, tx, provider); err != nil {
				return err
			}
		}
		var eventValid bool
		if err := tx.NewRaw(`SELECT state='dispatched' AND registered_job_id=? AND highest_delivery_attempt=? AND delivery_claimed AND delivery_epoch=? FROM incoming_matching_reconcile_event WHERE id=? FOR UPDATE`, admission.EventRiverJobID, admission.EventRiverAttempt, admission.EventDeliveryEpoch, admission.EventID).Scan(ctx, &eventValid); err != nil || !eventValid {
			return fmt.Errorf("automatic fallback matching reconciliation delivery fence is stale")
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?),hashtext(?))`, "automatic-artist-admission", admission.GroupID.String()); err != nil {
			return err
		}
		if err := lockMatchingLayoutTargetRoots(ctx, tx, admission.GroupID); err != nil {
			return err
		}
		var grouping struct {
			Revision     int64 `bun:"revision"`
			NeedsRefresh bool  `bun:"needs_refresh"`
		}
		if err := tx.NewRaw(`SELECT revision,needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &grouping); err != nil {
			return err
		}
		if grouping.NeedsRefresh {
			return ErrIncomingMatchingGroupingDirty
		}
		if admission.ScheduledSearchID != uuid.Nil && admission.RequestGeneration == 0 {
			return ErrIncomingMatchConflict
		}
		if admission.RequestGeneration > 0 {
			var requested int64
			err := tx.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=? FOR UPDATE`, admission.GroupID).Scan(ctx, &requested)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			if err != nil {
				return fmt.Errorf("automatic fallback matching admission: read request generation: %w", err)
			}
			if requested != admission.RequestGeneration {
				return deliverydiagnostic.GenerationChange(ctx, ErrIncomingMatchingAdmissionInputsChanged, admission.RequestGeneration, requested)
			}
		}
		var group struct {
			Revision string `bun:"revision"`
		}
		if err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=?`, admission.GroupID).Scan(ctx, &group); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			return fmt.Errorf("automatic fallback matching admission: read group revision: %w", err)
		}
		authorityRevision, err := requireAutomaticMatchingAuthority(ctx, tx, admission.GroupID)
		if err != nil {
			return err
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, admission.GroupID)
		if err != nil {
			return fmt.Errorf("automatic fallback matching admission: read target activity: %w", err)
		}
		if err := requireCurrentMatchingMembers(activity, false); err != nil {
			return fmt.Errorf("automatic fallback matching admission: %w", err)
		}
		// The admission fence binds the exact active-ready subset. The raw group
		// revision stays in the capture and matching_run_target for seals and
		// historical Local album/recheck evidence.
		if active := IncomingActiveRevision(group.Revision, activity.ReadyCount, domain.MediaMembers(activity.ActiveReady)); active != admission.ExpectedGroupRevision {
			return deliverydiagnostic.InputChange(ctx, ErrIncomingMatchingAdmissionInputsChanged, "active_group_revision", true, active != "", true)
		}
		capture, err := captureAutomaticArtistTarget(ctx, tx, admission.GroupID, group.Revision, authorityRevision, activity.ActiveReady, activity.ReadyCount)
		if err != nil {
			return err
		}
		layoutEvidence, readyCaptures, err := buildMatchingLayoutTargetEvidence(ctx, tx, true,
			capture, grouping.Revision, pairThreshold,
		)
		if err != nil {
			return fmt.Errorf("automatic fallback matching admission: freeze layout target: %w", err)
		}
		metadata := matchingAdmissionMembers(capture, readyCaptures)
		tagSets, err := MatchingCapturedTagSets(metadata)
		if err != nil {
			return fmt.Errorf("automatic fallback matching captured tags are invalid: %w", err)
		}
		expectedPlan, artistBearing := policy.PlanIdentifiedQueries(tagSets, metadata)
		expectedRaw, err := json.Marshal(expectedPlan)
		if err != nil {
			return err
		}
		expectedBytes, err := policy.CanonicalFallbackQueryPlan(expectedRaw)
		if err != nil {
			return fmt.Errorf("automatic fallback matching captured plan is invalid: %w", err)
		}
		if artistBearing || !bytes.Equal(planBytes, expectedBytes) {
			return fmt.Errorf("automatic fallback matching plan differs from captured metadata: %w",
				deliverydiagnostic.InputChange(ctx, ErrIncomingMatchingAdmissionInputsChanged, "fallback_plan", len(planBytes) != 0, len(expectedBytes) != 0, !bytes.Equal(planBytes, expectedBytes)))
		}
		metadataDigest, err := matchingMetadataCaptureDigest(metadata)
		if err != nil {
			return err
		}
		captureBytes, err := json.Marshal(capture)
		if err != nil {
			return err
		}
		captureBytes, targetHash, err := automaticArtistTargetCaptureDigest(captureBytes)
		if err != nil {
			return err
		}
		targetDigest := hex.EncodeToString(targetHash[:])
		layoutTarget, err := json.Marshal(layoutEvidence)
		if err != nil {
			return fmt.Errorf("automatic fallback matching admission: encode layout target: %w", err)
		}
		canonicalLayoutTarget, err := canonicalMatchingJSON(layoutTarget)
		if err != nil {
			return fmt.Errorf("automatic fallback matching admission: canonicalize layout target: %w", err)
		}
		layoutDigest := sha256.Sum256(canonicalLayoutTarget)
		layoutTargetSHA256 := hex.EncodeToString(layoutDigest[:])
		canonicalMode := ""
		if len(plan.Stages) > 0 {
			canonicalMode = MatchingCanonicalFallbackMode
		}
		semantic, err := json.Marshal(struct {
			Version           int             `json:"version"`
			Target            string          `json:"target_capture_digest"`
			Metadata          string          `json:"metadata_capture_digest"`
			LayoutTarget      string          `json:"layout_target_sha256"`
			Plan              json.RawMessage `json:"fallback_query_plan"`
			Source            uuid.UUID       `json:"provider_source_id"`
			Provider          uuid.UUID       `json:"provider_id"`
			Endpoint          string          `json:"provider_endpoint"`
			Configuration     string          `json:"provider_configuration_identity"`
			RequestGeneration int64           `json:"request_generation,omitempty"`
			CanonicalMode     string          `json:"canonical_mode,omitempty"`
			RuntimeRoute      string          `json:"runtime_route,omitempty"`
			ScheduledSearchID uuid.UUID       `json:"scheduled_search_id,omitzero"`
		}{3, targetDigest, metadataDigest, layoutTargetSHA256, planBytes, admission.Source.ID, admission.Source.ProviderID, admission.Source.Endpoint, admission.Source.ConfigurationIdentity, admission.RequestGeneration, canonicalMode, MatchingAcquisitionCurrentFallbackWait, admission.ScheduledSearchID})
		if err != nil {
			return err
		}
		fingerprint := sha256.Sum256(semantic)
		var prior struct {
			RunID       uuid.UUID `bun:"original_run_id"`
			OperationID uuid.UUID `bun:"original_operation_id"`
		}
		err = tx.NewRaw(`SELECT original_run_id,original_operation_id FROM incoming_matching_automatic_admission WHERE fingerprint=?`, fingerprint[:]).Scan(ctx, &prior)
		if err == nil {
			result = AutomaticArtistMatchingAdmissionResult{AlreadyAdmitted: true, OriginalRunID: prior.RunID, OriginalOperationID: prior.OperationID}
			if op, getErr := repository.GetOperationForUpdate(ctx, tx, prior.OperationID); getErr == nil {
				result.Operation = op
			} else if !errors.Is(getErr, sql.ErrNoRows) {
				return getErr
			}
			return recordScanPipelineMatchingAdmission(ctx, tx, admission.GroupID, admission.RequestGeneration, prior.RunID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if admission.Parent.ID == uuid.Nil {
			admission.Parent.ID = uuid.New()
		}
		if provider != nil && provider.ID == uuid.Nil {
			provider.ID = uuid.New()
		}
		planDocument, err := json.Marshal(struct {
			SchemaVersion      int                            `json:"schema_version"`
			Intent             string                         `json:"intent"`
			Mode               string                         `json:"mode"`
			Target             string                         `json:"target_capture_digest"`
			Metadata           string                         `json:"metadata_capture_digest"`
			LayoutTargetSHA256 string                         `json:"layout_target_sha256,omitempty"`
			Fallback           json.RawMessage                `json:"fallback_query_plan"`
			ProviderSource     MatchingFallbackProviderSource `json:"fallback_provider_source"`
		}{5, "automatic_fallback_acquisition", "automatic", targetDigest, metadataDigest, layoutTargetSHA256, planBytes, MatchingFallbackProviderSource{
			ID: admission.Source.ID, ProviderID: admission.Source.ProviderID, Endpoint: admission.Source.Endpoint,
			ConfigurationIdentity: admission.Source.ConfigurationIdentity,
		}})
		if err != nil {
			return err
		}
		planDocument, err = canonicalMatchingJSON(planDocument)
		if err != nil {
			return err
		}
		parentSnapshot, err := json.Marshal(struct {
			SchemaVersion int             `json:"schema_version"`
			Plan          json.RawMessage `json:"plan"`
		}{1, planDocument})
		if err != nil {
			return err
		}
		admission.Parent.InputSnapshot, err = canonicalMatchingJSON(parentSnapshot)
		if err != nil {
			return err
		}
		planHash := sha256.Sum256(planDocument)
		sourceID := admission.Source.ID
		configuration := admission.Source.ConfigurationIdentity
		var opts *river.InsertOpts
		parentOpts := currentFallbackWakeOpts()
		if admission.ScheduledSearchID != uuid.Nil {
			if err := claimScheduledMusicBrainzTx(ctx, tx, admission.GroupID, admission.RequestGeneration,
				admission.ScheduledSearchID, admission.Parent.ID, sourceID, configuration); err != nil {
				return err
			}
			opts = &river.InsertOpts{Priority: 4}
			parentOpts.Priority = opts.Priority
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, admission.Parent, client, admission.ParentArgs, parentOpts); err != nil {
			return err
		}
		if provider != nil {
			if err := repository.createOperationAndEnqueueTx(ctx, tx, provider, client, admission.Provider.Args, opts); err != nil {
				return err
			}
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state,fence_version) VALUES (?,?,?,?,?::jsonb,?,?,?,?,'queued',2)`, admission.Parent.ID, admission.Parent.ID, "automatic-fallback:"+hex.EncodeToString(fingerprint[:]), planHash[:], string(planDocument), grouping.Revision, grouping.Revision, sourceID, configuration).Exec(ctx); err != nil {
			return err
		}
		if admission.Parent.RiverJobID == nil || *admission.Parent.RiverJobID < 1 {
			return fmt.Errorf("automatic fallback matching parent delivery identity is missing")
		}
		if _, err := tx.NewRaw(`UPDATE matching_run SET current_river_job_id=? WHERE id=?`, *admission.Parent.RiverJobID, admission.Parent.ID).Exec(ctx); err != nil {
			return fmt.Errorf("register initial current fallback delivery: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,?)`, admission.Parent.ID, *admission.Parent.RiverJobID, admission.Parent.Attempt).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO incoming_matching_generation(group_id,high_water) VALUES (?,0) ON CONFLICT (group_id) DO NOTHING`, admission.GroupID).Exec(ctx); err != nil {
			return err
		}
		var generation int64
		if err := artistSearchWriteReturning(tx, artistSearchGenerationMutation,
			`UPDATE incoming_matching_generation SET high_water=high_water+1,current_run_id=?,updated_at=now() WHERE group_id=?`,
			"high_water", "high_water", admission.Parent.ID, admission.GroupID).Scan(ctx, &generation); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation,authority_revision,target_capture,target_capture_digest,reconciliation_generation) VALUES (?,?,?,?,?,?::jsonb,?,NULLIF(?,0))`, admission.Parent.ID, admission.GroupID, group.Revision, generation, authorityRevision, string(captureBytes), targetHash[:], admission.RequestGeneration).Exec(ctx); err != nil {
			return err
		}
		providerInputs := []MatchingAcquisitionProviderRequest{}
		if provider != nil {
			if provider.ProviderCacheKey == nil {
				return fmt.Errorf("automatic fallback matching provider cache key is missing")
			}
			if _, err := tx.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, admission.Parent.ID, provider.ID, *provider.ProviderCacheKey).Exec(ctx); err != nil {
				return err
			}
			if err := registerFallbackRequest(ctx, tx, admission.Parent.ID, 0, "search", sourceID, configuration, provider); err != nil {
				return err
			}
			providerInputs = append(providerInputs, MatchingAcquisitionProviderRequest{OperationID: provider.ID, Kind: provider.Kind, CacheKey: *provider.ProviderCacheKey, Input: append(json.RawMessage(nil), provider.InputSnapshot...)})
		}
		intent := MatchingAcquisitionIntent{SchemaVersion: 3, FenceVersion: 2, GroupingEpoch: grouping.Revision, PlanDigest: hex.EncodeToString(planHash[:]), CaptureDigest: metadataDigest, CapturedMembers: metadata, TargetCaptureDigest: targetDigest, LayoutTarget: canonicalLayoutTarget, FallbackQueryPlan: planBytes,
			FallbackProviderSource: &MatchingFallbackProviderSource{ID: admission.Source.ID, ProviderID: admission.Source.ProviderID, Endpoint: admission.Source.Endpoint, ConfigurationIdentity: admission.Source.ConfigurationIdentity},
			Targets:                []MatchingTarget{{GroupID: admission.GroupID, Revision: group.Revision}}, InitialProviderInputs: providerInputs}
		intentBytes, err := canonicalMatchingAcquisitionIntentBytes(intent)
		if err != nil {
			return err
		}
		intentHash := sha256.Sum256(intentBytes)
		phase := MatchingAcquisitionCurrentFallbackWait
		selection := currentFallbackSelection{}
		if len(plan.Stages) != 0 {
			index := 0
			selection.StageIndex = &index
		}
		phaseInput, err := json.Marshal(selection)
		if err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase) VALUES (?,3,?::jsonb,?,?)`, admission.Parent.ID, string(intentBytes), intentHash[:], phase).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance) VALUES (?,0,?,?::jsonb,'{}','[]')`, admission.Parent.ID, phase, string(phaseInput)).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO incoming_matching_automatic_admission(fingerprint,original_run_id,original_operation_id) VALUES (?,?,?)`, fingerprint[:], admission.Parent.ID, admission.Parent.ID).Exec(ctx); err != nil {
			return err
		}
		result = AutomaticArtistMatchingAdmissionResult{OriginalRunID: admission.Parent.ID, OriginalOperationID: admission.Parent.ID, Operation: admission.Parent}
		return recordScanPipelineMatchingAdmission(ctx, tx, admission.GroupID, admission.RequestGeneration, admission.Parent.ID)
	})
	return result, err
}

func validateAutomaticFallbackProviderSourceFence(ctx context.Context, tx bun.Tx, source AutomaticFallbackProviderSource) error {
	var config string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &config); err != nil || config != source.ConfigurationIdentity {
		return fmt.Errorf("automatic fallback matching provider configuration changed")
	}
	var current struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		Endpoint   string    `bun:"endpoint"`
		Identity   string    `bun:"configuration_identity"`
	}
	if err := tx.NewRaw(`SELECT provider_id,endpoint,configuration_identity FROM provider_source WHERE id=?`, source.ID).Scan(ctx, &current); err != nil || current.ProviderID != source.ProviderID || current.Endpoint != source.Endpoint || current.Identity != config {
		return fmt.Errorf("automatic fallback matching provider source changed")
	}
	return nil
}

func validateFallbackProviderInput(stage policy.TypedFallbackQueryStage, operation *Operation) error {
	canonical, err := canonicalMatchingJSON(operation.InputSnapshot)
	if err != nil || operation.ProviderCacheKey == nil ||
		!fallbackProviderInputMatches(stage, operation.Kind, *operation.ProviderCacheKey, canonical) {
		return fmt.Errorf("automatic fallback matching prepared request differs from its first stage")
	}
	operation.InputSnapshot = canonical
	return nil
}

func fallbackProviderUUID(operation *Operation) uuid.UUID {
	if operation != nil && operation.ProviderSourceID != nil {
		return *operation.ProviderSourceID
	}
	return uuid.Nil
}
func fallbackProviderID(operation *Operation) uuid.UUID {
	if operation != nil && operation.ProviderID != nil {
		return *operation.ProviderID
	}
	return uuid.Nil
}
func fallbackProviderEndpoint(operation *Operation) string {
	if operation != nil {
		return operation.ProviderEndpoint
	}
	return ""
}
func fallbackProviderConfiguration(operation *Operation) string {
	if operation != nil && operation.ProviderConfigurationIdentity != nil {
		return *operation.ProviderConfigurationIdentity
	}
	return ""
}
