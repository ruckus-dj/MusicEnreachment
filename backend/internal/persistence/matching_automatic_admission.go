package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

// AutomaticArtistMatchingAdmission contains already-prepared provider work. The
// persistence boundary performs no filesystem, metadata, or provider I/O.
type AutomaticArtistMatchingAdmission struct {
	Parent                 *Operation
	ParentArgs             river.JobArgs
	Provider               MatchingProviderRequest
	GroupID                uuid.UUID
	ExpectedGroupRevision  string
	GroupingEpoch          int64 // informational only; not semantic identity
	ArtistQueryPlanVersion int
	QueryDescriptor        json.RawMessage
	EventID                uuid.UUID
	EventRiverJobID        int64
	EventRiverAttempt      int
	EventDeliveryEpoch     int64
	// RequestGeneration binds current-state admissions to the coalesced request
	// they durably satisfy. Zero retains the legacy event-driven admission path.
	RequestGeneration int64
	ScheduledSearchID uuid.UUID
}

// AutomaticArtistMatchingAdmissionResult keeps the permanent receipt identity
// separate from its operation row, which may be removed by normal cleanup.
type AutomaticArtistMatchingAdmissionResult struct {
	AlreadyAdmitted     bool
	OriginalRunID       uuid.UUID
	OriginalOperationID uuid.UUID
	Operation           *Operation
}

type automaticArtistTargetCapture struct {
	SchemaVersion int       `json:"schema_version"`
	GroupID       uuid.UUID `json:"group_id"`
	GroupRevision string    `json:"group_revision"`
	// ActiveGroupRevision is the frozen active-ready revision. It is present only
	// when the capture retains the exact active-ready subset; raw full captures
	// leave it empty so historical evidence keeps its original shape.
	ActiveGroupRevision string                        `json:"active_group_revision,omitempty"`
	AuthorityRevision   int64                         `json:"authority_revision"`
	Members             []automaticArtistTargetMember `json:"members"`
}

type automaticArtistTargetMember struct {
	VariantID      domain.MediaVariantID            `json:"variant_id"`
	Ready          bool                             `json:"ready"`
	Locations      []IncomingGroupingMemberLocation `json:"locations"`
	Captures       []IncomingGroupingCapture        `json:"captures"`
	AnalysisInputs []automaticArtistAnalysisInput   `json:"analysis_inputs"`
}

// automaticArtistAnalysisInput records the selected durable intent and result
// for each analysis step of a captured work. Analysis steps use a composite
// (work_id, step) key, so that pair is the record identity.
type automaticArtistAnalysisInput struct {
	AnalysisRecordID string          `json:"analysis_record_id"`
	WorkID           uuid.UUID       `json:"work_id"`
	Step             string          `json:"step"`
	State            string          `json:"state"`
	InputSnapshot    json.RawMessage `json:"input_snapshot"`
	InputDigest      *string         `json:"input_digest"`
	ResultReference  *string         `json:"result_reference"`
}

// AdmitAutomaticArtistMatchingRun fences and captures one current group and
// atomically records its permanent semantic admission receipt and durable work.
// The event delivery fence is mandatory; the immutable run carries the
// versioned target fence consumed by delivery persistence.
func (repository *SetupManagerRepository) AdmitAutomaticArtistMatchingRun(ctx context.Context, client RiverInserter, admission AutomaticArtistMatchingAdmission) (AutomaticArtistMatchingAdmissionResult, error) {
	if client == nil || admission.Parent == nil || admission.GroupID == uuid.Nil || admission.ExpectedGroupRevision == "" ||
		admission.EventID == uuid.Nil || admission.EventRiverJobID < 1 || admission.EventRiverAttempt < 1 || admission.EventDeliveryEpoch < 1 ||
		admission.RequestGeneration < 0 ||
		admission.Provider.Operation == nil || admission.Provider.Operation.Kind != "provider_artist_search" ||
		admission.Provider.Operation.ProviderCacheKey == nil || admission.ArtistQueryPlanVersion < 1 ||
		len(admission.QueryDescriptor) == 0 {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic artist matching admission is incomplete")
	}
	if admission.Parent.Kind != "matching_evaluation_v1" {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic artist matching parent operation kind is invalid")
	}
	descriptor, err := canonicalMatchingJSON(admission.QueryDescriptor)
	if err != nil {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic artist matching query descriptor is invalid: %w", err)
	}
	preparedInput, err := canonicalMatchingJSON(admission.Provider.Operation.InputSnapshot)
	if err != nil || !equalDigest(preparedInput, descriptor) {
		return AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("automatic artist matching query descriptor differs from the prepared provider request")
	}
	var result AutomaticArtistMatchingAdmissionResult
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("automatic artist matching admission: lock output gate: %w", err)
		}
		if err := lockMatchingGroupSourceEvidence(ctx, tx, admission.GroupID); err != nil {
			return fmt.Errorf("automatic artist matching admission: lock source mutation gate: %w", err)
		}
		if err := lockToolsMoveGateShared(ctx, tx); err != nil {
			return fmt.Errorf("automatic artist matching admission: lock layout settings: %w", err)
		}
		pairThreshold, err := matchingLayoutTargetPairThreshold(ctx, tx)
		if err != nil {
			return fmt.Errorf("automatic artist matching admission: read layout settings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return err
		}
		if err := validateAutomaticArtistProviderFence(ctx, tx, admission.Provider.Operation); err != nil {
			return err
		}
		if err := validateAutomaticArtistEventFence(ctx, tx, admission); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+admission.GroupID.String()).Exec(ctx); err != nil {
			return fmt.Errorf("automatic artist matching admission: lock evaluation revision: %w", err)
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
				return fmt.Errorf("automatic artist matching admission: read request generation: %w", err)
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
			return fmt.Errorf("automatic artist matching admission: read group revision: %w", err)
		}
		authorityRevision, err := requireAutomaticMatchingAuthority(ctx, tx, admission.GroupID)
		if err != nil {
			return err
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, admission.GroupID)
		if err != nil {
			return fmt.Errorf("automatic artist matching admission: read target activity: %w", err)
		}
		if err := requireCurrentMatchingMembers(activity, false); err != nil {
			return fmt.Errorf("automatic artist matching admission: %w", err)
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
			return fmt.Errorf("automatic artist matching admission: freeze layout target: %w", err)
		}
		metadataCapture := matchingAdmissionMembers(capture, readyCaptures)
		tagSets, err := MatchingCapturedTagSets(metadataCapture)
		if err != nil {
			return fmt.Errorf("automatic artist matching admission: project captured tags: %w", err)
		}
		var request struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(descriptor, &request); err != nil {
			return fmt.Errorf("automatic artist matching admission: decode artist query: %w", err)
		}
		_, artist := policy.PlanIdentifiedQueries(tagSets, metadataCapture)
		if expected := policy.PlanArtistQuery(tagSets); !artist || expected == "" || expected != request.Query {
			return fmt.Errorf("automatic artist matching query differs from captured metadata: %w",
				deliverydiagnostic.InputChange(ctx, ErrIncomingMatchingAdmissionInputsChanged, "artist_query", request.Query != "", expected != "", request.Query != expected))
		}
		metadataDigest, err := matchingMetadataCaptureDigest(metadataCapture)
		if err != nil {
			return err
		}
		var expectedEvaluationRevision *string
		var evaluationRevision string
		evaluationErr := tx.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, admission.GroupID).Scan(ctx, &evaluationRevision)
		if evaluationErr == nil {
			expectedEvaluationRevision = &evaluationRevision
		} else if !errors.Is(evaluationErr, sql.ErrNoRows) {
			return fmt.Errorf("read evaluation revision at automatic artist admission: %w", evaluationErr)
		}
		captureBytes, err := json.Marshal(capture)
		if err != nil {
			return err
		}
		captureBytes, captureDigest, err := automaticArtistTargetCaptureDigest(captureBytes)
		if err != nil {
			return err
		}
		targetDigest := hex.EncodeToString(captureDigest[:])
		layoutTarget, err := json.Marshal(layoutEvidence)
		if err != nil {
			return fmt.Errorf("automatic artist matching admission: encode layout target: %w", err)
		}
		canonicalLayoutTarget, err := canonicalMatchingJSON(layoutTarget)
		if err != nil {
			return fmt.Errorf("automatic artist matching admission: canonicalize layout target: %w", err)
		}
		layoutDigest := sha256.Sum256(canonicalLayoutTarget)
		layoutTargetSHA256 := hex.EncodeToString(layoutDigest[:])
		// Version 3 separates canonical artist runs from retained unmarked
		// admissions while preserving idempotency within the current version.
		semantic := struct {
			Version           int                           `json:"version"`
			Capture           json.RawMessage               `json:"target_capture"`
			CaptureDigest     string                        `json:"target_capture_digest"`
			PairThreshold     string                        `json:"pair_threshold"`
			Corrections       []matchingLayoutTargetCapture `json:"tag_encoding"`
			QueryVersion      int                           `json:"artist_query_plan_version"`
			Query             json.RawMessage               `json:"query_descriptor"`
			SourceID          uuid.UUID                     `json:"provider_source_id"`
			ProviderID        uuid.UUID                     `json:"provider_id"`
			Endpoint          string                        `json:"provider_endpoint"`
			Configuration     string                        `json:"provider_configuration_identity"`
			RequestGeneration int64                         `json:"request_generation,omitempty"`
			ScheduledSearchID uuid.UUID                     `json:"scheduled_search_id,omitzero"`
		}{3, captureBytes, targetDigest, layoutEvidence.PairThreshold, layoutEvidence.Captures,
			admission.ArtistQueryPlanVersion, descriptor,
			*admission.Provider.Operation.ProviderSourceID, *admission.Provider.Operation.ProviderID, admission.Provider.Operation.ProviderEndpoint,
			*admission.Provider.Operation.ProviderConfigurationIdentity, admission.RequestGeneration, admission.ScheduledSearchID}
		semanticBytes, err := json.Marshal(semantic)
		if err != nil {
			return err
		}
		fingerprint := sha256.Sum256(semanticBytes)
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

		// IDs are allocated only after the authoritative semantic receipt lookup.
		if admission.Parent.ID == uuid.Nil {
			admission.Parent.ID = uuid.New()
		}
		if admission.Provider.Operation.ID == uuid.Nil {
			admission.Provider.Operation.ID = uuid.New()
		}
		plan := struct {
			SchemaVersion          int             `json:"schema_version"`
			Intent                 string          `json:"intent"`
			Mode                   string          `json:"mode"`
			TargetCaptureDigest    string          `json:"target_capture_digest"`
			LayoutTargetSHA256     string          `json:"layout_target_sha256,omitempty"`
			ArtistQueryPlanVersion int             `json:"artist_query_plan_version"`
			QueryDescriptor        json.RawMessage `json:"query_descriptor"`
		}{4, "automatic_artist_acquisition", "automatic", targetDigest, layoutTargetSHA256, admission.ArtistQueryPlanVersion, descriptor}
		planBytes, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		planBytes, err = canonicalMatchingJSON(planBytes)
		if err != nil {
			return fmt.Errorf("canonicalize automatic artist matching plan: %w", err)
		}
		parentSnapshot, err := json.Marshal(struct {
			SchemaVersion int             `json:"schema_version"`
			Plan          json.RawMessage `json:"plan"`
		}{1, planBytes})
		if err != nil {
			return err
		}
		admission.Parent.InputSnapshot, err = canonicalMatchingJSON(parentSnapshot)
		if err != nil {
			return fmt.Errorf("canonicalize automatic artist matching parent snapshot: %w", err)
		}
		planDigest := sha256.Sum256(planBytes)
		provider := admission.Provider.Operation
		var opts *river.InsertOpts
		if admission.ScheduledSearchID != uuid.Nil {
			if err := claimScheduledMusicBrainzTx(ctx, tx, admission.GroupID, admission.RequestGeneration,
				admission.ScheduledSearchID, admission.Parent.ID, *provider.ProviderSourceID, *provider.ProviderConfigurationIdentity); err != nil {
				return err
			}
			opts = &river.InsertOpts{Priority: 4}
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, admission.Parent, client, admission.ParentArgs, opts); err != nil {
			return err
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, provider, client, admission.Provider.Args, opts); err != nil {
			return err
		}
		// Scope survives job replacement and retirement of the parent/dependency.
		if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET mandatory_artist_search=true WHERE id=?`), provider.ID).Exec(ctx); err != nil {
			return fmt.Errorf("mark mandatory initial artist search: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state,fence_version) VALUES (?,?,?,?,?::jsonb,?,?,?,? ,'queued',2)`, admission.Parent.ID, admission.Parent.ID, "automatic-artist:"+hex.EncodeToString(fingerprint[:]), planDigest[:], string(planBytes), grouping.Revision, grouping.Revision, *provider.ProviderSourceID, *provider.ProviderConfigurationIdentity).Exec(ctx); err != nil {
			return err
		}
		if admission.Parent.RiverJobID == nil || *admission.Parent.RiverJobID < 1 {
			return fmt.Errorf("automatic artist matching parent delivery identity is missing")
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
		if _, err := tx.NewRaw(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation,authority_revision,target_capture,target_capture_digest,reconciliation_generation) VALUES (?,?,?,?,?,?::jsonb,?,NULLIF(?,0))`, admission.Parent.ID, admission.GroupID, group.Revision, generation, authorityRevision, string(captureBytes), captureDigest[:], admission.RequestGeneration).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, admission.Parent.ID, provider.ID, *provider.ProviderCacheKey).Exec(ctx); err != nil {
			return err
		}
		intent := MatchingAcquisitionIntent{
			SchemaVersion: matchingAutomaticAcquisitionIntentVersion, FenceVersion: 2,
			GroupingEpoch: grouping.Revision, PlanDigest: hex.EncodeToString(planDigest[:]),
			CaptureDigest: metadataDigest, CapturedMembers: metadataCapture,
			TargetCaptureDigest:        targetDigest,
			LayoutTarget:               canonicalLayoutTarget,
			EvaluationRevisionCaptured: true, ExpectedEvaluationRevision: expectedEvaluationRevision,
			QueryDescriptor: descriptor, ArtistQueryPlanVersion: admission.ArtistQueryPlanVersion,
			Targets: []MatchingTarget{{GroupID: admission.GroupID, Revision: group.Revision}},
			InitialProviderInputs: []MatchingAcquisitionProviderRequest{{
				OperationID: provider.ID, Kind: provider.Kind, CacheKey: *provider.ProviderCacheKey,
				Input: append(json.RawMessage(nil), provider.InputSnapshot...),
			}},
		}
		intentBytes, err := canonicalMatchingAcquisitionIntentBytes(intent)
		if err != nil {
			return err
		}
		intentDigest := sha256.Sum256(intentBytes)
		if _, err := tx.NewRaw(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase) VALUES (?,2,?::jsonb,?,'admitted')`, admission.Parent.ID, string(intentBytes), intentDigest[:]).Exec(ctx); err != nil {
			return err
		}
		if err := createArtistSearchRevision(ctx, tx, admission.Parent.ID); err != nil {
			return err
		}
		if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance) VALUES (?,0,'admitted','{}'::jsonb,'{"state":"admitted","canonical_mode":"canonical_artist_v1"}'::jsonb,'[]'::jsonb)`, admission.Parent.ID).Exec(ctx); err != nil {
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

func validateAutomaticArtistProviderFence(ctx context.Context, tx bun.Tx, operation *Operation) error {
	if operation.ProviderSourceID == nil || operation.ProviderID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderEndpoint == "" {
		return fmt.Errorf("automatic artist matching provider fence is incomplete")
	}
	var config string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &config); err != nil || config != *operation.ProviderConfigurationIdentity {
		return fmt.Errorf("automatic artist matching provider configuration changed")
	}
	var source struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		Endpoint   string    `bun:"endpoint"`
		Identity   string    `bun:"configuration_identity"`
	}
	if err := tx.NewRaw(`SELECT provider_id,endpoint,configuration_identity FROM provider_source WHERE id=?`, *operation.ProviderSourceID).Scan(ctx, &source); err != nil || source.ProviderID != *operation.ProviderID || source.Endpoint != operation.ProviderEndpoint || source.Identity != config {
		return fmt.Errorf("automatic artist matching provider source changed")
	}
	return nil
}

func validateAutomaticArtistEventFence(ctx context.Context, tx bun.Tx, admission AutomaticArtistMatchingAdmission) error {
	var valid bool
	err := tx.NewRaw(`SELECT state='dispatched' AND registered_job_id=? AND highest_delivery_attempt=? AND delivery_claimed AND delivery_epoch=? FROM incoming_matching_reconcile_event WHERE id=? FOR UPDATE`, admission.EventRiverJobID, admission.EventRiverAttempt, admission.EventDeliveryEpoch, admission.EventID).Scan(ctx, &valid)
	if err != nil || !valid {
		return fmt.Errorf("automatic artist matching reconciliation delivery fence is stale")
	}
	return nil
}

// captureAutomaticArtistTarget captures persisted target membership. A nil
// activeMembers keeps the raw full membership used by historical layout
// evidence. A non-nil set captures exactly those active-ready members, verifies
// their exact identity, and freezes the computed active revision. The raw
// revision stays in GroupRevision for seals and historical recheck evidence.
func captureAutomaticArtistTarget(ctx context.Context, tx bun.Tx, groupID uuid.UUID, revision string, authorityRevision int64, activeMembers []domain.MediaVariantID, readyCount int) (automaticArtistTargetCapture, error) {
	return readAutomaticArtistTarget(ctx, tx, groupID, revision, authorityRevision, activeMembers, readyCount, true)
}

func readAutomaticArtistTarget(ctx context.Context, tx bun.Tx, groupID uuid.UUID, revision string, authorityRevision int64, activeMembers []domain.MediaVariantID, readyCount int, locking bool) (automaticArtistTargetCapture, error) {
	capture := automaticArtistTargetCapture{SchemaVersion: 2, GroupID: groupID, GroupRevision: revision, AuthorityRevision: authorityRevision, Members: make([]automaticArtistTargetMember, 0)}
	var expectedMembers map[domain.MediaVariantID]bool
	if activeMembers != nil {
		expectedMembers = make(map[domain.MediaVariantID]bool, len(activeMembers))
		for _, member := range activeMembers {
			if expectedMembers[member] {
				return capture, fmt.Errorf("automatic artist matching target membership is invalid: %w", ErrIncomingMatchConflict)
			}
			expectedMembers[member] = true
		}
		capture.ActiveGroupRevision = IncomingActiveRevision(revision, readyCount, domain.MediaMembers(activeMembers))
	}
	var members []struct {
		ID    domain.IncomingMemberID `bun:"variant_id"`
		Ready bool                    `bun:"ready"`
	}
	memberQuery := `SELECT variant_id,ready FROM incoming_group_member WHERE group_id=?`
	memberArgs := []any{groupID}
	if activeMembers != nil {
		memberQuery += ` AND variant_id IN (?)`
		memberArgs = append(memberArgs, bun.List(activeMembers))
	}
	memberQuery += ` ORDER BY variant_id`
	if locking {
		memberQuery += ` FOR SHARE`
	}
	if err := tx.NewRaw(memberQuery, memberArgs...).Scan(ctx, &members); err != nil {
		return capture, err
	}
	if expectedMembers != nil {
		if len(members) != len(expectedMembers) {
			return capture, fmt.Errorf("automatic artist matching target membership changed: %w", ErrIncomingMatchConflict)
		}
		for _, member := range members {
			id, confirmed := member.ID.MediaID()
			if !confirmed || !expectedMembers[id] || !member.Ready {
				return capture, fmt.Errorf("automatic artist matching target membership changed: %w", ErrIncomingMatchConflict)
			}
		}
	}
	var locations []IncomingGroupingMemberLocation
	locationQuery := `SELECT variant_id, source_root_id AS root_id, work_id, location_id, configured_path, inventory_path, relative_path, size_bytes, mtime
		FROM incoming_group_location_execution WHERE group_id=?`
	locationArgs := []any{groupID}
	if activeMembers != nil {
		locationQuery += ` AND variant_id IN (?)`
		locationArgs = append(locationArgs, bun.List(activeMembers))
	}
	locationQuery += ` ORDER BY variant_id, source_root_id, relative_path`
	if err := tx.NewRaw(locationQuery, locationArgs...).Scan(ctx, &locations); err != nil {
		return capture, fmt.Errorf("load automatic artist target locations: %w", err)
	}
	locationIDs := make([]uuid.UUID, 0, len(locations))
	for i := range locations {
		locations[i].Mtime = fileversion.NormalizeMTime(locations[i].Mtime)
		locationIDs = append(locationIDs, locations[i].LocationID)
	}
	if len(locationIDs) == 0 {
		return capture, fmt.Errorf("automatic artist matching target capture has no persisted location")
	}
	captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locationIDs)
	if err != nil {
		return capture, err
	}
	analysisInputs, err := loadAutomaticArtistAnalysisInputs(ctx, tx, captures)
	if err != nil {
		return capture, err
	}
	for _, member := range members {
		id, confirmed := member.ID.MediaID()
		if !confirmed {
			return capture, ErrIncomingMatchConflict
		}
		entry := automaticArtistTargetMember{VariantID: id, Ready: member.Ready, Locations: make([]IncomingGroupingMemberLocation, 0), Captures: make([]IncomingGroupingCapture, 0), AnalysisInputs: make([]automaticArtistAnalysisInput, 0)}
		for _, location := range locations {
			if location.VariantID == member.ID {
				entry.Locations = append(entry.Locations, location)
			}
		}
		for _, source := range captures {
			if source.VariantID.Equal(&id) {
				entry.Captures = append(entry.Captures, source)
				entry.AnalysisInputs = append(entry.AnalysisInputs, analysisInputs[source.WorkID]...)
			}
		}
		if len(entry.Locations) == 0 {
			return capture, fmt.Errorf("automatic artist matching target capture has no persisted location")
		}
		capture.Members = append(capture.Members, entry)
	}
	sort.Slice(capture.Members, func(i, j int) bool {
		return capture.Members[i].VariantID.String() < capture.Members[j].VariantID.String()
	})
	return capture, nil
}

func loadAutomaticArtistAnalysisInputs(ctx context.Context, tx bun.Tx, captures []IncomingGroupingCapture) (map[uuid.UUID][]automaticArtistAnalysisInput, error) {
	workSet := make(map[uuid.UUID]struct{})
	for _, capture := range captures {
		if capture.WorkID != uuid.Nil {
			workSet[capture.WorkID] = struct{}{}
		}
	}
	workIDs := make([]uuid.UUID, 0, len(workSet))
	for workID := range workSet {
		workIDs = append(workIDs, workID)
	}
	sort.Slice(workIDs, func(i, j int) bool { return workIDs[i].String() < workIDs[j].String() })
	inputs := make(map[uuid.UUID][]automaticArtistAnalysisInput, len(workIDs))
	if len(workIDs) == 0 {
		return inputs, nil
	}
	var rows []automaticArtistAnalysisStep
	if err := tx.NewRaw(`SELECT work_id,step,state,input_snapshot,success_sha_variant_id,success_probe_result_id,success_fingerprint_result_id,success_metadata_result_id
		FROM source_analysis_step WHERE work_id IN (?) ORDER BY work_id,step`, bun.List(workIDs)).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("capture automatic artist analysis inputs: %w", err)
	}
	byKey := make(map[string]automaticArtistAnalysisStep, len(rows))
	for _, row := range rows {
		byKey[row.WorkID.String()+":"+row.Step] = row
	}
	steps := []string{"fingerprint", "metadata", "probe", "sha256"}
	for _, workID := range workIDs {
		for _, step := range steps {
			row, found := byKey[workID.String()+":"+step]
			input := automaticArtistAnalysisInput{
				AnalysisRecordID: workID.String() + ":" + step,
				WorkID:           workID,
				Step:             step,
				State:            "missing",
				InputSnapshot:    json.RawMessage("null"),
			}
			if found {
				input.State = row.State
				input.ResultReference = row.resultReference()
				if len(row.InputSnapshot) != 0 {
					canonical, err := canonicalMatchingJSON(row.InputSnapshot)
					if err != nil {
						return nil, fmt.Errorf("canonicalize automatic artist %s analysis input for work %s: %w", step, workID, err)
					}
					input.InputSnapshot = canonical
					digest := sha256.Sum256(canonical)
					digestText := hex.EncodeToString(digest[:])
					input.InputDigest = &digestText
				}
			}
			inputs[workID] = append(inputs[workID], input)
		}
	}
	return inputs, nil
}

func automaticArtistTargetCaptureDigest(raw json.RawMessage) (json.RawMessage, [32]byte, error) {
	canonical, err := canonicalMatchingJSON(raw)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("canonicalize automatic artist target capture: %w", err)
	}
	return canonical, sha256.Sum256(canonical), nil
}

type automaticArtistAnalysisStep struct {
	WorkID                  uuid.UUID              `bun:"work_id"`
	Step                    string                 `bun:"step"`
	State                   string                 `bun:"state"`
	InputSnapshot           json.RawMessage        `bun:"input_snapshot"`
	SuccessSHAVariantID     *domain.MediaVariantID `bun:"success_sha_variant_id"`
	SuccessProbeResultID    *uuid.UUID             `bun:"success_probe_result_id"`
	SuccessFingerprintID    *uuid.UUID             `bun:"success_fingerprint_result_id"`
	SuccessMetadataResultID *uuid.UUID             `bun:"success_metadata_result_id"`
}

func (row automaticArtistAnalysisStep) resultReference() *string {
	var id *uuid.UUID
	switch row.Step {
	case "sha256":
		if row.SuccessSHAVariantID != nil {
			return new(row.SuccessSHAVariantID.String())
		}
	case "metadata":
		id = row.SuccessMetadataResultID
	case "probe":
		id = row.SuccessProbeResultID
	case "fingerprint":
		id = row.SuccessFingerprintID
	}
	if id == nil {
		return nil
	}
	return new(id.String())
}
