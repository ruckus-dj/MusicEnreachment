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
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

const matchingAcquisitionArtistRecovery = "artist_recovery"

// MatchingRecoveryResult is the bounded shortlist and evidence produced by
// the provider-queue delivery. It is not a matching decision.
type MatchingRecoveryResult struct {
	ReleaseIDs   []string
	Evidence     json.RawMessage
	Dependencies MatchingCanonicalDependencies
}

type matchingArtistRecoveryArgs struct {
	OperationID     uuid.UUID `json:"operation_id"`
	RecoveryVersion int       `json:"recovery_version"`
}

func (matchingArtistRecoveryArgs) Kind() string { return (MatchingEvaluationWakeArgs{}).Kind() }

type emptyArtistRecovery struct {
	client RiverInserter
	result *MatchingRecoveryResult
}

// RouteEmptyArtistRecovery replaces the initial empty search delivery or
// settles its provider-queue continuation under the same acquisition fences.
func (repository *SetupManagerRepository) RouteEmptyArtistRecovery(
	ctx context.Context,
	client RiverInserter,
	runID uuid.UUID,
	attempt int,
	jobID int64,
	claim MatchingDeliveryClaim,
	revision int64,
	phase MatchingAcquisitionPhase,
	result *MatchingRecoveryResult,
) (bool, error) {
	if client == nil {
		return false, errors.New("route empty artist recovery: River client is required")
	}
	return repository.parkMatchingAcquisition(ctx, runID, attempt, jobID, claim, revision, phase,
		&emptyArtistRecovery{client: client, result: result})
}

// MatchingRecoverySource resolves only the MusicBrainz source still bound to
// the run's saved configuration. The settlement transaction checks it again.
func (repository *SetupManagerRepository) MatchingRecoverySource(ctx context.Context, runID uuid.UUID) (AutomaticFallbackProviderSource, error) {
	return readMatchingRecoverySource(ctx, repository.db, runID)
}

func readMatchingRecoverySource(ctx context.Context, db bun.IDB, runID uuid.UUID) (AutomaticFallbackProviderSource, error) {
	var source AutomaticFallbackProviderSource
	err := db.NewRaw(`SELECT source.id,source.provider_id,source.endpoint,run.provider_configuration_identity
		FROM matching_run run
		JOIN provider_source source ON source.id=run.provider_source_id
			AND source.configuration_identity=run.provider_configuration_identity
		JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
		JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
			AND config.setting_value=run.provider_configuration_identity
		WHERE run.id=? AND run.fence_version=2 AND run.quiesced_at IS NULL`, runID).
		Scan(ctx, &source.ID, &source.ProviderID, &source.Endpoint, &source.ConfigurationIdentity)
	if errors.Is(err, sql.ErrNoRows) {
		return AutomaticFallbackProviderSource{}, ErrIncomingMatchConflict
	}
	if err != nil {
		return AutomaticFallbackProviderSource{}, fmt.Errorf("read matching recovery source: %w", err)
	}
	return source, nil
}

// route returns handled=false only when the verified provider delivery should
// finish on the ordinary manual-review path with recovery evidence attached.
func (recovery emptyArtistRecovery) route(
	ctx context.Context, tx bun.Tx, operation *Operation, jobID int64, claim MatchingDeliveryClaim,
	phase *MatchingAcquisitionPhase, fence matchingAcquisitionSourceFence, target MatchingTarget,
	initial matchingAcquisitionResponseProvenance,
) (handled, changed bool, err error) {
	source, err := readMatchingRecoverySource(ctx, tx, operation.ID)
	if err != nil {
		return true, false, err
	}
	if source.ID != fence.SourceID || source.ProviderID != fence.ProviderID ||
		source.ConfigurationIdentity != fence.Identity || source.Endpoint != fence.Endpoint {
		return true, false, ErrIncomingMatchConflict
	}
	opts := MusicBrainzFetchOpts(source.Endpoint, nil)
	args := matchingArtistRecoveryArgs{OperationID: operation.ID, RecoveryVersion: policy.RecoveryPlanVersion}
	queue := MatchingLocalQueue
	var currentArgs any = MatchingEvaluationWakeArgs{OperationID: operation.ID}
	if recovery.result != nil {
		queue, currentArgs = opts.Queue, args
	}
	encodedArgs, err := json.Marshal(currentArgs)
	if err != nil {
		return true, false, fmt.Errorf("encode matching recovery delivery identity: %w", err)
	}
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM river_job
		WHERE id=? AND kind=? AND queue=? AND args=?::jsonb AND state='running' AND attempt=?)`,
		jobID, args.Kind(), queue, string(encodedArgs), claim.RiverAttempt).Scan(ctx, &current); err != nil {
		return true, false, fmt.Errorf("check matching recovery delivery: %w", err)
	}
	if !current {
		return true, false, nil
	}

	now := time.Now().UTC()
	if recovery.result == nil {
		opts, err = scheduledMusicBrainzOpts(ctx, tx, operation.ID, opts)
		if err != nil {
			return true, false, err
		}
		err = replaceCurrentArtistDelivery(ctx, tx, recovery.client, operation, jobID, args, opts,
			"queued", "evaluation_queued", now)
		return true, err == nil, err
	}
	result := recovery.result
	if err := attachMatchingRecoveryEvidence(phase, result, initial); err != nil {
		return true, false, err
	}
	if err := validateMatchingRecoveryShortlist(ctx, tx, source, result); err != nil {
		return true, false, err
	}
	if len(result.ReleaseIDs) == 0 {
		return false, false, nil
	}

	// Keep the initial request-owned receipt on the evidence phase. Recovery
	// response fingerprints are evidence, not matching_artist_response rows.
	outcome := *phase
	outcome.Phase = matchingAcquisitionArtistRecovery
	if err := appendArtistAcquisitionOutcome(ctx, tx, operation.ID, "admitted", outcome); err != nil {
		return true, false, err
	}
	selection := currentArtistSelection{
		ReleaseIDs:            result.ReleaseIDs,
		RecoveryVersion:       args.RecoveryVersion,
		RecoveryDependencies:  &result.Dependencies,
		RecoveryGroupRevision: target.Revision,
	}
	if err := appendCurrentArtistDeliveryPhase(ctx, tx, operation.ID, outcome.Phase, outcome.Revision,
		selection, currentArtistWait{}); err != nil {
		return true, false, err
	}
	err = replaceCurrentArtistDelivery(ctx, tx, recovery.client, operation, jobID,
		CurrentArtistCalculationJobArgs{OperationID: operation.ID}, nil, "queued", "evaluation_queued", now)
	return true, err == nil, err
}

func attachMatchingRecoveryEvidence(
	phase *MatchingAcquisitionPhase, result *MatchingRecoveryResult, initial matchingAcquisitionResponseProvenance,
) error {
	var evidence struct {
		Version   int                      `json:"version"`
		Shortlist []string                 `json:"shortlist"`
		Truncated bool                     `json:"truncated"`
		Receipts  []policy.RecoveryReceipt `json:"receipts"`
	}
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || evidence.Version != policy.RecoveryPlanVersion {
		return errors.New("matching recovery evidence does not match the plan version")
	}
	for i, receipt := range evidence.Receipts {
		if !receipt.Valid(i == 0) {
			return errors.New("invalid matching recovery receipt")
		}
	}
	if evidence.Truncated && len(result.ReleaseIDs) != 0 ||
		!evidence.Truncated && !slices.Equal(evidence.Shortlist, result.ReleaseIDs) {
		return errors.New("matching recovery evidence does not match the shortlist")
	}
	if len(evidence.Receipts) < 2 {
		return errors.New("matching recovery evidence is missing search receipts")
	} else if receipt := evidence.Receipts[0]; receipt.Stage != "initial" ||
		receipt.Key != initial.CacheKey || receipt.Digest != initial.PayloadSHA {
		return errors.New("matching recovery evidence does not match the initial receipt")
	}
	var output map[string]json.RawMessage
	if err := json.Unmarshal(phase.Output, &output); err != nil {
		return fmt.Errorf("read matching recovery phase output: %w", err)
	}
	output["recovery"] = result.Evidence
	encoded, err := json.Marshal(output)
	if err != nil {
		return fmt.Errorf("encode matching recovery phase output: %w", err)
	}
	phase.Output = encoded
	return nil
}

func validateMatchingRecoveryShortlist(
	ctx context.Context, tx bun.Tx, source AutomaticFallbackProviderSource, result *MatchingRecoveryResult,
) error {
	ids := result.ReleaseIDs
	if len(ids) > MatchingReleaseShortlistLimit || !slices.IsSorted(ids) {
		return errors.New("invalid matching recovery shortlist size or order")
	}
	for i, id := range ids {
		if !validCanonicalID(id) || i > 0 && id == ids[i-1] {
			return errors.New("invalid matching recovery shortlist identity")
		}
	}
	deps := result.Dependencies
	scope := MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
	if deps.Scope != scope {
		return ErrMatchingCanonicalDependenciesStale
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, deps); err != nil {
		return fmt.Errorf("validate matching recovery dependencies: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	present := make(map[MatchingCanonicalKey]bool, len(deps.Entities))
	for _, ref := range deps.Entities {
		present[MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}] = !ref.Absent
	}
	for _, id := range ids {
		if !present[MatchingCanonicalKey{Kind: "release", MBID: id}] {
			return fmt.Errorf("matching recovery release dependency missing: %w", ErrMatchingCanonicalDependenciesStale)
		}
	}
	snapshot, err := readCurrentArtistMatchingProjection(ctx, tx, ProviderSource{
		ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
	}, ids)
	if err != nil {
		return fmt.Errorf("read matching recovery projection: %w", err)
	}
	recordingIDs, err := MatchingRequiredRecordingIDs(snapshot.Releases)
	if err != nil {
		return err
	}
	for _, id := range recordingIDs {
		if !present[MatchingCanonicalKey{Kind: "recording", MBID: id}] {
			return fmt.Errorf("matching recovery recording dependency missing: %w", ErrMatchingCanonicalDependenciesStale)
		}
	}
	return nil
}
