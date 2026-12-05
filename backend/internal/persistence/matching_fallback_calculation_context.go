package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// MatchingFallbackCalculationLookupAuthority is the registered immutable scope
// for one lookup child, independent of the mutable provider cache.
type MatchingFallbackCalculationLookupAuthority struct {
	RequestID        uuid.UUID       `json:"request_id"`
	StageIndex       int             `json:"stage_index"`
	ReleaseID        string          `json:"release_id"`
	Kind             string          `json:"kind"`
	ProviderSourceID uuid.UUID       `json:"provider_source_id"`
	ProviderID       uuid.UUID       `json:"provider_id"`
	Endpoint         string          `json:"endpoint"`
	Configuration    string          `json:"configuration_identity"`
	CacheKey         string          `json:"cache_key"`
	Input            json.RawMessage `json:"input"`
}

// MatchingFallbackCalculationContext is a persistence-owned, read-only snapshot
// of the evidence needed by the pure fallback applicability calculator.
type MatchingFallbackCalculationContext struct {
	RunID               uuid.UUID
	AcquisitionRevision int64
	StageIndex          int
	Intent              MatchingAcquisitionIntent
	Target              MatchingRunFenceSnapshot
	PhaseInput          json.RawMessage
	PhaseOutput         json.RawMessage
	PhaseProvenance     json.RawMessage
	SearchReceipt       MatchingFallbackSearchReceipt
	// AcceptedShortlist retains the full accepted search universe and the
	// ranked hydration subset bound to SearchReceipt.
	AcceptedShortlist MatchingAcceptedShortlist
	CanonicalUniverse *MatchingFallbackUniverse `json:",omitempty"`
	CanonicalData     *MatchingCanonicalData    `json:",omitempty"`
	LookupReceipts    []MatchingFallbackLookupReceipt
	RunSourceID       uuid.UUID
	RunProviderID     uuid.UUID
	RunEndpoint       string
	RunConfiguration  string
	SearchKind        string
	SearchCacheKey    string
	SearchInput       json.RawMessage
	Lookups           []MatchingFallbackCalculationLookupAuthority
}

// MatchingFallbackCalculationInputDigest hashes the complete persistence-owned
// authority snapshot under the canonical calculation digest domain. JSON object
// key ordering is canonicalized; all registered inputs and accepted receipt
// payloads remain bound.
func MatchingFallbackCalculationInputDigest(snapshot MatchingFallbackCalculationContext) (string, error) {
	canonical, err := canonicalMatchingFallbackCalculationContextBytes(snapshot)
	if err != nil {
		return "", fmt.Errorf("digest fallback calculation context: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return fmt.Sprintf("%x", digest[:]), nil
}

func canonicalMatchingFallbackCalculationContextBytes(snapshot MatchingFallbackCalculationContext) ([]byte, error) {
	snapshot.Lookups = append([]MatchingFallbackCalculationLookupAuthority(nil), snapshot.Lookups...)
	snapshot.LookupReceipts = append([]MatchingFallbackLookupReceipt(nil), snapshot.LookupReceipts...)
	sort.Slice(snapshot.Lookups, func(i, j int) bool {
		if snapshot.Lookups[i].ReleaseID != snapshot.Lookups[j].ReleaseID {
			return snapshot.Lookups[i].ReleaseID < snapshot.Lookups[j].ReleaseID
		}
		return snapshot.Lookups[i].RequestID.String() < snapshot.Lookups[j].RequestID.String()
	})
	sort.Slice(snapshot.LookupReceipts, func(i, j int) bool {
		if snapshot.LookupReceipts[i].RequestID != snapshot.LookupReceipts[j].RequestID {
			return snapshot.LookupReceipts[i].RequestID.String() < snapshot.LookupReceipts[j].RequestID.String()
		}
		return snapshot.LookupReceipts[i].CacheKey < snapshot.LookupReceipts[j].CacheKey
	})
	encoded, err := json.Marshal(struct {
		Version int                                `json:"version"`
		Context MatchingFallbackCalculationContext `json:"context"`
	}{Version: matchingFallbackCalculationDigestVersion, Context: snapshot})
	if err != nil {
		return nil, err
	}
	canonical, err := canonicalMatchingJSON(encoded)
	if err != nil {
		return nil, err
	}
	return canonical, nil
}

// LoadMatchingFallbackCalculationContext loads one coherent snapshot of the
// frozen run, its current applicability phase, registered children, and receipts.
func (repository *SetupManagerRepository) LoadMatchingFallbackCalculationContext(
	ctx context.Context, runID uuid.UUID, expectedRevision int64,
) (MatchingFallbackCalculationContext, bool, error) {
	tx, err := repository.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load fallback calculation context: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return loadMatchingFallbackCalculationContext(ctx, tx, runID, expectedRevision)
}

// LoadMatchingFallbackSealedCalculationContext returns the immutable calculation
// context that caused a run to enter a durable policy wait. Unlike the live
// loader, this deliberately reads the context embedded in the validated receipt:
// the acquisition cursor has already advanced past the stage that produced it.
// It never consults provider caches or current source configuration.
func (repository *SetupManagerRepository) LoadMatchingFallbackSealedCalculationContext(
	ctx context.Context, runID uuid.UUID,
) (MatchingFallbackCalculationContext, bool, error) {
	tx, err := repository.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return loadMatchingFallbackSealedCalculationContext(ctx, tx, runID)
}

func loadMatchingFallbackSealedCalculationContext(
	ctx context.Context, database bun.IDB, runID uuid.UUID,
) (MatchingFallbackCalculationContext, bool, error) {
	var phase string
	var currentRevision int64
	err := database.NewRaw(`SELECT current_phase,revision FROM matching_acquisition WHERE run_id=?`, runID).
		Scan(ctx, &phase, &currentRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return MatchingFallbackCalculationContext{}, false, nil
	}
	if err != nil {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: read acquisition: %w", err)
	}
	if runID == uuid.Nil || currentRevision < 2 || phase != "pending_seal" && phase != "fallback_review_wait" {
		return MatchingFallbackCalculationContext{}, false, nil
	}
	var phaseInput string
	if err := database.NewRaw(`SELECT input FROM matching_acquisition_phase WHERE run_id=? AND revision=? AND phase=?`, runID, currentRevision, phase).
		Scan(ctx, &phaseInput); err != nil {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: read wait phase: %w", err)
	}
	var waitInput struct {
		CalculationRevision int64 `json:"calculation_revision"`
		StageIndex          int   `json:"stage_index"`
	}
	if json.Unmarshal([]byte(phaseInput), &waitInput) != nil || waitInput.CalculationRevision < 1 || waitInput.CalculationRevision >= currentRevision {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: wait phase reference is invalid")
	}
	receipt, err := getMatchingFallbackCalculationReceipt(ctx, database, runID, waitInput.CalculationRevision)
	if err != nil {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: validate saved receipt: %w", err)
	}
	if receipt == nil {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: referenced receipt is missing")
	}
	var snapshot MatchingFallbackCalculationContext
	if err := json.Unmarshal(receipt.Context, &snapshot); err != nil || snapshot.RunID != runID ||
		snapshot.AcquisitionRevision != waitInput.CalculationRevision || snapshot.StageIndex != receipt.StageIndex || snapshot.StageIndex != waitInput.StageIndex {
		return MatchingFallbackCalculationContext{}, false, fmt.Errorf("load sealed fallback calculation context: saved context identity is invalid")
	}
	return snapshot, true, nil
}

// loadMatchingFallbackCalculationContext reconstructs authority through the
// caller's database handle, allowing writers to validate against their own tx.
func loadMatchingFallbackCalculationContext(
	ctx context.Context, database bun.IDB, runID uuid.UUID, expectedRevision int64,
) (MatchingFallbackCalculationContext, bool, error) {
	var result MatchingFallbackCalculationContext
	if runID == uuid.Nil || expectedRevision < 1 {
		return result, false, fmt.Errorf("load fallback calculation context: run and revision are required")
	}

	var run struct {
		OperationID   uuid.UUID `bun:"operation_id"`
		Kind          string    `bun:"kind"`
		Plan          []byte    `bun:"immutable_plan"`
		PlanDigest    []byte    `bun:"plan_digest"`
		FenceVersion  int       `bun:"fence_version"`
		SourceID      uuid.UUID `bun:"provider_source_id"`
		Configuration string    `bun:"provider_configuration_identity"`
		ProviderID    uuid.UUID `bun:"provider_id"`
		Endpoint      string    `bun:"endpoint"`
		SourceConfig  string    `bun:"configuration_identity"`
	}
	var intentBytes, intentDigest []byte
	var intentVersion int
	var currentPhase string
	var revision int64
	err := database.NewRaw(`SELECT run.operation_id,operation.kind,run.immutable_plan,run.plan_digest,run.fence_version,
		run.provider_source_id,run.provider_configuration_identity,source.provider_id,source.endpoint,source.configuration_identity,
		acquisition.intent,acquisition.intent_digest,acquisition.intent_version,acquisition.current_phase,acquisition.revision
		FROM matching_run run JOIN operation ON operation.id=run.operation_id
		JOIN provider_source source ON source.id=run.provider_source_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id WHERE run.id=?`, runID).Scan(ctx,
		&run.OperationID, &run.Kind, &run.Plan, &run.PlanDigest, &run.FenceVersion, &run.SourceID, &run.Configuration, &run.ProviderID, &run.Endpoint, &run.SourceConfig,
		&intentBytes, &intentDigest, &intentVersion, &currentPhase, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, fmt.Errorf("load fallback calculation context: read run: %w", err)
	}
	if revision != expectedRevision {
		return result, false, nil
	}
	if run.OperationID != runID || run.Kind != "matching_evaluation_v1" || run.FenceVersion != 2 ||
		intentVersion != matchingAutomaticFallbackAcquisitionIntentVersion || currentPhase != MatchingAcquisitionFallbackApplicability {
		return result, false, fmt.Errorf("load fallback calculation context: run is not in fallback applicability")
	}
	var intent MatchingAcquisitionIntent
	if json.Unmarshal(intentBytes, &intent) != nil || intent.SchemaVersion != intentVersion ||
		validateCanonicalMatchingAcquisitionIntent(intent, intentDigest, run.PlanDigest, run.Plan) != nil {
		return result, false, fmt.Errorf("load fallback calculation context: saved intent or plan is invalid")
	}
	var phase MatchingAcquisitionPhase
	if err := database.NewRaw(`SELECT revision,phase,input,output,response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision=?`, runID, revision).Scan(ctx,
		&phase.Revision, &phase.Phase, &phase.Input, &phase.Output, &phase.ResponseProvenance); err != nil {
		return result, false, fmt.Errorf("load fallback calculation context: read applicability phase: %w", err)
	}
	if phase.Revision != revision || phase.Phase != currentPhase {
		return result, false, fmt.Errorf("load fallback calculation context: current phase ledger differs")
	}
	var target struct {
		GroupID  uuid.UUID       `bun:"group_id"`
		Revision string          `bun:"captured_group_revision"`
		Capture  json.RawMessage `bun:"target_capture"`
		Digest   []byte          `bun:"target_capture_digest"`
	}
	if err := database.NewRaw(`SELECT group_id,captured_group_revision,target_capture,target_capture_digest FROM matching_run_target WHERE run_id=?`, runID).Scan(ctx,
		&target.GroupID, &target.Revision, &target.Capture, &target.Digest); err != nil {
		return result, false, fmt.Errorf("load fallback calculation context: read frozen target: %w", err)
	}
	canonicalCapture, digest, err := automaticArtistTargetCaptureDigest(target.Capture)
	if err != nil || !equalDigest(digest[:], target.Digest) || fmt.Sprintf("%x", digest[:]) != intent.TargetCaptureDigest ||
		len(intent.Targets) != 1 || intent.Targets[0] != (MatchingTarget{GroupID: target.GroupID, Revision: target.Revision}) {
		return result, false, fmt.Errorf("load fallback calculation context: frozen target authority is invalid")
	}
	targetFence := MatchingRunFenceSnapshot{Version: 2, GroupID: target.GroupID, GroupRevision: target.Revision, Capture: canonicalCapture, CaptureDigest: fmt.Sprintf("%x", digest[:])}

	var searchRef []matchingAcquisitionResponseProvenance
	if json.Unmarshal(phase.ResponseProvenance, &searchRef) != nil || len(searchRef) != 1 || searchRef[0].RequestID == uuid.Nil {
		return result, false, fmt.Errorf("load fallback calculation context: search receipt reference is invalid")
	}
	searchReceipt, err := getMatchingFallbackSearchReceipt(ctx, database, runID, searchRef[0].RequestID)
	if err != nil || searchReceipt == nil {
		if err == nil {
			err = fmt.Errorf("accepted search receipt is missing")
		}
		return result, false, fmt.Errorf("load fallback calculation context: read search receipt: %w", err)
	}
	if searchRef[0].CacheKey != searchReceipt.CacheKey || searchRef[0].PayloadSHA != searchReceipt.PayloadSHA256 ||
		run.SourceConfig != run.Configuration || searchReceipt.ProviderSourceID != run.SourceID || searchReceipt.ConfigurationIdentity != run.Configuration {
		return result, false, fmt.Errorf("load fallback calculation context: search receipt differs from frozen source authority")
	}
	searchRegistration, registrationErr := loadFallbackRequestRegistration(ctx, database, runID, searchReceipt.StageIndex, "search", searchReceipt.RequestID)
	if registrationErr != nil {
		return result, false, fmt.Errorf("load fallback calculation context: registered search intent is invalid")
	}
	var searchOperation struct {
		ID            uuid.UUID       `bun:"id"`
		Kind          string          `bun:"kind"`
		State         string          `bun:"state"`
		Input         json.RawMessage `bun:"input_snapshot"`
		SourceID      uuid.UUID       `bun:"provider_source_id"`
		ProviderID    uuid.UUID       `bun:"provider_id"`
		Endpoint      string          `bun:"endpoint"`
		Configuration string          `bun:"provider_configuration_identity"`
		CacheKey      string          `bun:"provider_cache_key"`
		Explicit      bool            `bun:"provider_explicit_refresh"`
		Outcome       string          `bun:"terminal_outcome"`
	}
	err = database.NewRaw(`SELECT operation.id,operation.kind,operation.state,operation.input_snapshot,
		operation.provider_source_id,source.provider_id,source.endpoint,operation.provider_configuration_identity,
		operation.provider_cache_key,operation.provider_explicit_refresh,dependency.terminal_outcome
		FROM operation JOIN provider_source source ON source.id=operation.provider_source_id
		JOIN matching_provider_dependency dependency ON dependency.request_id=operation.id AND dependency.parent_run_id=?
		WHERE operation.id=?`, runID, searchReceipt.RequestID).Scan(ctx,
		&searchOperation.ID, &searchOperation.Kind, &searchOperation.State, &searchOperation.Input,
		&searchOperation.SourceID, &searchOperation.ProviderID, &searchOperation.Endpoint, &searchOperation.Configuration,
		&searchOperation.CacheKey, &searchOperation.Explicit, &searchOperation.Outcome)
	if err != nil {
		return result, false, fmt.Errorf("load fallback calculation context: read registered search operation: %w", err)
	}
	if searchOperation.ID != searchReceipt.RequestID || searchOperation.State != "succeeded" || searchOperation.Outcome != "succeeded" ||
		searchOperation.Explicit || searchOperation.Kind != searchRegistration.Kind ||
		searchOperation.Kind != "provider_release_search" && searchOperation.Kind != "provider_recording_search" ||
		searchOperation.SourceID != run.SourceID || searchOperation.ProviderID != run.ProviderID || searchOperation.Endpoint != run.Endpoint ||
		searchOperation.Configuration != run.Configuration || searchOperation.CacheKey != searchRegistration.CacheKey ||
		validateFallbackRequestRegistration(searchRegistration, "search", intent, runID, searchReceipt.RequestID, run.SourceID, run.Configuration,
			searchOperation.Kind, searchOperation.CacheKey, searchOperation.Input) != nil || !matchingJSONEqual(searchOperation.Input, searchReceipt.RequestInput) ||
		searchOperation.CacheKey != searchReceipt.CacheKey {
		return result, false, fmt.Errorf("load fallback calculation context: registered search operation differs from accepted authority")
	}

	var phaseOut struct {
		CanonicalMode           string                                `json:"canonical_mode"`
		SearchManifest          json.RawMessage                       `json:"search_manifest"`
		StageIndex              int                                   `json:"stage_index"`
		SearchRequestID         uuid.UUID                             `json:"search_request_id"`
		OriginHydrationRevision int64                                 `json:"origin_hydration_revision"`
		SearchReceipt           matchingAcquisitionResponseProvenance `json:"search_receipt"`
		Lookups                 []struct {
			ReleaseID string    `json:"release_id"`
			RequestID uuid.UUID `json:"request_id"`
			CacheKey  string    `json:"cache_key"`
		} `json:"lookups"`
		LookupReceipts []struct {
			ReleaseID     string    `json:"release_id"`
			RequestID     uuid.UUID `json:"request_id"`
			CacheKey      string    `json:"cache_key"`
			PayloadSHA    string    `json:"payload_sha256"`
			ProjectionSHA string    `json:"projection_sha256"`
		} `json:"lookup_receipts"`
	}
	if json.Unmarshal(phase.Output, &phaseOut) != nil {
		return result, false, fmt.Errorf("load fallback calculation context: applicability manifest is invalid")
	}
	var phaseIn struct {
		StageIndex              int       `json:"stage_index"`
		SearchRequestID         uuid.UUID `json:"search_request_id"`
		OriginHydrationRevision int64     `json:"origin_hydration_revision"`
	}
	if json.Unmarshal(phase.Input, &phaseIn) != nil || phaseIn.StageIndex != searchReceipt.StageIndex ||
		phaseIn.SearchRequestID != searchReceipt.RequestID || phaseIn.OriginHydrationRevision < 0 ||
		phaseOut.StageIndex != phaseIn.StageIndex || phaseOut.SearchRequestID != phaseIn.SearchRequestID ||
		phaseOut.OriginHydrationRevision != phaseIn.OriginHydrationRevision {
		return result, false, fmt.Errorf("load fallback calculation context: applicability stage identity is invalid")
	}
	// Applicability output records accepted receipts; the registered lookup set
	// comes from its original hydration input/output phase, never latest cache state.
	var hydration MatchingAcquisitionPhase
	err = database.NewRaw(`SELECT revision,phase,input,output FROM matching_acquisition_phase WHERE run_id=? AND revision=? AND phase=?`, runID, phaseIn.OriginHydrationRevision, MatchingAcquisitionFallbackHydration).Scan(ctx,
		&hydration.Revision, &hydration.Phase, &hydration.Input, &hydration.Output)
	if errors.Is(err, sql.ErrNoRows) {
		// Stage zero can go straight to applicability when it names no releases.
		// Preserve that original descriptor rather than manufacturing hydration.
		if phaseIn.OriginHydrationRevision != 0 || len(phaseOut.Lookups) != 0 || len(phaseOut.LookupReceipts) != 0 {
			return result, false, fmt.Errorf("load fallback calculation context: registered hydration manifest is missing")
		}
		hydration = MatchingAcquisitionPhase{Revision: phaseIn.OriginHydrationRevision, Phase: currentPhase, Input: phase.Input, Output: phase.Output}
	} else if err != nil {
		return result, false, fmt.Errorf("load fallback calculation context: read registered hydration manifest: %w", err)
	}
	var hydrationInput struct {
		ReleaseIDs        []string                  `json:"release_ids"`
		AcceptedShortlist MatchingAcceptedShortlist `json:"accepted_shortlist"`
		SearchManifest    json.RawMessage           `json:"search_manifest"`
	}
	var hydrationOutput struct {
		Lookups []struct {
			ReleaseID string    `json:"release_id"`
			RequestID uuid.UUID `json:"request_id"`
			CacheKey  string    `json:"cache_key"`
		} `json:"lookups"`
	}
	if json.Unmarshal(hydration.Input, &hydrationInput) != nil || json.Unmarshal(hydration.Output, &hydrationOutput) != nil ||
		len(hydrationInput.ReleaseIDs) != len(hydrationOutput.Lookups) {
		return result, false, fmt.Errorf("load fallback calculation context: registered hydration manifest is invalid")
	}
	_, err = validateCanonicalFallbackSearchProof(hydration, searchOperation.Kind, *searchReceipt, len(hydrationOutput.Lookups))
	if err != nil {
		return result, false, fmt.Errorf("load fallback calculation context: %w", err)
	}
	var universe *MatchingFallbackUniverse
	var canonicalData *MatchingCanonicalData
	{
		var manifest MatchingFallbackUniverse
		if json.Unmarshal(hydrationInput.SearchManifest, &manifest) != nil ||
			phaseOut.CanonicalMode != MatchingCanonicalFallbackMode ||
			!matchingJSONEqual(phase.Input, hydration.Input) ||
			(len(phaseOut.SearchManifest) != 0 && !matchingJSONEqual(phaseOut.SearchManifest, hydrationInput.SearchManifest)) {
			return result, false, fmt.Errorf("load fallback calculation context: canonical applicability manifest differs")
		}
		universe = &manifest
		data := MatchingCanonicalData{
			Dependencies: MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion, Scope: MatchingCanonicalScope{ProviderSourceID: run.SourceID, ConfigurationIdentity: run.Configuration}, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}},
			Entities:     []MatchingCanonicalEntity{}, Discographies: []ArtistDiscographySnapshot{}, Missing: []MatchingCanonicalKey{}, MissingDiscographies: []string{},
		}
		if len(manifest.ReleaseIDs) > 0 {
			var rows []struct {
				ProviderKey     string `bun:"provider_key"`
				Name            string `bun:"name"`
				Fields          []byte `bun:"fields"`
				Evidence        []byte `bun:"field_evidence"`
				Complete        bool   `bun:"complete"`
				ContentRevision int64  `bun:"content_revision"`
			}
			if err := database.NewRaw(`SELECT provider_key,name,fields,field_evidence,complete,content_revision FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key IN (?) AND content_revision>0`, run.SourceID, bun.List(manifest.ReleaseIDs)).Scan(ctx, &rows); err != nil {
				return result, false, fmt.Errorf("load fallback calculation context: read canonical releases: %w", err)
			}
			byID := make(map[string]MatchingCanonicalEntity, len(rows))
			for _, row := range rows {
				fields, usable, err := canonicalMatchingDirectFields("release", row.Name, row.Fields, row.Evidence, row.Complete)
				if err != nil {
					return result, false, fmt.Errorf("load fallback calculation context: canonical release: %w", err)
				}
				if usable {
					byID[row.ProviderKey] = MatchingCanonicalEntity{Ref: MatchingCanonicalEntityRef{Kind: "release", MBID: row.ProviderKey, ContentRevision: row.ContentRevision}, Name: row.Name, Fields: fields}
				}
			}
			for _, id := range manifest.ReleaseIDs {
				entity, ok := byID[id]
				if !ok {
					return result, false, fmt.Errorf("load fallback calculation context: canonical release %s is unavailable", id)
				}
				data.Entities = append(data.Entities, entity)
				data.Dependencies.Entities = append(data.Dependencies.Entities, entity.Ref)
			}
		}
		canonicalData = &data
	}
	if hydration.Phase == MatchingAcquisitionFallbackHydration && hydration.Revision >= revision {
		return result, false, fmt.Errorf("load fallback calculation context: applicability phase is detached from its registered hydration")
	}
	lookups := make([]MatchingFallbackCalculationLookupAuthority, 0, len(hydrationOutput.Lookups))
	receipts := make([]MatchingFallbackLookupReceipt, 0, len(hydrationOutput.Lookups))
	{
		var count int
		if err := database.NewRaw(`SELECT count(*) FROM matching_fallback_request_registration
			WHERE run_id=? AND stage_index=? AND role='lookup'`, runID, phaseIn.StageIndex).Scan(ctx, &count); err != nil {
			return result, false, fmt.Errorf("load fallback calculation context: count registered lookups: %w", err)
		}
		if count != len(hydrationOutput.Lookups) {
			return result, false, fmt.Errorf("load fallback calculation context: registered lookup set differs")
		}
	}
	seenRequests := make(map[uuid.UUID]bool, len(hydrationOutput.Lookups))
	for index, descriptor := range hydrationOutput.Lookups {
		if descriptor.ReleaseID != hydrationInput.ReleaseIDs[index] || descriptor.RequestID == uuid.Nil || descriptor.CacheKey != "release-lookup:"+descriptor.ReleaseID ||
			seenRequests[descriptor.RequestID] {
			return result, false, fmt.Errorf("load fallback calculation context: registered lookup descriptor is invalid")
		}
		seenRequests[descriptor.RequestID] = true
		var child struct {
			Kind          string          `bun:"kind"`
			SourceID      uuid.UUID       `bun:"provider_source_id"`
			ProviderID    uuid.UUID       `bun:"provider_id"`
			Endpoint      string          `bun:"provider_endpoint"`
			Configuration string          `bun:"provider_configuration_identity"`
			CacheKey      string          `bun:"provider_cache_key"`
			Input         json.RawMessage `bun:"input_snapshot"`
		}
		if err := database.NewRaw(`SELECT operation.kind,operation.provider_source_id,source.provider_id,source.endpoint,operation.provider_configuration_identity,operation.provider_cache_key,operation.input_snapshot
			FROM operation JOIN provider_source source ON source.id=operation.provider_source_id WHERE operation.id=?`, descriptor.RequestID).Scan(ctx,
			&child.Kind, &child.SourceID, &child.ProviderID, &child.Endpoint, &child.Configuration, &child.CacheKey, &child.Input); err != nil {
			return result, false, fmt.Errorf("load fallback calculation context: read registered lookup operation: %w", err)
		}
		if child.SourceID != run.SourceID || child.ProviderID != run.ProviderID || child.Endpoint != run.Endpoint || child.Configuration != run.Configuration || child.CacheKey != descriptor.CacheKey {
			return result, false, fmt.Errorf("load fallback calculation context: lookup operation authority differs from run")
		}
		receipt, readErr := getMatchingFallbackLookupReceipt(ctx, database, runID, descriptor.RequestID)
		if readErr != nil || receipt == nil {
			if readErr == nil {
				readErr = fmt.Errorf("accepted lookup receipt is missing")
			}
			return result, false, fmt.Errorf("load fallback calculation context: read lookup receipt: %w", readErr)
		}
		if index >= len(phaseOut.LookupReceipts) || phaseOut.LookupReceipts[index].ReleaseID != descriptor.ReleaseID ||
			phaseOut.LookupReceipts[index].RequestID != descriptor.RequestID || phaseOut.LookupReceipts[index].CacheKey != descriptor.CacheKey ||
			phaseOut.LookupReceipts[index].PayloadSHA != receipt.PayloadSHA256 || phaseOut.LookupReceipts[index].ProjectionSHA != receipt.ProjectionSHA256 {
			return result, false, fmt.Errorf("load fallback calculation context: applicability receipt reference differs from registered lookup")
		}
		lookups = append(lookups, MatchingFallbackCalculationLookupAuthority{RequestID: descriptor.RequestID, StageIndex: receipt.StageIndex, ReleaseID: descriptor.ReleaseID, Kind: child.Kind,
			ProviderSourceID: child.SourceID, ProviderID: child.ProviderID, Endpoint: child.Endpoint, Configuration: child.Configuration, CacheKey: child.CacheKey, Input: child.Input})
		receipts = append(receipts, *receipt)
	}
	if len(phaseOut.LookupReceipts) != 0 && len(phaseOut.LookupReceipts) != len(lookups) ||
		len(phaseOut.LookupReceipts) == 0 && len(lookups) != 0 || phaseOut.SearchReceipt != (matchingAcquisitionResponseProvenance{}) && phaseOut.SearchReceipt != searchRef[0] {
		return result, false, fmt.Errorf("load fallback calculation context: applicability receipt set is incomplete")
	}
	result = MatchingFallbackCalculationContext{RunID: runID, AcquisitionRevision: revision, StageIndex: phaseIn.StageIndex, Intent: intent, Target: targetFence,
		PhaseInput: append(json.RawMessage(nil), hydration.Input...), PhaseOutput: append(json.RawMessage(nil), hydration.Output...),
		PhaseProvenance: append(json.RawMessage(nil), phase.ResponseProvenance...), SearchReceipt: *searchReceipt,
		AcceptedShortlist: hydrationInput.AcceptedShortlist, CanonicalUniverse: universe, CanonicalData: canonicalData, LookupReceipts: receipts,
		RunSourceID: run.SourceID, RunProviderID: run.ProviderID, RunEndpoint: run.Endpoint, RunConfiguration: run.Configuration,
		SearchKind: searchOperation.Kind, SearchCacheKey: searchOperation.CacheKey, SearchInput: append(json.RawMessage(nil), searchOperation.Input...), Lookups: lookups}
	return result, true, nil
}
