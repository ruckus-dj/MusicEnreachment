package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

// ParkMatchingAcquisitionForDelivery records an evidence-backed acquisition
// policy wait and consumes its current delivery atomically.
func (repository *SetupManagerRepository) ParkMatchingAcquisitionForDelivery(
	ctx context.Context,
	operationID uuid.UUID,
	attempt int,
	riverJobID int64,
	claim MatchingDeliveryClaim,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
) (bool, error) {
	return repository.parkMatchingAcquisition(ctx, operationID, attempt, riverJobID, claim, expectedRevision, phase, nil)
}

func (repository *SetupManagerRepository) parkMatchingAcquisition(
	ctx context.Context,
	operationID uuid.UUID,
	attempt int,
	riverJobID int64,
	claim MatchingDeliveryClaim,
	expectedRevision int64,
	phase MatchingAcquisitionPhase,
	recovery *emptyArtistRecovery,
) (bool, error) {
	if operationID == uuid.Nil || attempt < 1 || riverJobID < 1 || claim.ExecutionEpoch < 1 || claim.RiverAttempt < 1 ||
		expectedRevision < 0 || phase.Revision != expectedRevision+1 || phase.Phase != "waiting_policy" {
		return false, fmt.Errorf("park matching acquisition: invalid transition fence")
	}
	if err := validateAcquisitionJSON(phase.Input, "input"); err != nil {
		return false, fmt.Errorf("park matching acquisition: %w", err)
	}
	if err := validateAcquisitionJSON(phase.Output, "output"); err != nil {
		return false, fmt.Errorf("park matching acquisition: %w", err)
	}
	if len(phase.ResponseProvenance) == 0 || !json.Valid(phase.ResponseProvenance) || phase.ResponseProvenance[0] != '[' {
		return false, fmt.Errorf("park matching acquisition: response provenance must be a JSON array")
	}
	var provenance []matchingAcquisitionResponseProvenance
	if err := json.Unmarshal(phase.ResponseProvenance, &provenance); err != nil || len(provenance) != 1 {
		return false, fmt.Errorf("park matching acquisition: exactly one accepted search response is required")
	}
	var output struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(phase.Output, &output); err != nil || output.State != "waiting_policy" ||
		(output.Reason != "artist_search_no_results" && output.Reason != "artist_not_fit" && output.Reason != "catalog_no_results" && output.Reason != "no_candidates") {
		return false, fmt.Errorf("park matching acquisition: empty search outcome is invalid")
	}
	catalogEmpty := output.Reason == "catalog_no_results" || output.Reason == "no_candidates"
	artistNotFit := output.Reason == "artist_not_fit"
	if recovery != nil && (output.Reason != "artist_search_no_results" || expectedRevision != 0) {
		return false, fmt.Errorf("route empty artist recovery: expected the initial empty search")
	}

	changed := false
	err := repository.runMatchingAcquisitionTransition(ctx, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("park matching acquisition: lock output gate: %w", err)
		}
		if err := lockMatchingRunSources(ctx, tx, operationID); err != nil {
			return fmt.Errorf("park matching acquisition: lock source mutation gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("park matching acquisition: lock provider configuration: %w", err)
		}
		var sourceFence matchingAcquisitionSourceFence
		var fenceVersion int
		if err := tx.NewRaw(`SELECT run.provider_source_id, run.provider_configuration_identity, source.provider_id, source.endpoint, run.fence_version
			FROM matching_run run JOIN provider_source source ON source.id=run.provider_source_id WHERE run.id=?`, operationID).Scan(ctx,
			&sourceFence.SourceID, &sourceFence.Identity, &sourceFence.ProviderID, &sourceFence.Endpoint, &fenceVersion); err != nil {
			return fmt.Errorf("park matching acquisition: read run source fence: %w", err)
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
			ORDER BY generation.group_id FOR NO KEY UPDATE OF generation, current_group`, operationID).Scan(ctx, &lockedGroups); err != nil {
			return fmt.Errorf("park matching acquisition: lock target groups: %w", err)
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
					generation.high_water IS DISTINCT FROM target.target_generation OR current_group.revision IS DISTINCT FROM target.captured_group_revision))`, operationID).Scan(ctx, &stale); err != nil {
				return fmt.Errorf("park matching acquisition: validate target generations: %w", err)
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
				return fmt.Errorf("park matching acquisition: validate target generations: %w", err)
			}
		default:
			return fmt.Errorf("park matching acquisition: unsupported fence version %d", fenceVersion)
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
			CurrentRiverJobID    *int64 `bun:"current_river_job_id"`
			ActiveRiverJobID     *int64 `bun:"active_river_job_id"`
			ActiveRiverAttempt   *int   `bun:"active_river_attempt"`
			ActiveExecutionEpoch *int64 `bun:"active_execution_epoch"`
		}
		if err := tx.NewRaw(`SELECT state, execution_epoch, current_river_job_id, active_river_job_id, active_river_attempt, active_execution_epoch
			FROM matching_run WHERE id=? FOR NO KEY UPDATE`, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("park matching acquisition: lock run: %w", err)
		}
		if run.State != "running" || run.ExecutionEpoch != claim.ExecutionEpoch || run.CurrentRiverJobID == nil || *run.CurrentRiverJobID != riverJobID || run.ActiveRiverJobID == nil || *run.ActiveRiverJobID != riverJobID ||
			run.ActiveRiverAttempt == nil || *run.ActiveRiverAttempt != claim.RiverAttempt || run.ActiveExecutionEpoch == nil || *run.ActiveExecutionEpoch != claim.ExecutionEpoch {
			return nil
		}
		var registered bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL)`, operationID, riverJobID, attempt).Scan(ctx, &registered); err != nil {
			return fmt.Errorf("park matching acquisition: check parent delivery: %w", err)
		}
		if !registered {
			return nil
		}
		var pending int
		if err := tx.NewRaw(`SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND terminal_outcome IS NULL`, operationID).Scan(ctx, &pending); err != nil {
			return fmt.Errorf("park matching acquisition: check provider dependencies: %w", err)
		}
		if pending != 0 {
			return nil
		}
		var acquisition struct {
			Version  int    `bun:"intent_version"`
			Phase    string `bun:"current_phase"`
			Revision int64  `bun:"revision"`
			Intent   []byte `bun:"intent"`
			Digest   []byte `bun:"intent_digest"`
		}
		if err := tx.NewRaw(`SELECT intent_version, current_phase, revision, intent, intent_digest FROM matching_acquisition WHERE run_id=? FOR UPDATE`, operationID).Scan(ctx, &acquisition); err != nil {
			return fmt.Errorf("park matching acquisition: lock acquisition intent: %w", err)
		}
		expectedPhase := "admitted"
		if catalogEmpty {
			expectedPhase = "catalog_ready"
			if output.Reason == "catalog_no_results" && acquisition.Phase == MatchingAcquisitionArtistCatalogPage {
				expectedPhase = MatchingAcquisitionArtistCatalogPage
			}
		} else if artistNotFit && acquisition.Phase == MatchingAcquisitionArtistCardLookup {
			expectedPhase = MatchingAcquisitionArtistCardLookup
		}
		if !supportedMatchingAcquisitionIntentVersion(acquisition.Version) || acquisition.Phase != expectedPhase || acquisition.Revision != expectedRevision {
			return nil
		}
		var intent MatchingAcquisitionIntent
		if json.Unmarshal(acquisition.Intent, &intent) != nil || intent.SchemaVersion != acquisition.Version {
			return fmt.Errorf("park matching acquisition: saved acquisition intent is invalid")
		}
		var runPlan struct {
			Digest []byte `bun:"plan_digest"`
			Plan   []byte `bun:"immutable_plan"`
		}
		if err := tx.NewRaw(`SELECT plan_digest, immutable_plan FROM matching_run WHERE id=?`, operationID).Scan(ctx, &runPlan); err != nil {
			return fmt.Errorf("park matching acquisition: read immutable matching plan: %w", err)
		}
		if err := validateCanonicalMatchingAcquisitionIntent(intent, acquisition.Digest, runPlan.Digest, runPlan.Plan); err != nil {
			return fmt.Errorf("park matching acquisition: %w", err)
		}
		var targets []MatchingTarget
		if err := tx.NewRaw(`SELECT group_id, captured_group_revision AS revision FROM matching_run_target WHERE run_id=? ORDER BY group_id`, operationID).Scan(ctx, &targets); err != nil {
			return fmt.Errorf("park matching acquisition: read immutable targets: %w", err)
		}
		if !equalMatchingTargets(intent.Targets, targets) {
			return fmt.Errorf("park matching acquisition: saved targets differ from immutable run targets")
		}
		previous := new(MatchingAcquisitionPhase)
		if err := tx.NewRaw(`SELECT revision, phase, input, output, response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision=?`, operationID, expectedRevision).Scan(ctx, previous); err != nil {
			return fmt.Errorf("park matching acquisition: read previous phase: %w", err)
		}
		if previous.Revision != expectedRevision || previous.Phase != expectedPhase {
			return fmt.Errorf("park matching acquisition: saved phase cursor is inconsistent")
		}
		var acceptedSearchPayload json.RawMessage
		searchProvenance := provenance[0]
		searchRequest := phase.Input
		var canonicalDeps *MatchingCanonicalDependencies
		var cardEvidence *matchingArtistCardReviewEvidence
		canonicalEmptyCatalog := catalogEmpty && expectedPhase == MatchingAcquisitionArtistCatalogPage
		if canonicalEmptyCatalog {
			if acquisition.Version != matchingAutomaticAcquisitionIntentVersion || expectedRevision != 2 || !matchingJSONEqual(phase.Input, previous.Output) {
				return fmt.Errorf("park matching acquisition: canonical catalog cursor is invalid")
			}
			var err error
			searchProvenance, acceptedSearchPayload, canonicalDeps, cardEvidence, err = validateCanonicalEmptyArtistCatalog(ctx, tx, operationID, intent, *previous, provenance[0], sourceFence)
			if err != nil {
				return err
			}
			searchRequest = intent.InitialProviderInputs[0].Input
		} else if catalogEmpty {
			if !json.Valid(phase.Input) || !json.Valid(previous.Output) || string(phase.Input) != string(previous.Output) {
				return fmt.Errorf("park matching acquisition: catalog wait does not match the saved manifest")
			}
			kind, payload, err := validateMatchingAcquisitionResponse(ctx, tx, operationID, provenance[0])
			if err != nil {
				return err
			}
			var page struct {
				Count    *int               `json:"release-count"`
				Offset   *int               `json:"release-offset"`
				Releases *[]json.RawMessage `json:"releases"`
			}
			var manifest struct {
				Count *int     `json:"catalog_count"`
				IDs   []string `json:"release_ids"`
			}
			if kind != "provider_artist_release_browse" || json.Unmarshal(payload, &page) != nil || page.Count == nil || *page.Count != 0 || page.Offset == nil || *page.Offset != 0 || page.Releases == nil || len(*page.Releases) != 0 ||
				json.Unmarshal(phase.Input, &manifest) != nil || manifest.Count == nil || *manifest.Count != 0 || len(manifest.IDs) != 0 {
				return fmt.Errorf("park matching acquisition: accepted catalog does not prove an empty result")
			}
			resultHash := sha256.Sum256(payload)
			if fmt.Sprintf("%x", resultHash[:]) != provenance[0].PayloadSHA {
				return fmt.Errorf("park matching acquisition: accepted catalog payload changed")
			}
			acceptedSearchPayload = payload
		} else if expectedPhase == MatchingAcquisitionArtistCardLookup {
			if acquisition.Version != matchingAutomaticAcquisitionIntentVersion || expectedRevision != 1 || !matchingJSONEqual(phase.Input, previous.Input) {
				return fmt.Errorf("park matching acquisition: artist card phase is invalid")
			}
			var search []matchingAcquisitionResponseProvenance
			if json.Unmarshal(previous.ResponseProvenance, &search) != nil || len(search) != 1 || len(intent.InitialProviderInputs) != 1 {
				return fmt.Errorf("park matching acquisition: artist card search provenance is invalid")
			}
			var admitted MatchingAcquisitionPhase
			if err := tx.NewRaw(`SELECT revision,phase,input,output,response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision=0`, operationID).Scan(ctx, &admitted); err != nil {
				return fmt.Errorf("park matching acquisition: read admitted phase: %w", err)
			}
			var marker struct {
				Mode string `json:"canonical_mode"`
			}
			if admitted.Phase != "admitted" || json.Unmarshal(admitted.Output, &marker) != nil || marker.Mode != "canonical_artist_v1" {
				return fmt.Errorf("park matching acquisition: artist card lacks canonical admission")
			}
			searchProvenance = search[0]
			searchRequest = intent.InitialProviderInputs[0].Input
			searchReceipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, operationID, searchProvenance)
			if err != nil || searchReceipt.Kind != "provider_artist_search" {
				return fmt.Errorf("park matching acquisition: accepted initial search is unavailable")
			}
			acceptedSearchPayload = searchReceipt.Payload
			canonicalDeps, cardEvidence, err = validateCanonicalArtistNotFit(ctx, tx, operationID, intent, *previous, provenance[0], acceptedSearchPayload, sourceFence)
			if err != nil {
				return err
			}
		} else {
			if len(intent.InitialProviderInputs) != 1 {
				return fmt.Errorf("park matching acquisition: saved initial search intent is invalid")
			}
			initial := intent.InitialProviderInputs[0]
			if initial.Kind != "provider_artist_search" || initial.OperationID == uuid.Nil || initial.CacheKey == "" || !json.Valid(initial.Input) || string(initial.Input) != string(phase.Input) ||
				provenance[0].RequestID != initial.OperationID || provenance[0].CacheKey != initial.CacheKey {
				return fmt.Errorf("park matching acquisition: phase does not match the captured initial search")
			}
			var request struct {
				SchemaVersion int    `json:"schema_version"`
				Query         string `json:"query"`
				Offset        int    `json:"offset"`
				Limit         int    `json:"limit"`
			}
			if json.Unmarshal(initial.Input, &request) != nil || request.SchemaVersion != 1 || strings.TrimSpace(request.Query) == "" ||
				request.Offset != 0 || request.Limit < 1 || request.Limit > 100 ||
				initial.CacheKey != fmt.Sprintf("artist-search:0:%d:%s", request.Limit, strings.TrimSpace(request.Query)) {
				return fmt.Errorf("park matching acquisition: captured initial search is invalid")
			}
			kind, payload, err := validateMatchingAcquisitionResponse(ctx, tx, operationID, provenance[0])
			if err != nil {
				return err
			}
			var accepted struct {
				Artists *[]json.RawMessage `json:"artists"`
				Count   *int               `json:"count"`
				Offset  *int               `json:"offset"`
			}
			if kind != "provider_artist_search" || json.Unmarshal(payload, &accepted) != nil || accepted.Artists == nil ||
				accepted.Count == nil || accepted.Offset == nil || *accepted.Offset != request.Offset {
				return fmt.Errorf("park matching acquisition: accepted search result is invalid")
			}
			if artistNotFit {
				var marker struct {
					Mode string `json:"canonical_mode"`
				}
				if json.Unmarshal(previous.Output, &marker) != nil || marker.Mode == "canonical_artist_v1" {
					return fmt.Errorf("park matching acquisition: canonical artist requires a direct card for fit")
				}
				if *accepted.Count < 1 || len(*accepted.Artists) == 0 {
					return fmt.Errorf("park matching acquisition: accepted search does not contain a result for artist-fit review")
				}
				var top struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				}
				if json.Unmarshal((*accepted.Artists)[0], &top) != nil || strings.TrimSpace(top.Name) == "" {
					return fmt.Errorf("park matching acquisition: accepted top artist is invalid")
				}
				parsedID, parseErr := uuid.Parse(top.ID)
				if parseErr != nil || parsedID == uuid.Nil || parsedID.String() != strings.ToLower(top.ID) {
					return fmt.Errorf("park matching acquisition: accepted top artist id is invalid")
				}
				if len(intent.CapturedMembers) == 0 {
					return fmt.Errorf("park matching acquisition: saved metadata capture is empty")
				}
				fit, available, fitErr := MatchingCapturedArtistFit(intent.CapturedMembers, top.Name)
				if fitErr != nil {
					return fmt.Errorf("park matching acquisition: evaluate accepted artist fit: %w", fitErr)
				}
				if available && fit >= 0.70 {
					return fmt.Errorf("park matching acquisition: accepted artist satisfies the fit policy")
				}
			} else if *accepted.Count != 0 || len(*accepted.Artists) != 0 {
				return fmt.Errorf("park matching acquisition: accepted search does not prove an empty initial result")
			}
			resultHash := sha256.Sum256(payload)
			if fmt.Sprintf("%x", resultHash[:]) != provenance[0].PayloadSHA {
				return fmt.Errorf("park matching acquisition: accepted search payload changed")
			}
			acceptedSearchPayload = payload
			if !artistNotFit {
				var marker struct {
					Mode string `json:"canonical_mode"`
				}
				if json.Unmarshal(previous.Output, &marker) != nil {
					return fmt.Errorf("park matching acquisition: admitted mode is invalid")
				}
				if marker.Mode == "canonical_artist_v1" {
					canonicalDeps = &MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
						Scope:    MatchingCanonicalScope{ProviderSourceID: sourceFence.SourceID, ConfigurationIdentity: sourceFence.Identity},
						Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}
				}
			}
		}
		if recovery != nil {
			if fenceVersion != 2 || acquisition.Version != matchingAutomaticAcquisitionIntentVersion ||
				canonicalDeps == nil || len(targets) != 1 {
				return fmt.Errorf("route empty artist recovery: expected canonical artist acquisition")
			}
			if _, err := acceptedArtistSearchNamespace(ctx, tx, operationID, searchRequest, searchProvenance, sourceFence); err != nil {
				return err
			}
			handled, routed, err := recovery.route(ctx, tx, operation, riverJobID, claim, &phase, sourceFence, targets[0], searchProvenance)
			if err != nil || handled {
				changed = routed
				return err
			}
			canonicalDeps = &recovery.result.Dependencies
		}
		if acquisition.Version == matchingAutomaticAcquisitionIntentVersion && (!catalogEmpty || canonicalEmptyCatalog) {
			if err := persistAutomaticArtistSearchReview(ctx, tx, operationID, intent, searchRequest, searchProvenance, acceptedSearchPayload, sourceFence, canonicalDeps, cardEvidence); err != nil {
				return fmt.Errorf("park matching acquisition: persist artist-search review: %w", err)
			}
		}

		now := time.Now().UTC()
		if err := appendArtistAcquisitionOutcome(ctx, tx, operationID, expectedPhase, phase); err != nil {
			return err
		}
		consume, err := artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`, now, operationID, riverJobID, attempt).Exec(ctx)
		if err != nil {
			return fmt.Errorf("park matching acquisition: consume parent delivery: %w", err)
		}
		if affected, err := consume.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("park matching acquisition: parent delivery is no longer registered")
		}
		if _, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='waiting_policy', active_river_job_id=NULL,
			active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
			return fmt.Errorf("park matching acquisition: park matching run: %w", err)
		}
		// The park is a durable handoff: no background step remains for this
		// operation. It completes successfully while the run stays in
		// waiting_policy so the handoff and its review evidence remain current.
		operation.State, operation.Stage, operation.SafeError = "succeeded", "manual_review", nil
		operation.FinishedAt, operation.UpdatedAt = &now, now
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at").WherePK()); err != nil {
			return fmt.Errorf("park matching acquisition: complete parent for manual review: %w", err)
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

func appendArtistAcquisitionOutcome(ctx context.Context, tx bun.Tx, runID uuid.UUID, expectedPhase string, phase MatchingAcquisitionPhase) error {
	if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "advance artist acquisition outcome",
		`UPDATE matching_acquisition SET current_phase=?,revision=? WHERE run_id=? AND current_phase=? AND revision=?`,
		phase.Phase, phase.Revision, runID, expectedPhase, phase.Revision-1); err != nil {
		return err
	}
	return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "append artist acquisition outcome",
		`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,?,?,?::jsonb,?::jsonb,?::jsonb)`,
		runID, phase.Revision, phase.Phase, string(phase.Input), string(phase.Output), string(phase.ResponseProvenance))
}

type matchingArtistCardReviewEvidence struct {
	Provenance matchingAcquisitionResponseProvenance
	Payload    json.RawMessage
}

func validateCanonicalEmptyArtistCatalog(ctx context.Context, tx bun.Tx, runID uuid.UUID, intent MatchingAcquisitionIntent, page MatchingAcquisitionPhase, provenance matchingAcquisitionResponseProvenance, source matchingAcquisitionSourceFence) (matchingAcquisitionResponseProvenance, json.RawMessage, *MatchingCanonicalDependencies, *matchingArtistCardReviewEvidence, error) {
	fail := func() (matchingAcquisitionResponseProvenance, json.RawMessage, *MatchingCanonicalDependencies, *matchingArtistCardReviewEvidence, error) {
		return matchingAcquisitionResponseProvenance{}, nil, nil, nil, fmt.Errorf("park matching acquisition: canonical empty catalog proof is invalid")
	}
	if len(intent.InitialProviderInputs) != 1 || intent.InitialProviderInputs[0].Kind != "provider_artist_search" {
		return fail()
	}
	var phases []MatchingAcquisitionPhase
	if err := tx.NewRaw(`SELECT revision,phase,input,output,response_provenance FROM matching_acquisition_phase WHERE run_id=? AND revision IN (0,1) ORDER BY revision`, runID).Scan(ctx, &phases); err != nil {
		return matchingAcquisitionResponseProvenance{}, nil, nil, nil, fmt.Errorf("park matching acquisition: read canonical artist history: %w", err)
	}
	if len(phases) != 2 || phases[0].Revision != 0 || phases[0].Phase != "admitted" ||
		phases[1].Revision != 1 || phases[1].Phase != MatchingAcquisitionArtistCardLookup {
		return fail()
	}
	var marker struct {
		Mode string `json:"canonical_mode"`
	}
	var search, card []matchingAcquisitionResponseProvenance
	if json.Unmarshal(phases[0].Output, &marker) != nil || marker.Mode != "canonical_artist_v1" ||
		json.Unmarshal(phases[1].ResponseProvenance, &search) != nil || len(search) != 1 ||
		json.Unmarshal(page.ResponseProvenance, &card) != nil || len(card) != 1 ||
		search[0].RequestID != intent.InitialProviderInputs[0].OperationID || search[0].CacheKey != intent.InitialProviderInputs[0].CacheKey {
		return fail()
	}
	searchReceipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, search[0])
	if err != nil || searchReceipt.Kind != "provider_artist_search" {
		return fail()
	}
	cardReceipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, card[0])
	if err != nil || cardReceipt.Kind != "provider_artist_lookup" || cardReceipt.Canonical == nil {
		return fail()
	}
	catalogReceipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance)
	if err != nil || catalogReceipt.Kind != "provider_artist_release_browse" {
		return fail()
	}
	deps, ok := canonicalEmptyArtistCatalogProof(phases[1], page, searchReceipt.Payload, *cardReceipt, card[0], catalogReceipt.Payload, provenance, source)
	if !ok {
		return fail()
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, deps); err != nil {
		return matchingAcquisitionResponseProvenance{}, nil, nil, nil, fmt.Errorf("park matching acquisition: canonical empty catalog changed: %w", err)
	}
	return search[0], searchReceipt.Payload, &deps, &matchingArtistCardReviewEvidence{Provenance: card[0], Payload: cardReceipt.Payload}, nil
}

func canonicalEmptyArtistCatalogProof(cardPhase, page MatchingAcquisitionPhase, search json.RawMessage, card MatchingArtistResponse, cardProvenance matchingAcquisitionResponseProvenance, catalog json.RawMessage, catalogProvenance matchingAcquisitionResponseProvenance, source matchingAcquisitionSourceFence) (MatchingCanonicalDependencies, bool) {
	var lookup struct {
		Mode      string    `json:"canonical_mode"`
		Artist    string    `json:"artist_mbid"`
		RequestID uuid.UUID `json:"next_request_id"`
		CacheKey  string    `json:"next_cache_key"`
	}
	var browse struct {
		Mode      string                     `json:"canonical_mode"`
		Artist    string                     `json:"artist_mbid"`
		ArtistRef MatchingCanonicalEntityRef `json:"artist_ref"`
		Offset    int                        `json:"next_offset"`
		Complete  bool                       `json:"complete"`
		RequestID uuid.UUID                  `json:"next_request_id"`
		CacheKey  string                     `json:"next_cache_key"`
	}
	var input struct {
		Artist string `json:"artist_mbid"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	var snapshot ArtistDiscographySnapshot
	if json.Unmarshal(cardPhase.Output, &lookup) != nil || json.Unmarshal(page.Output, &browse) != nil ||
		json.Unmarshal(page.Input, &input) != nil || json.Unmarshal(catalog, &snapshot) != nil ||
		lookup.Mode != "canonical_artist_v1" || browse.Mode != lookup.Mode || !validCanonicalID(lookup.Artist) ||
		browse.Artist != lookup.Artist || input.Artist != lookup.Artist || input.Offset != 0 || input.Limit != 100 ||
		browse.Offset != 0 || browse.Complete || !responseIsTopArtist(search, cardPhase.Output) ||
		lookup.RequestID == uuid.Nil || lookup.RequestID != cardProvenance.RequestID ||
		lookup.CacheKey != cardProvenance.CacheKey || lookup.CacheKey != "artist-lookup:"+lookup.Artist ||
		browse.RequestID == uuid.Nil || browse.RequestID != catalogProvenance.RequestID ||
		browse.CacheKey != catalogProvenance.CacheKey || browse.CacheKey != "artist-discography:"+lookup.Artist ||
		card.Canonical == nil || card.Canonical.Scope.ProviderSourceID != source.SourceID ||
		card.Canonical.Scope.ConfigurationIdentity != source.Identity || len(card.Canonical.Entities) != 1 ||
		len(card.Canonical.Discographies) != 0 || card.Canonical.Entities[0] != browse.ArtistRef ||
		browse.ArtistRef.Kind != "artist" || browse.ArtistRef.MBID != lookup.Artist ||
		browse.ArtistRef.Absent || browse.ArtistRef.ContentRevision <= 0 ||
		musicbrainz.ValidateLookupPayload("artist", lookup.Artist, card.Payload) != nil ||
		!validMatchingDiscographySnapshot(snapshot) || snapshot.ContentRevision <= 0 ||
		snapshot.Key.ProviderSourceID != source.SourceID || snapshot.Key.ConfigurationIdentity != source.Identity ||
		snapshot.Key.ArtistMBID != lookup.Artist || len(snapshot.ReleaseKeys) != 0 {
		return MatchingCanonicalDependencies{}, false
	}
	deps := MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope: card.Canonical.Scope, Entities: []MatchingCanonicalEntityRef{browse.ArtistRef},
		Discographies: []MatchingCanonicalDiscographyRef{{ArtistMBID: lookup.Artist, ContentRevision: snapshot.ContentRevision}}}
	if !canonicalDependenciesValid(*card.Canonical) || !canonicalDependenciesValid(deps) {
		return MatchingCanonicalDependencies{}, false
	}
	return deps, true
}

func validateCanonicalArtistNotFit(ctx context.Context, tx bun.Tx, runID uuid.UUID, intent MatchingAcquisitionIntent, previous MatchingAcquisitionPhase, provenance matchingAcquisitionResponseProvenance, searchPayload json.RawMessage, source matchingAcquisitionSourceFence) (*MatchingCanonicalDependencies, *matchingArtistCardReviewEvidence, error) {
	var cursor struct {
		Mode      string    `json:"canonical_mode"`
		Artist    string    `json:"artist_mbid"`
		RequestID uuid.UUID `json:"next_request_id"`
		CacheKey  string    `json:"next_cache_key"`
	}
	if json.Unmarshal(previous.Output, &cursor) != nil || cursor.Mode != "canonical_artist_v1" || !validCanonicalID(cursor.Artist) ||
		cursor.RequestID == uuid.Nil || cursor.RequestID != provenance.RequestID || cursor.CacheKey != provenance.CacheKey ||
		cursor.CacheKey != "artist-lookup:"+cursor.Artist || !responseIsTopArtist(searchPayload, previous.Output) {
		return nil, nil, fmt.Errorf("park matching acquisition: artist card does not match the top search identity")
	}
	receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance)
	if err != nil || receipt.Kind != "provider_artist_lookup" || receipt.Canonical == nil {
		return nil, nil, fmt.Errorf("park matching acquisition: accepted artist card is unavailable")
	}
	deps := receipt.Canonical
	if deps.Scope.ProviderSourceID != source.SourceID || deps.Scope.ConfigurationIdentity != source.Identity ||
		len(deps.Entities) != 1 || len(deps.Discographies) != 0 || deps.Entities[0].Kind != "artist" ||
		deps.Entities[0].MBID != cursor.Artist || deps.Entities[0].Absent || deps.Entities[0].ContentRevision <= 0 ||
		musicbrainz.ValidateLookupPayload("artist", cursor.Artist, receipt.Payload) != nil {
		return nil, nil, fmt.Errorf("park matching acquisition: artist card canonical proof is invalid")
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
		return nil, nil, fmt.Errorf("park matching acquisition: artist card revision changed: %w", err)
	}
	var artist struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(receipt.Payload, &artist) != nil || strings.TrimSpace(artist.Name) == "" || len(intent.CapturedMembers) == 0 {
		return nil, nil, fmt.Errorf("park matching acquisition: artist card or metadata capture is invalid")
	}
	fit, available, err := MatchingCapturedArtistFit(intent.CapturedMembers, artist.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("park matching acquisition: evaluate artist card fit: %w", err)
	}
	if available && fit >= 0.70 {
		return nil, nil, fmt.Errorf("park matching acquisition: artist card satisfies fit policy")
	}
	return deps, &matchingArtistCardReviewEvidence{Provenance: provenance, Payload: receipt.Payload}, nil
}
