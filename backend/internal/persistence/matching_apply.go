package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/matchingpolicy"
	"github.com/uptrace/bun"
)

var ErrMatchingManualProtection = errors.New("matching apply blocked by manual protection")

// ApplyCurrentMatchingEvaluation materializes only the persisted, unique
// evaluation decision for groupID. Evaluation evidence and all current source
// and provider fences are re-read and locked in the same transaction as writes.
func (repository *IncomingMatchCandidateRepository) ApplyCurrentMatchingEvaluation(ctx context.Context, groupID uuid.UUID, expectedEvaluationRevision string) error {
	if groupID == uuid.Nil || expectedEvaluationRevision == "" {
		return fmt.Errorf("apply matching evaluation: group and evaluation revision are required")
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Publication reconciliation intents are written by this transaction, so
		// the output admission gate precedes every domain lock.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("apply matching evaluation: lock output admission gate: %w", err)
		}
		if err := lockMatchingApplySources(ctx, tx, groupID, expectedEvaluationRevision); err != nil {
			return err
		}
		return repository.applyCurrentMatchingEvaluationTx(ctx, tx, groupID, expectedEvaluationRevision)
	})
	return matchingWriteConflict(err)
}

// A split mutates the shared grouping projection. Decide its lock strength
// before taking any grouping lock; upgrading later can deadlock two applies.
// The evaluation revision is checked again by the apply itself.
func lockMatchingApplySources(ctx context.Context, tx bun.Tx, groupID uuid.UUID, revision string) error {
	header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	split := false
	if err == nil && header.EvaluationRevision == revision && currentMatchingApplyMode(header.ResultKind) {
		decision, _, err := currentAutomaticApplyDecision(header)
		split = err == nil && decision.SplitLeftovers
	}
	return lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, split)
}

func (repository *IncomingMatchCandidateRepository) applyCurrentMatchingEvaluationTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID, expectedEvaluationRevision string) error {
	header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		return fmt.Errorf("apply matching evaluation: read evaluation: %w", err)
	}
	if header.EvaluationRevision != expectedEvaluationRevision {
		reviewOnly, _ := matchingProviderRefreshReviewOnly(header.EvaluationEvidence)
		return matchConflict("apply_evaluation_revision", slog.String("expected_revision", expectedEvaluationRevision),
			slog.String("observed_revision", header.EvaluationRevision), slog.Time("observed_evaluated_at", header.EvaluatedAt),
			slog.Bool("provider_refresh_review", reviewOnly))
	}
	if header.ResultKind == MatchingArtistCurrentResultKind || header.ResultKind == MatchingFallbackCurrentResultKind {
		return repository.applyArtistCurrentEvaluationTx(ctx, tx, header)
	}
	reviewOnly, err := matchingProviderRefreshReviewOnly(header.EvaluationEvidence)
	if err != nil {
		return fmt.Errorf("apply matching evaluation: %w", err)
	}
	if reviewOnly {
		// The provider-refresh review path keeps automatic authority for display
		// and audit, but explicitly revokes the authority to materialize it.
		return fmt.Errorf("apply matching evaluation: provider refresh review requires explicit review: %w", ErrIncomingMatchConflict)
	}
	var fence IncomingMatchProviderFence
	if err := json.Unmarshal(header.ProviderFences, &fence); err != nil {
		return fmt.Errorf("apply matching evaluation: decode provider fences: %w", err)
	}
	if fence.ProviderID != header.ProviderID || fence.ProviderSourceID != header.ProviderSourceID || fence.ConfigurationIdentity != header.ProviderConfigurationIdentity || fence.Namespace != header.ProviderNamespace || fence.Endpoint != header.ProviderEndpoint || fence.CacheKey != header.CacheKey || !equalOptionalString(fence.CacheRevision, header.CacheRevision) || fence.AcceptedProjectionRevision != header.ProviderSnapshotRevision {
		return ErrIncomingMatchConflict
	}
	group := IncomingMatchGroupEvaluation{GroupID: groupID, GroupRevision: header.GroupRevision, Evidence: header.EvaluationEvidence, CanonicalDependencies: header.CanonicalDependencies}
	if err := tx.NewRaw(`SELECT file_member_id, work_id, source_sha256 FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`, groupID).Scan(ctx, &group.Members); err != nil {
		return fmt.Errorf("apply matching evaluation: read evaluated members: %w", err)
	}
	if len(group.Members) == 0 {
		return ErrIncomingMatchConflict
	}
	var capturedMetadata map[uuid.UUID]capturedMatchingSourceMetadata
	if header.TargetRunID != uuid.Nil {
		var exists bool
		var captureErr error
		capturedMetadata, exists, captureErr = loadMatchingCapturedMetadataResults(ctx, tx, header.TargetRunID)
		if captureErr != nil {
			return captureErr
		}
		if exists {
			for _, member := range group.Members {
				if _, ok := capturedMetadata[member.FileMemberID]; !ok {
					return ErrIncomingMatchConflict
				}
			}
		}
	}
	evaluation := IncomingMatchEvaluation{
		ExpectedGroupsRevision: header.GroupsRevision, ExpectedGroupingEpoch: header.GroupingEpoch,
		PolicyVersion: header.PolicyVersion, Provider: fence, Groups: []IncomingMatchGroupEvaluation{group},
	}
	if header.FenceVersion == 2 {
		if header.TargetRunID == uuid.Nil || len(header.TargetCapture) == 0 || len(header.TargetCaptureDigest) != 32 {
			return ErrIncomingMatchConflict
		}
		evaluation.TargetFenceVersion = 2
		evaluation.TargetRunID = header.TargetRunID
		evaluation.TargetCapture = append(json.RawMessage(nil), header.TargetCapture...)
		evaluation.TargetCaptureDigest = hex.EncodeToString(header.TargetCaptureDigest)
	} else if header.FenceVersion != 1 || header.TargetRunID != uuid.Nil || len(header.TargetCapture) != 0 || len(header.TargetCaptureDigest) != 0 {
		return ErrIncomingMatchConflict
	}
	if err := lockAndValidateMatchingPrelude(ctx, tx, evaluation, "apply matching evaluation"); err != nil {
		return err
	}
	activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
	if err != nil {
		return fmt.Errorf("apply matching evaluation: read target activity: %w", err)
	}
	memberIDs := make([]uuid.UUID, 0, len(group.Members))
	for _, member := range group.Members {
		memberIDs = append(memberIDs, member.FileMemberID)
	}
	if err := requireActiveIncomingMembers(activity, memberIDs); err != nil {
		return fmt.Errorf("apply matching evaluation: %w", ErrIncomingMatchConflict)
	}
	if header.MatchingAuthorityMode != "automatic" {
		return fmt.Errorf("apply matching evaluation: persisted evaluation authority is not automatic: %w", ErrIncomingMatchConflict)
	}
	currentAuthorityRevision, err := requireAutomaticMatchingAuthority(ctx, tx, groupID)
	if err != nil {
		return fmt.Errorf("apply matching evaluation: group authority is not automatic: %w", err)
	}
	if currentAuthorityRevision != header.MatchingAuthorityRevision {
		return ErrIncomingMatchConflict
	}
	if err := rejectManualOnlyMatchingEvaluation(header.EvaluationEvidence); err != nil {
		return err
	}
	decision, err := decodePersistedMatchingDecision(header.EvaluationEvidence)
	if err != nil {
		return err
	}
	if decision.GroupID != groupID || decision.PolicyVersion != header.PolicyVersion || decision.Outcome != "unique" || decision.SelectedRelease == nil {
		return fmt.Errorf("apply matching evaluation: persisted decision is not uniquely applicable")
	}
	if header.CanonicalReviewStale {
		return ErrIncomingMatchConflict
	}
	if err := lockAndValidateSealedMatchingProvider(ctx, tx, evaluation); err != nil {
		if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
			return fmt.Errorf("apply matching evaluation: canonical evidence changed: %w: %w", ErrIncomingMatchConflict, err)
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+groupID.String()); err != nil {
		return fmt.Errorf("apply matching evaluation: lock evaluation: %w", err)
	}
	var lockedHeader IncomingMatchEvaluationHeader
	if err := tx.NewRaw(`SELECT evaluation_revision,provider_source_id,provider_configuration_identity,canonical_dependencies,canonical_review_stale FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, groupID).Scan(ctx, &lockedHeader); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		return fmt.Errorf("apply matching evaluation: read locked revision: %w", err)
	}
	if lockedHeader.EvaluationRevision != expectedEvaluationRevision {
		return matchConflict("apply_locked_evaluation_revision", slog.String("expected_revision", expectedEvaluationRevision),
			slog.String("observed_revision", lockedHeader.EvaluationRevision))
	}
	if !reflect.DeepEqual(header.CanonicalDependencies, lockedHeader.CanonicalDependencies) {
		return ErrIncomingMatchConflict
	}
	if err := validateMatchingApplyCanonicalTx(ctx, tx, lockedHeader); err != nil {
		return err
	}
	if decision.SplitLeftovers {
		return ErrIncomingMatchConflict
	}
	bindings := make(matchingBindingChanges)
	positions, err := applyPersistedMatchingDecision(ctx, tx, repository.riverInserter, group, decision, fence, header.PolicyVersion, bindings, capturedMetadata)
	if err != nil {
		return err
	}
	if err := requestMatchingApplyPublicationReconciliation(ctx, tx, evaluation.TargetRunID, positions); err != nil {
		return err
	}
	return bindings.request(ctx, tx, positions)
}

// Legacy evaluations have no canonical witness. A non-nil witness is always
// validated, and a persisted stale marker revokes materialization independently.
func validateMatchingApplyCanonicalTx(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader) error {
	if header.CanonicalReviewStale {
		return ErrIncomingMatchConflict
	}
	if header.CanonicalDependencies == nil {
		return nil
	}
	if !canonicalDependenciesValid(*header.CanonicalDependencies) ||
		header.CanonicalDependencies.Scope.ProviderSourceID != header.ProviderSourceID || header.CanonicalDependencies.Scope.ConfigurationIdentity != header.ProviderConfigurationIdentity {
		return ErrIncomingMatchConflict
	}
	if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *header.CanonicalDependencies); err != nil {
		if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
			return fmt.Errorf("matching canonical dependencies changed: %w: %w", ErrIncomingMatchConflict, err)
		}
		return err
	}
	return nil
}

// Durable provider-backed moves cannot create new MusicBrainz links from a
// legacy evaluation. Receipt replay and read-only previews remain unaffected.
func requireMusicBrainzCanonicalWitness(ctx context.Context, tx bun.Tx, providerID uuid.UUID, deps *MatchingCanonicalDependencies) error {
	if deps != nil {
		return nil
	}
	var code string
	if err := tx.NewRaw(`SELECT code FROM provider WHERE id=?`, providerID).Scan(ctx, &code); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		return fmt.Errorf("read matching provider: %w", err)
	}
	if code == "musicbrainz" {
		return fmt.Errorf("matching canonical witness is required: %w", ErrIncomingMatchConflict)
	}
	return nil
}

// rejectManualOnlyMatchingEvaluation protects the automatic apply entry point
// from evaluations that carry explicit manual-review authority. Keep this
// independent of the solver decision: a uniquely solved diagnostic result is
// still not authorization to apply a manually selected release.
func rejectManualOnlyMatchingEvaluation(evidence json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(evidence, &envelope); err != nil {
		return fmt.Errorf("apply matching evaluation: persisted evidence is invalid")
	}
	raw, exists := envelope["manual_authority"]
	if !exists {
		return nil
	}
	var authority struct {
		Version             int       `json:"version"`
		ExecutionMode       string    `json:"execution_mode"`
		SelectedReleaseMBID uuid.UUID `json:"selected_release_mbid"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&authority); err != nil || authority.Version != 1 || authority.ExecutionMode != "manual_review" || authority.SelectedReleaseMBID == uuid.Nil {
		return fmt.Errorf("apply matching evaluation: manual authority is invalid")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("apply matching evaluation: trailing manual authority data")
	}
	return fmt.Errorf("apply matching evaluation: manual-review evaluations cannot be applied automatically")
}

// ApplyMatchingOperation applies one immutable automatic group intent and
// settles the child operation with its receipt in the same transaction.
func (repository *SetupManagerRepository) ApplyMatchingOperation(ctx context.Context, operationID uuid.UUID, riverJobID int64, executionEpoch int64) (bool, error) {
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("apply matching operation: lock output admission gate: %w", err)
		}
		var observed Operation
		if err := tx.NewSelect().Model(&observed).Where("id = ?", operationID).Scan(ctx); err != nil {
			return err
		}
		if !matchingApplyOwnsDelivery(&observed, riverJobID, executionEpoch) {
			return nil
		}
		intent, err := decodeCurrentArtistApplyIntent(observed.InputSnapshot, operationID)
		if err != nil {
			return err
		}
		if err := lockMatchingApplySources(ctx, tx, intent.GroupID, intent.EvaluationRevision); err != nil {
			return err
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if !matchingApplyOwnsDelivery(operation, riverJobID, executionEpoch) || !bytes.Equal(observed.InputSnapshot, operation.InputSnapshot) {
			return nil
		}
		changed, err = repository.applyCurrentArtistOperationTx(ctx, tx, operation, riverJobID)
		return err
	})
	return changed, err
}

func matchingApplyOwnsDelivery(operation *Operation, riverJobID, executionEpoch int64) bool {
	return operation.Kind == MatchingApplyOperationKind && operation.RiverJobID != nil && *operation.RiverJobID == riverJobID &&
		operation.ProviderExecutionEpoch == executionEpoch && operation.ProviderDeliveryClaimedAt != nil &&
		!operation.ProviderDeliveryClaimedAt.Before(time.Now().UTC().Add(-5*time.Minute)) &&
		(operation.State == "queued" || operation.State == "running")
}

type persistedMatchingDecision struct {
	Version         int       `json:"version"`
	GroupID         uuid.UUID `json:"group_id"`
	PolicyVersion   string    `json:"policy_version"`
	Outcome         string    `json:"outcome"`
	SelectedRelease *struct {
		ProviderReleaseID  uuid.UUID `json:"provider_release_id"`
		ProviderReleaseKey string    `json:"provider_release_key"`
	} `json:"selected_release,omitempty"`
	Assignments    []FrozenMatchingAssignment `json:"assignments"`
	SplitLeftovers bool                       `json:"split_leftovers,omitempty"`
}

type persistedMatchingOutcome struct {
	Version         int             `json:"version"`
	GroupID         uuid.UUID       `json:"group_id"`
	PolicyVersion   string          `json:"policy_version"`
	Outcome         string          `json:"outcome"`
	SelectedRelease json.RawMessage `json:"selected_release,omitempty"`
	Assignments     json.RawMessage `json:"assignments"`
	SplitLeftovers  bool            `json:"split_leftovers,omitempty"`
}

func decodeMatchingApplyOutcome(evidence json.RawMessage) (persistedMatchingOutcome, error) {
	var envelope struct {
		Decision json.RawMessage `json:"evaluation_decision"`
	}
	if err := json.Unmarshal(evidence, &envelope); err != nil || len(envelope.Decision) == 0 {
		return persistedMatchingOutcome{}, fmt.Errorf("apply matching evaluation: persisted decision is missing or invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Decision))
	decoder.DisallowUnknownFields()
	var outcome persistedMatchingOutcome
	if err := decoder.Decode(&outcome); err != nil {
		return persistedMatchingOutcome{}, fmt.Errorf("apply matching evaluation: decode persisted outcome: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return persistedMatchingOutcome{}, fmt.Errorf("apply matching evaluation: trailing decision data")
	}
	if outcome.Version != 1 || outcome.GroupID == uuid.Nil || !matchingpolicy.Supported(outcome.PolicyVersion) {
		return persistedMatchingOutcome{}, fmt.Errorf("apply matching evaluation: persisted outcome identity is invalid")
	}
	switch outcome.Outcome {
	case "unique", "tie", "infeasible", "review":
		return outcome, nil
	default:
		return persistedMatchingOutcome{}, fmt.Errorf("apply matching evaluation: persisted outcome is unsupported")
	}
}

func decodePersistedMatchingDecision(evidence json.RawMessage) (persistedMatchingDecision, error) {
	var envelope struct {
		Decision json.RawMessage `json:"evaluation_decision"`
	}
	if err := json.Unmarshal(evidence, &envelope); err != nil || len(envelope.Decision) == 0 {
		return persistedMatchingDecision{}, fmt.Errorf("apply matching evaluation: persisted decision is missing or invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Decision))
	decoder.DisallowUnknownFields()
	var decision persistedMatchingDecision
	if err := decoder.Decode(&decision); err != nil {
		return persistedMatchingDecision{}, fmt.Errorf("apply matching evaluation: decode persisted decision: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return persistedMatchingDecision{}, fmt.Errorf("apply matching evaluation: trailing decision data")
	}
	if decision.Version != 1 || decision.GroupID == uuid.Nil || !matchingpolicy.Supported(decision.PolicyVersion) || decision.Outcome != "unique" || decision.SelectedRelease == nil || decision.SelectedRelease.ProviderReleaseID == uuid.Nil || decision.SelectedRelease.ProviderReleaseKey == "" || len(decision.Assignments) == 0 {
		return persistedMatchingDecision{}, fmt.Errorf("apply matching evaluation: persisted decision is not a valid unique assignment")
	}
	seen := make(map[uuid.UUID]bool, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		if assignment.FileMemberID == uuid.Nil || assignment.ProviderTrackID == uuid.Nil || assignment.Medium < 1 || assignment.Position < 1 || seen[assignment.FileMemberID] {
			return persistedMatchingDecision{}, fmt.Errorf("apply matching evaluation: persisted assignment is invalid")
		}
		seen[assignment.FileMemberID] = true
	}
	return decision, nil
}

// applyPersistedMatchingDecision materializes one persisted unique decision and
// returns the release positions whose publication inputs it changed.
func applyPersistedMatchingDecision(ctx context.Context, tx bun.Tx, client RiverInserter, group IncomingMatchGroupEvaluation, decision persistedMatchingDecision, fence IncomingMatchProviderFence, policy string, bindings matchingBindingChanges, capturedMetadata ...map[uuid.UUID]capturedMatchingSourceMetadata) ([]uuid.UUID, error) {
	return materializeMatchingDecision(ctx, tx, client, group, decision, fence, policy, nil, func(member IncomingMatchMemberFence, _, localTrackID uuid.UUID, _, _ int, _ bool) error {
		return attachMatchingDecisionSources(ctx, tx, member, localTrackID, policy, capturedMetadata)
	}, bindings, false)
}

type matchingPositionMaterialized func(member IncomingMatchMemberFence, releaseID, trackID uuid.UUID, medium, position int, trackCreated bool) error

func materializeMatchingDecision(ctx context.Context, tx bun.Tx, client RiverInserter, group IncomingMatchGroupEvaluation, decision persistedMatchingDecision, fence IncomingMatchProviderFence, policy string, onRelease func(uuid.UUID, bool) error, onPosition matchingPositionMaterialized, bindings matchingBindingChanges, snapshotBindings bool) ([]uuid.UUID, error) {
	authority := materializationAuthority{method: "automatic", policyVersion: &policy, bindings: bindings, snapshotBindings: snapshotBindings}
	if len(decision.Assignments) != len(group.Members) {
		return nil, fmt.Errorf("apply matching evaluation: assignments do not cover every group member")
	}
	selectedReleaseEvaluated := false
	for _, key := range fence.ReleaseKeys {
		if key == decision.SelectedRelease.ProviderReleaseKey {
			selectedReleaseEvaluated = true
			break
		}
	}
	if !selectedReleaseEvaluated {
		return nil, ErrIncomingMatchConflict
	}
	var releaseTitle, releaseKey string
	var releaseFields, releaseEvidence string
	var releaseID uuid.UUID
	if err := tx.NewRaw(`SELECT e.name, r.id, r.provider_key, e.fields, e.field_evidence FROM provider_release r JOIN provider_source_entity e ON e.provider_id=r.provider_id AND e.provider_key=r.provider_key
		WHERE r.provider_id=? AND r.id=? AND e.provider_source_id=? AND e.entity_kind='release' AND e.complete=true`, fence.ProviderID, decision.SelectedRelease.ProviderReleaseID, fence.ProviderSourceID).Scan(ctx, &releaseTitle, &releaseID, &releaseKey, &releaseFields, &releaseEvidence); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrIncomingMatchConflict
		}
		return nil, fmt.Errorf("apply matching evaluation: read selected release: %w", err)
	}
	if releaseID != decision.SelectedRelease.ProviderReleaseID {
		return nil, ErrIncomingMatchConflict
	}
	if releaseKey != decision.SelectedRelease.ProviderReleaseKey {
		return nil, ErrIncomingMatchConflict
	}
	var releaseFieldEvidence map[string]ProviderFieldEvidence
	if len(releaseEvidence) != 0 {
		if err := json.Unmarshal([]byte(releaseEvidence), &releaseFieldEvidence); err != nil {
			return nil, fmt.Errorf("apply matching evaluation: decode release field evidence: %w", err)
		}
	}
	localReleaseID, releaseCreated, err := ensureLocalRelease(ctx, tx, fence.ProviderID, releaseID, releaseTitle, authority)
	if err != nil {
		return nil, err
	}
	if onRelease != nil {
		if err := onRelease(localReleaseID, releaseCreated); err != nil {
			return nil, err
		}
	}
	if releaseCreated {
		if err := writeAutomaticMetadata(ctx, tx, "local_release", localReleaseID, "title", releaseKey, fence.ProviderSourceID, fence.ProviderID, fence.AcceptedProjectionRevision, json.RawMessage(releaseEvidence)); err != nil {
			return nil, err
		}
		credits, err := acceptedReleaseArtistCredits(ctx, tx, fence.ProviderID, fence.ProviderSourceID, releaseID)
		if err != nil {
			return nil, err
		}
		if err := materializeMatchingArtistCredits(ctx, tx, fence.ProviderID, fence.ProviderSourceID, localReleaseID, "release_artist", credits, policy, fence.AcceptedProjectionRevision, false, bindings); err != nil {
			return nil, err
		}
	} else {
		credits, err := acceptedReleaseArtistCredits(ctx, tx, fence.ProviderID, fence.ProviderSourceID, releaseID)
		if err != nil {
			return nil, err
		}
		if err := reactivateProviderArtistCredits(ctx, tx, fence.ProviderID, credits); err != nil {
			return nil, fmt.Errorf("apply matching evaluation: reactivate retained release artists: %w", err)
		}
	}
	memberByID := make(map[uuid.UUID]IncomingMatchMemberFence, len(group.Members))
	for _, member := range group.Members {
		memberByID[member.FileMemberID] = member
	}
	localTrackIDs := make([]uuid.UUID, 0, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		member, ok := memberByID[assignment.FileMemberID]
		if !ok {
			return nil, fmt.Errorf("apply matching evaluation: assignment references a non-member")
		}
		var providerTrack, providerRecording uuid.UUID
		var medium, position int
		var displayedNumber string
		var trackAuthority int
		var trackFetchOrder int64
		var recordingTitle string
		var recordingEvidence string
		if err := tx.NewRaw(`SELECT t.id, t.recording_id, st.medium, st.position, st.displayed_number, st.authority, st.fetch_order, COALESCE(NULLIF(e.name,''), e.fields->>'title',''), e.field_evidence
			FROM provider_release_track t JOIN provider_source_release_track st ON st.provider_id=t.provider_id AND st.track_id=t.id
			LEFT JOIN provider_source_entity e ON e.provider_source_id=st.provider_source_id AND e.provider_id=t.provider_id AND e.entity_kind='recording' AND e.provider_key=(SELECT provider_key FROM provider_recording WHERE id=t.recording_id AND provider_id=t.provider_id)
				WHERE t.id=? AND t.provider_id=? AND st.release_id=? AND st.present=true AND st.provider_source_id=?`, assignment.ProviderTrackID, fence.ProviderID, releaseID, fence.ProviderSourceID).Scan(ctx, &providerTrack, &providerRecording, &medium, &position, &displayedNumber, &trackAuthority, &trackFetchOrder, &recordingTitle, &recordingEvidence); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrIncomingMatchConflict
			}
			return nil, fmt.Errorf("apply matching evaluation: read assigned track: %w", err)
		}
		if medium+1 != assignment.Medium || position+1 != assignment.Position {
			return nil, ErrIncomingMatchConflict
		}
		recordingKey := recordingProviderKey(ctx, tx, fence.ProviderID, providerRecording)
		var releaseProjection map[string]json.RawMessage
		_ = json.Unmarshal([]byte(releaseFields), &releaseProjection)
		positionValues := matchingPositionValues{
			DisplayedNumber: displayedNumber,
			DurationMS:      acceptedReleaseTrackLength(json.RawMessage(releaseFields), releaseFieldEvidence, medium, position, recordingKey, trackAuthority, trackFetchOrder),
		}
		positionValues.MediumTitle, positionValues.MediumFormat = acceptedReleaseMediumValues(releaseProjection["media"], releaseFieldEvidence, medium, trackAuthority, trackFetchOrder)
		normalizedTrack, hasNormalized := acceptedNormalizedTrackRecord(releaseProjection["normalized_tracks"], medium, position, recordingKey)
		modern := hasNormalized && matchingHasEmbeddedRecording(normalizedTrack.Recording)
		direct := matchingDirectRecordingMarker(json.RawMessage(recordingEvidence))
		ownTitle := acceptedTrackTitle(json.RawMessage(releaseFields), medium, position, recordingKey)
		var embeddedTitle string
		var embeddedCredits []acceptedArtistCredit
		embeddedCreditsPresent := false
		if modern {
			if fields, ok := decodeFrozenRecordingObject(normalizedTrack.Recording); ok {
				embeddedTitle = jsonString(fields["title"])
				frozenCredits, present, decodeErr := decodeFrozenCredits(fields["artist-credit"])
				if decodeErr != nil {
					return nil, decodeErr
				}
				if present {
					embeddedCredits = acceptedCreditsFromFrozen(frozenCredits, "release", releaseKey, "normalized_tracks", releaseFieldEvidence["normalized_tracks"])
					embeddedCreditsPresent = true
				}
			}
		}
		// A pre-upgrade cache predates normalized_tracks[].recording. Its accepted
		// raw media can still prove the exact position and recording ID, so recover
		// position-scoped values from it. Never use an unmarked recording
		// projection for shared recording writes.
		var mediaTitle string
		var mediaCredits []acceptedArtistCredit
		mediaCreditsPresent := false
		if !modern && !direct {
			if fields, evidence, ok := acceptedEmbeddedMediaRecording(releaseProjection["media"], releaseFieldEvidence, medium, position, recordingKey, trackAuthority, trackFetchOrder); ok {
				mediaTitle = jsonString(fields["title"])
				frozenCredits, present, decodeErr := decodeFrozenCredits(fields["artist-credit"])
				if decodeErr != nil {
					return nil, decodeErr
				}
				if present {
					mediaCredits = acceptedCreditsFromFrozen(frozenCredits, "release", releaseKey, "media", evidence)
					mediaCreditsPresent = true
				}
			}
		}
		if !direct {
			recordingTitle, recordingEvidence = "", ""
		}
		trackTitle := ownTitle
		titleField, titleKey := "normalized_tracks", releaseKey
		titleEvidence := json.RawMessage(releaseEvidence)
		switch {
		case trackTitle != "":
		case recordingTitle != "":
			trackTitle = recordingTitle
			titleField, titleKey = "title", recordingKey
			titleEvidence = json.RawMessage(recordingEvidence)
		case embeddedTitle != "":
			trackTitle = embeddedTitle
		case mediaTitle != "":
			trackTitle = mediaTitle
			titleField = "media"
		}
		localTrackID, localRecordingID, recordingCreated, trackCreated, err := ensureLocalTrack(
			ctx, tx, fence.ProviderID, providerTrack, providerRecording, localReleaseID, medium, position, trackTitle, recordingTitle, positionValues, authority,
		)
		if err != nil {
			return nil, err
		}
		localTrackIDs = append(localTrackIDs, localTrackID)
		recordingCredits, err := acceptedRecordingArtistCredits(ctx, tx, fence.ProviderID, fence.ProviderSourceID, providerRecording)
		if err != nil {
			return nil, err
		}
		if !direct {
			recordingCredits = nil
		}
		if recordingCreated {
			if recordingTitle != "" || recordingEvidence != "" {
				if err := writeAutomaticMetadata(ctx, tx, "local_recording", localRecordingID, "title", recordingProviderKey(ctx, tx, fence.ProviderID, providerRecording), fence.ProviderSourceID, fence.ProviderID, fence.AcceptedProjectionRevision, json.RawMessage(recordingEvidence)); err != nil {
					return nil, err
				}
			}
			if err := materializeMatchingArtistCredits(ctx, tx, fence.ProviderID, fence.ProviderSourceID, localRecordingID, "recording_artist", recordingCredits, policy, fence.AcceptedProjectionRevision, false, bindings); err != nil {
				return nil, err
			}
		} else if err := reactivateProviderArtistCredits(ctx, tx, fence.ProviderID, recordingCredits); err != nil {
			return nil, fmt.Errorf("apply matching evaluation: reactivate retained recording artists: %w", err)
		}
		ownCredits, err := acceptedTrackArtistCredits(json.RawMessage(releaseFields), json.RawMessage(releaseEvidence), medium, position, recordingKey, releaseKey)
		if err != nil {
			return nil, err
		}
		credits := ownCredits
		trackCreditOverride := ownCredits != nil
		switch {
		case credits != nil:
		case direct && recordingCredits != nil:
			credits = recordingCredits
			trackCreditOverride = false
		case embeddedCreditsPresent:
			credits = embeddedCredits
			trackCreditOverride = true
		case mediaCreditsPresent:
			credits = mediaCredits
			trackCreditOverride = true
		}
		if trackCreated {
			if trackTitle != "" && len(titleEvidence) != 0 {
				if err := writeAutomaticMetadata(ctx, tx, "local_track", localTrackID, titleField, titleKey, fence.ProviderSourceID, fence.ProviderID, fence.AcceptedProjectionRevision, titleEvidence); err != nil {
					return nil, err
				}
			}
			if err := materializeMatchingArtistCredits(ctx, tx, fence.ProviderID, fence.ProviderSourceID, localTrackID, "track_artist", credits, policy, fence.AcceptedProjectionRevision, false, bindings); err != nil {
				return nil, err
			}
			origin := artistCreditOriginRecordingFallback
			if trackCreditOverride {
				origin = artistCreditOriginProviderPosition
			}
			if err := writeArtistCreditOrigin(ctx, tx, localTrackID, origin); err != nil {
				return nil, err
			}
		} else if err := reactivateProviderArtistCredits(ctx, tx, fence.ProviderID, credits); err != nil {
			return nil, fmt.Errorf("apply matching evaluation: reactivate retained position artists: %w", err)
		}
		if err := onPosition(member, localReleaseID, localTrackID, medium, position, trackCreated); err != nil {
			return nil, err
		}
	}
	positions, err := matchingApplyPublicationPositions(ctx, tx, localReleaseID, localTrackIDs)
	if err != nil {
		return nil, err
	}
	if err := enqueueLibraryReleaseArtworkTx(ctx, tx, client, localReleaseID); err != nil {
		return nil, err
	}
	return positions, nil
}

func attachMatchingDecisionSources(ctx context.Context, tx bun.Tx, member IncomingMatchMemberFence, localTrackID uuid.UUID, policy string, capturedMetadata []map[uuid.UUID]capturedMatchingSourceMetadata) error {
	var variants []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT media_variant_id FROM source_work_variant_identity WHERE work_id=? ORDER BY media_variant_id`, member.WorkID).Scan(ctx, &variants); err != nil {
		return fmt.Errorf("apply matching evaluation: read source work identity: %w", err)
	}
	if len(variants) == 0 {
		return ErrIncomingMatchConflict
	}
	metadataResultID, err := sourceWorkMetadataResultID(ctx, tx, member.WorkID)
	if err != nil {
		return err
	}
	if len(capturedMetadata) > 0 && capturedMetadata[0] != nil {
		captured, ok := capturedMetadata[0][member.FileMemberID]
		if !ok || captured.WorkID != member.WorkID || !sameOptionalUUID(captured.ResultID, metadataResultID) {
			return ErrIncomingMatchConflict
		}
		metadataResultID = captured.ResultID
	}
	for _, variantID := range variants {
		if err := attachAutomaticTrackSource(ctx, tx, localTrackID, variantID, policy, metadataResultID); err != nil {
			return err
		}
	}
	return nil
}

type capturedMatchingSourceMetadata struct {
	WorkID   uuid.UUID
	ResultID *uuid.UUID
}

func loadMatchingCapturedMetadataResults(ctx context.Context, tx bun.IDB, runID uuid.UUID) (map[uuid.UUID]capturedMatchingSourceMetadata, bool, error) {
	var intent []byte
	err := tx.NewRaw(`SELECT intent FROM matching_acquisition WHERE run_id=?`, runID).Scan(ctx, &intent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("apply matching evaluation: read captured source metadata: %w", err)
	}
	var capture struct {
		Members []MatchingAcquisitionCapturedMember `json:"captured_members"`
	}
	if err := json.Unmarshal(intent, &capture); err != nil || len(capture.Members) == 0 {
		return nil, false, ErrIncomingMatchConflict
	}
	results := make(map[uuid.UUID]capturedMatchingSourceMetadata, len(capture.Members))
	for _, member := range capture.Members {
		if member.MemberID == uuid.Nil || member.WorkID == uuid.Nil {
			return nil, false, ErrIncomingMatchConflict
		}
		if _, duplicate := results[member.MemberID]; duplicate {
			return nil, false, ErrIncomingMatchConflict
		}
		results[member.MemberID] = capturedMatchingSourceMetadata{WorkID: member.WorkID, ResultID: member.CaptureAnalysisID}
	}
	return results, true, nil
}

// matchingApplyPublicationPositions lists the release positions whose
// publication inputs one automatic materialization changed: every position of
// the mapped release plus any other release position of a shared local track.
func matchingApplyPublicationPositions(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, trackIDs []uuid.UUID) ([]uuid.UUID, error) {
	query := `SELECT DISTINCT affected.id
		FROM release_track affected
		WHERE affected.release_id=?`
	args := []any{releaseID}
	if len(trackIDs) > 0 {
		query += ` OR affected.track_id IN (?)`
		args = append(args, bun.List(trackIDs))
	}
	query += ` ORDER BY affected.id`
	var positions []uuid.UUID
	if err := tx.NewRaw(query, args...).Scan(ctx, &positions); err != nil {
		return nil, fmt.Errorf("apply matching evaluation: read publication positions: %w", err)
	}
	return positions, nil
}

// requestMatchingApplyPublicationReconciliation records the reconciliation
// obligation of one automatic materialization. Callers hold the output admission
// gate and invoke this inside the materialization savepoint, so a conflicted
// apply leaves no intent behind. Replayed receipts never reach materialization
// and therefore never request a new generation.
func requestMatchingApplyPublicationReconciliation(ctx context.Context, tx bun.Tx, parentRunID uuid.UUID, positions []uuid.UUID) error {
	if len(positions) == 0 {
		return nil
	}
	var outputEpoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &outputEpoch); err != nil {
		return fmt.Errorf("apply matching evaluation: read output epoch: %w", err)
	}
	requested, err := recordPublicationReconciliationRequests(ctx, tx, outputEpoch, positions, []string{"automatic_matching"})
	if err != nil {
		return fmt.Errorf("apply matching evaluation: request publication reconciliation: %w", err)
	}
	return recordScanPipelinePublicationEvents(ctx, tx, parentRunID, outputEpoch, requested)
}

type materializationAuthority struct {
	method        string
	policyVersion *string
	// Only Local catalog materialization may reuse manual bindings without
	// taking ownership. This does not relax the track_source authority check.
	reuseManualLocalCatalog bool
	bindings                matchingBindingChanges
	// Local recheck validates the exact transfer bindings and commits against
	// the observed reconciliation generation instead of freezing these rows.
	snapshotBindings bool
	// Current manual matching must materialize the canonical recording IDs
	// included in the confirmed digest, not a subsequently redirected alias.
	recordingAliases map[uuid.UUID]uuid.UUID
}

func (authority materializationAuthority) bindingReadSuffix() string {
	if authority.snapshotBindings {
		return ""
	}
	return " FOR UPDATE"
}

func (authority materializationAuthority) resolveRecording(ctx context.Context, tx bun.Tx, providerID, id uuid.UUID) (uuid.UUID, error) {
	resolved, err := resolveMatchingAlias(ctx, tx, providerID, id, "recording")
	if err != nil {
		return uuid.Nil, err
	}
	if authority.recordingAliases != nil && authority.recordingAliases[id] != resolved {
		return uuid.Nil, ErrIncomingMatchConflict
	}
	return resolved, nil
}

// resolveMatchingAlias redirects shared identities without changing frozen evidence.
// An old binding must agree with the terminal binding; otherwise matching cannot
// safely decide which local entity owns the merged identity.
func resolveMatchingAlias(ctx context.Context, tx bun.Tx, providerID, id uuid.UUID, kind string) (uuid.UUID, error) {
	var entityTable, bindingTable, bindingColumn, localColumn string
	switch kind {
	case "artist":
		entityTable, bindingTable, bindingColumn, localColumn = "provider_artist", "provider_local_artist", "provider_artist_id", "local_artist_id"
	case "recording":
		entityTable, bindingTable, bindingColumn, localColumn = "provider_recording", "provider_local_recording", "provider_recording_id", "local_recording_id"
	default:
		return uuid.Nil, ErrIncomingMatchConflict
	}
	// A user's rematch retires the old binding, not the provider identity.
	// Never recreate it from a frozen release edge or treat it as an alias.
	var hasAlias, oldRetired, targetRetired bool
	var target, oldOwner, targetOwner uuid.NullUUID
	err := tx.NewRaw(`SELECT a.old_mbid IS NOT NULL,target.id,ob.`+localColumn+`,tb.`+localColumn+`,
		ob.`+localColumn+` IS NULL AND EXISTS (SELECT 1 FROM musicbrainz_manual_entity_receipt receipt
			WHERE receipt.provider_id=old.provider_id AND receipt.entity_kind=? AND receipt.old_provider_entity_id=old.id),
		tb.`+localColumn+` IS NULL AND EXISTS (SELECT 1 FROM musicbrainz_manual_entity_receipt receipt
			WHERE receipt.provider_id=target.provider_id AND receipt.entity_kind=? AND receipt.old_provider_entity_id=target.id)
		FROM `+entityTable+` old
		LEFT JOIN musicbrainz_accepted_alias a ON a.provider_id=old.provider_id AND a.entity_kind=? AND a.old_mbid::text=lower(old.provider_key)
		LEFT JOIN `+entityTable+` target ON target.provider_id=old.provider_id AND target.provider_key=a.target_mbid::text
		LEFT JOIN `+bindingTable+` ob ON ob.provider_id=old.provider_id AND ob.`+bindingColumn+`=old.id
		LEFT JOIN `+bindingTable+` tb ON tb.provider_id=target.provider_id AND tb.`+bindingColumn+`=target.id
		WHERE old.provider_id=? AND old.id=?`, kind, kind, kind, providerID, id).
		Scan(ctx, &hasAlias, &target, &oldOwner, &targetOwner, &oldRetired, &targetRetired)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("resolve matching %s alias: %w", kind, err)
	}
	if oldRetired {
		return uuid.Nil, ErrIncomingMatchConflict
	}
	if !hasAlias {
		return id, nil
	}
	if !target.Valid || targetRetired || oldOwner.Valid && (!targetOwner.Valid || oldOwner.UUID != targetOwner.UUID) {
		return uuid.Nil, ErrIncomingMatchConflict
	}
	return target.UUID, nil
}

func requireCurrentMatchingRelease(ctx context.Context, tx bun.Tx, providerID, releaseID uuid.UUID) error {
	return checkCurrentMatchingRelease(ctx, tx, providerID, releaseID)
}

func checkCurrentMatchingRelease(ctx context.Context, tx bun.Tx, providerID, releaseID uuid.UUID) error {
	var old bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_release r
		JOIN musicbrainz_accepted_alias a ON a.provider_id=r.provider_id AND a.entity_kind='release' AND a.old_mbid::text=lower(r.provider_key)
		WHERE r.provider_id=? AND r.id=?) OR EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
			AND previous.provider_id=? AND previous.id=?)`, providerID, releaseID, providerID, releaseID).Scan(ctx, &old); err != nil {
		return fmt.Errorf("check matching release identity: %w", err)
	}
	if old {
		return ErrIncomingMatchConflict
	}
	return nil
}

func requireCurrentMatchingTrack(ctx context.Context, tx bun.Tx, providerID, trackID uuid.UUID) error {
	var releaseID uuid.UUID
	err := tx.NewRaw(`SELECT release_id FROM provider_release_track WHERE provider_id=? AND id=?`, providerID, trackID).Scan(ctx, &releaseID)
	if err != nil {
		return fmt.Errorf("resolve matching track release: %w", err)
	}
	return requireCurrentMatchingRelease(ctx, tx, providerID, releaseID)
}

func (authority materializationAuthority) canReuseLocalCatalogBinding(providerID uuid.UUID, existingMethod string) bool {
	return authority.reuseManualLocalCatalog && authority.method == "automatic" &&
		providerID == localProviderID && existingMethod == "manual"
}

// FOR UPDATE cannot lock a missing binding. Serialize automatic creators
// before the lookup, in a separate statement so READ COMMITTED observes
// the winner. The normal mapping and manual protection checks still apply.
func lockAutomaticBinding(ctx context.Context, tx bun.Tx, kind string, providerID, entityID uuid.UUID) error {
	key := "frozen-apply-" + kind + ":" + providerID.String() + ":" + entityID.String()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, key); err != nil {
		return fmt.Errorf("lock automatic %s binding: %w", kind, err)
	}
	return nil
}

func ensureLocalRelease(ctx context.Context, tx bun.Tx, providerID, providerReleaseID uuid.UUID, title string, authority materializationAuthority) (uuid.UUID, bool, error) {
	if authority.method == "automatic" && !authority.snapshotBindings {
		if err := lockAutomaticBinding(ctx, tx, "release", providerID, providerReleaseID); err != nil {
			return uuid.Nil, false, err
		}
	}
	if err := requireCurrentMatchingRelease(ctx, tx, providerID, providerReleaseID); err != nil {
		return uuid.Nil, false, err
	}
	var localID uuid.UUID
	var method string
	err := tx.NewRaw(`SELECT local_release_id, method FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`+authority.bindingReadSuffix(), providerID, providerReleaseID).Scan(ctx, &localID, &method)
	if err == nil {
		if method == "automatic" && authority.method == "manual" {
			if _, err := tx.NewRaw(`UPDATE provider_local_release SET method='manual', policy_version=NULL WHERE provider_id=? AND provider_release_id=?`, providerID, providerReleaseID).Exec(ctx); err != nil {
				return uuid.Nil, false, fmt.Errorf("apply matching evaluation: promote local release mapping: %w", err)
			}
			if err := notifyProviderLocalBindings(ctx, tx, "release", localID); err != nil {
				return uuid.Nil, false, err
			}
			authority.bindings.add("release", providerID, localID, providerReleaseID)
		} else if method != authority.method && !authority.canReuseLocalCatalogBinding(providerID, method) {
			return uuid.Nil, false, ErrMatchingManualProtection
		}
		return localID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, err
	}
	localID = uuid.New()
	if err := insertLocalCatalogOwner(ctx, tx, "local_release", localID, `INSERT INTO local_release(id,title) VALUES (?,?)`, localID, title); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: create local release: %w", err)
	}
	if err := insertMatchingBinding(ctx, tx, "release", providerID, providerReleaseID, localID, authority.method, authority.policyVersion); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: map provider release: %w", err)
	}
	authority.bindings.add("release", providerID, localID, providerReleaseID)
	return localID, true, nil
}

// matchingPositionValues carries the structural values of one exact release
// position. DisplayedNumber is the provider's displayed string, never an ordinal
// replacement. DurationMS is the release position's own track length, distinct
// from a recording length. Medium values come from the accepted release media.
type matchingPositionValues struct {
	DisplayedNumber string
	DurationMS      *int64
	MediumTitle     string
	MediumFormat    string
}

// acceptedReleaseMediumValues returns the accepted media title/format for one
// zero-based medium ordinal. It requires the media field to belong to the same
// accepted provider response as the position edge.
func acceptedReleaseMediumValues(media json.RawMessage, evidence map[string]ProviderFieldEvidence, medium, authority int, fetchOrder int64) (string, string) {
	if !matchingPositionFieldEvidence(evidence, "media", authority, fetchOrder) {
		return "", ""
	}
	return decodeReleaseMedium(media, medium)
}

func matchingPositionFieldEvidence(evidence map[string]ProviderFieldEvidence, field string, authority int, fetchOrder int64) bool {
	entry, ok := evidence[field]
	return ok && entry.Authority == authority && entry.FetchOrder == fetchOrder
}

// decodeReleaseMedium returns the exact stored title/format of one zero-based
// medium. A present but non-matching one-based position proves the array does
// not describe the expected coordinate and yields no values.
func decodeReleaseMedium(media json.RawMessage, medium int) (string, string) {
	if len(media) == 0 || medium < 0 {
		return "", ""
	}
	var values []struct {
		Position *int   `json:"position"`
		Title    string `json:"title"`
		Format   string `json:"format"`
	}
	if json.Unmarshal(media, &values) != nil || medium >= len(values) {
		return "", ""
	}
	value := values[medium]
	if value.Position != nil && *value.Position != medium+1 {
		return "", ""
	}
	return value.Title, value.Format
}

// matchingMediaTrackLength reads the position-owned track length from accepted
// release media. It never falls back to the embedded recording length.
func matchingMediaTrackLength(media json.RawMessage, medium, position int, recordingKey string) *int64 {
	if len(media) == 0 || medium < 0 || position < 0 {
		return nil
	}
	var values []struct {
		Position *int `json:"position"`
		Tracks   []struct {
			Position  *int            `json:"position"`
			Length    json.RawMessage `json:"length"`
			Recording struct {
				ID string `json:"id"`
			} `json:"recording"`
		} `json:"tracks"`
	}
	if json.Unmarshal(media, &values) != nil || medium >= len(values) || position >= len(values[medium].Tracks) {
		return nil
	}
	mediumData := values[medium]
	if mediumData.Position != nil && *mediumData.Position != medium+1 {
		return nil
	}
	track := mediumData.Tracks[position]
	if (track.Position != nil && *track.Position != position+1) || !strings.EqualFold(track.Recording.ID, recordingKey) {
		return nil
	}
	var length *int64
	if len(track.Length) == 0 || json.Unmarshal(track.Length, &length) != nil || length == nil || *length < 0 {
		return nil
	}
	value := *length
	return &value
}

// acceptedReleaseTrackLength returns the position-owned length only when the
// accepted evidence belongs to the exact position edge. normalized_tracks wins;
// pre-upgrade media is the only accepted fallback.
func acceptedReleaseTrackLength(fields json.RawMessage, evidence map[string]ProviderFieldEvidence, medium, position int, recordingKey string, authority int, fetchOrder int64) *int64 {
	if matchingPositionFieldEvidence(evidence, "normalized_tracks", authority, fetchOrder) {
		if length := matchingReleaseTrackLength(fields, medium, position, recordingKey); length != nil {
			return length
		}
	}
	media, _ := decodeFrozenObject(fields)
	if matchingPositionFieldEvidence(evidence, "media", authority, fetchOrder) {
		return matchingMediaTrackLength(media["media"], medium, position, recordingKey)
	}
	return nil
}

func mediaField(fields json.RawMessage) json.RawMessage {
	object, _ := decodeFrozenObject(fields)
	return object["media"]
}

// upsertMatchingReleaseMedium creates the FK parent before a position is
// inserted. Accepted metadata fills only blank fields, preserving manual edits.
func upsertMatchingReleaseMedium(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, medium int, title, format string) error {
	if title == "" && format == "" {
		if err := writeLocalLibraryMedium(ctx, tx, `INSERT INTO release_medium(release_id,medium) VALUES (?,?) ON CONFLICT (release_id,medium) DO NOTHING`,
			releaseID, medium); err != nil {
			return fmt.Errorf("apply matching evaluation: ensure release medium: %w", err)
		}
		return nil
	}
	// Skip a fully populated row before reaching ON CONFLICT: even an
	// upsert rejected by its conflict predicate takes a row lock.
	if err := writeLocalLibraryMedium(ctx, tx, `WITH requested(release_id,medium,title,format) AS (VALUES (?::uuid,?::integer,?::text,?::text))
		INSERT INTO release_medium(release_id,medium,title,format)
		SELECT r.release_id,r.medium,r.title,r.format FROM requested r
		WHERE NOT EXISTS (SELECT 1 FROM release_medium m WHERE (m.release_id,m.medium)=(r.release_id,r.medium)
			AND (m.title<>'' OR r.title='') AND (m.format<>'' OR r.format=''))
		ON CONFLICT (release_id,medium) DO UPDATE SET
			title=CASE WHEN release_medium.title='' THEN EXCLUDED.title ELSE release_medium.title END,
			format=CASE WHEN release_medium.format='' THEN EXCLUDED.format ELSE release_medium.format END
		WHERE (release_medium.title='' AND EXCLUDED.title<>'') OR (release_medium.format='' AND EXCLUDED.format<>'')`,
		releaseID, medium, title, format); err != nil {
		return fmt.Errorf("apply matching evaluation: preserve release medium: %w", err)
	}
	return nil
}

func ensureLocalTrack(ctx context.Context, tx bun.Tx, providerID, providerTrackID, providerRecordingID, releaseID uuid.UUID, medium, position int, trackTitle, recordingTitle string, values matchingPositionValues, authority materializationAuthority) (uuid.UUID, uuid.UUID, bool, bool, error) {
	if err := requireCurrentMatchingTrack(ctx, tx, providerID, providerTrackID); err != nil {
		return uuid.Nil, uuid.Nil, false, false, err
	}
	var err error
	providerRecordingID, err = authority.resolveRecording(ctx, tx, providerID, providerRecordingID)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false, err
	}
	var localID uuid.UUID
	var method string
	err = tx.NewRaw(`SELECT local_track_id, method FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`+authority.bindingReadSuffix(), providerID, providerTrackID).Scan(ctx, &localID, &method)
	if err == nil {
		if method == "automatic" && authority.method == "manual" {
			if _, err := tx.NewRaw(`UPDATE provider_local_track SET method='manual', policy_version=NULL WHERE provider_id=? AND provider_track_id=?`, providerID, providerTrackID).Exec(ctx); err != nil {
				return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: promote local track mapping: %w", err)
			}
			authority.bindings.add("track", providerID, localID, providerTrackID)
		} else if method != authority.method {
			return uuid.Nil, uuid.Nil, false, false, ErrMatchingManualProtection
		}
		var recordingID uuid.UUID
		if err := ensureManualRecordingAuthority(ctx, tx, providerID, providerRecordingID, authority); err != nil {
			return uuid.Nil, uuid.Nil, false, false, err
		}
		if err := tx.NewRaw(`SELECT local_recording_id FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?`, providerID, providerRecordingID).Scan(ctx, &recordingID); err != nil {
			return uuid.Nil, uuid.Nil, false, false, err
		}
		return localID, recordingID, false, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, uuid.Nil, false, false, err
	}
	var recordingCreated bool
	var recordingID uuid.UUID
	err = tx.NewRaw(`SELECT local_recording_id FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?`+authority.bindingReadSuffix(), providerID, providerRecordingID).Scan(ctx, &recordingID)
	if errors.Is(err, sql.ErrNoRows) {
		recordingID = uuid.New()
		if err := insertLocalCatalogOwner(ctx, tx, "local_recording", recordingID, `INSERT INTO local_recording(id,title) VALUES (?,?)`, recordingID, recordingTitle); err != nil {
			return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: create local recording: %w", err)
		}
		if err := insertMatchingBinding(ctx, tx, "recording", providerID, providerRecordingID, recordingID, authority.method, authority.policyVersion); err != nil {
			return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: map provider recording: %w", err)
		}
		authority.bindings.add("recording", providerID, recordingID, providerRecordingID)
		recordingCreated = true
	} else if err != nil {
		return uuid.Nil, uuid.Nil, false, false, err
	} else if authority.method == "manual" {
		if err := ensureManualRecordingAuthority(ctx, tx, providerID, providerRecordingID, authority); err != nil {
			return uuid.Nil, uuid.Nil, false, false, err
		}
	}
	localID = uuid.New()
	if err := insertLocalCatalogOwner(ctx, tx, "local_track", localID, `INSERT INTO local_track(id,title) VALUES (?,?)`, localID, trackTitle); err != nil {
		return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: create local track: %w", err)
	}
	if err := insertMatchingBinding(ctx, tx, "track", providerID, providerTrackID, localID, authority.method, authority.policyVersion); err != nil {
		return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: map provider track: %w", err)
	}
	authority.bindings.add("track", providerID, localID, providerTrackID)
	if err := upsertMatchingReleaseMedium(ctx, tx, releaseID, medium, values.MediumTitle, values.MediumFormat); err != nil {
		return uuid.Nil, uuid.Nil, false, false, err
	}
	inserted, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(release_id,medium,position,track_id,recording_id,displayed_number,duration_ms) VALUES (?,?,?,?,?,?,?)`, releaseID, medium, position, localID, recordingID, values.DisplayedNumber, values.DurationMS)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: add local release track: %w", err)
	}
	if len(inserted) != 1 {
		return uuid.Nil, uuid.Nil, false, false, fmt.Errorf("apply matching evaluation: verify new release track: %w", ErrIncomingMatchConflict)
	}
	return localID, recordingID, recordingCreated, true, nil
}

// ensureLocalTrackForRecording links a provider track to a local recording that
// may belong to a different provider namespace. The recording mapping is
// resolved by the caller using that recording's actual provider ownership.
func ensureLocalTrackForRecording(ctx context.Context, tx bun.Tx, providerID, providerTrackID, localRecordingID, releaseID uuid.UUID, medium, position int, title string, values matchingPositionValues, authority materializationAuthority) (uuid.UUID, bool, error) {
	if err := requireCurrentMatchingTrack(ctx, tx, providerID, providerTrackID); err != nil {
		return uuid.Nil, false, err
	}
	var localID uuid.UUID
	var method string
	err := tx.NewRaw(`SELECT local_track_id,method FROM provider_local_track WHERE provider_id=? AND provider_track_id=? FOR UPDATE`, providerID, providerTrackID).Scan(ctx, &localID, &method)
	if err == nil {
		if method == "automatic" && authority.method == "manual" {
			if _, err := tx.NewRaw(`UPDATE provider_local_track SET method='manual',policy_version=NULL WHERE provider_id=? AND provider_track_id=?`, providerID, providerTrackID).Exec(ctx); err != nil {
				return uuid.Nil, false, fmt.Errorf("apply matching evaluation: promote local track mapping: %w", err)
			}
			authority.bindings.add("track", providerID, localID, providerTrackID)
		} else if method != authority.method && !authority.canReuseLocalCatalogBinding(providerID, method) {
			return uuid.Nil, false, ErrMatchingManualProtection
		}
		return localID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, err
	}
	localID = uuid.New()
	if err := insertLocalCatalogOwner(ctx, tx, "local_track", localID, `INSERT INTO local_track(id,title) VALUES (?,?)`, localID, title); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: create local track: %w", err)
	}
	if err := insertMatchingBinding(ctx, tx, "track", providerID, providerTrackID, localID, authority.method, authority.policyVersion); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: map provider track: %w", err)
	}
	authority.bindings.add("track", providerID, localID, providerTrackID)
	if err := upsertMatchingReleaseMedium(ctx, tx, releaseID, medium, values.MediumTitle, values.MediumFormat); err != nil {
		return uuid.Nil, false, err
	}
	if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(release_id,medium,position,track_id,recording_id,duration_ms,displayed_number) VALUES (?,?,?,?,?,?,?)`, releaseID, medium, position, localID, localRecordingID, values.DurationMS, values.DisplayedNumber); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: add local release track: %w", err)
	}
	return localID, true, nil
}

// Manual mapping a track also promotes its shared recording mapping, whether
// the provider track mapping already existed or is being created now.
func ensureManualRecordingAuthority(ctx context.Context, tx bun.Tx, providerID, providerRecordingID uuid.UUID, authority materializationAuthority) error {
	var localID uuid.UUID
	var method string
	err := tx.NewRaw(`SELECT local_recording_id,method FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?`+authority.bindingReadSuffix(), providerID, providerRecordingID).Scan(ctx, &localID, &method)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if method == authority.method {
		return nil
	}
	if method == "automatic" && authority.method == "manual" {
		if _, err := tx.NewRaw(`UPDATE provider_local_recording SET method='manual',policy_version=NULL WHERE provider_id=? AND provider_recording_id=?`, providerID, providerRecordingID).Exec(ctx); err != nil {
			return err
		}
		if err := notifyProviderLocalBindings(ctx, tx, "recording", localID); err != nil {
			return err
		}
		authority.bindings.add("recording", providerID, localID, providerRecordingID)
		return nil
	}
	return ErrMatchingManualProtection
}

type acceptedArtistCredit struct {
	Position    int    `bun:"position"`
	ProviderKey string `bun:"provider_key"`
	Name        string `bun:"name"`
	ArtistName  string `bun:"artist_name"`
	JoinPhrase  string `bun:"join_phrase"`
	Authority   int    `bun:"authority"`
	FetchOrder  int64  `bun:"fetch_order"`
	SourceKind  string `bun:"source_kind"`
	SourceKey   string `bun:"source_key"`
	SourceField string `bun:"source_field"`
}

func reactivateProviderArtistCredits(ctx context.Context, tx bun.IDB, providerID uuid.UUID, credits []acceptedArtistCredit) error {
	keys := make([]string, 0, len(credits))
	for _, credit := range credits {
		keys = append(keys, credit.ProviderKey)
	}
	return reactivateProviderArtistKeys(ctx, tx, providerID, keys)
}

func reactivateProviderArtistKeys(ctx context.Context, tx bun.IDB, providerID uuid.UUID, keys []string) error {
	if providerID == uuid.Nil || len(keys) == 0 {
		return nil
	}
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	if len(keys) == 0 {
		return nil
	}
	return writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist artist SET catalog_visible=true
		FROM provider_local_artist binding JOIN provider_artist provider_artist
		ON provider_artist.provider_id=binding.provider_id AND provider_artist.id=binding.provider_artist_id
		WHERE artist.id=binding.local_artist_id AND binding.provider_id=?
		AND provider_artist.provider_key IN (?) AND artist.catalog_visible IS FALSE`, providerID, bun.List(keys))
}

func acceptedReleaseArtistCredits(ctx context.Context, tx bun.Tx, providerID, sourceID, releaseID uuid.UUID) ([]acceptedArtistCredit, error) {
	var credits []acceptedArtistCredit
	err := tx.NewRaw(`SELECT c.position, a.provider_key, c.name, COALESCE(e.fields->'artist-credit'->c.position->'artist'->>'name','') AS artist_name, c.name_join_phrase AS join_phrase, c.authority, c.fetch_order, 'release' AS source_kind, r.provider_key AS source_key, 'artist-credit' AS source_field
		FROM provider_source_release_artist_credit c
		JOIN provider_artist a ON a.provider_id=c.provider_id AND a.id=c.artist_id
		JOIN provider_release r ON r.provider_id=c.provider_id AND r.id=c.release_id
		JOIN provider_source_entity e ON e.provider_source_id=c.provider_source_id AND e.provider_id=c.provider_id AND e.entity_kind='release' AND e.provider_key=r.provider_key
		WHERE c.provider_id=? AND c.provider_source_id=? AND c.release_id=? AND c.present=true
		AND COALESCE((e.field_evidence->'__credits'->>'authority')::integer, -1)=c.authority
		AND COALESCE((e.field_evidence->'__credits'->>'fetch_order')::bigint, -1)=c.fetch_order
		ORDER BY c.position`, providerID, sourceID, releaseID).Scan(ctx, &credits)
	if err != nil {
		return nil, fmt.Errorf("apply matching evaluation: read accepted release artist credits: %w", err)
	}
	return credits, nil
}

func acceptedRecordingArtistCredits(ctx context.Context, tx bun.IDB, providerID, sourceID, recordingID uuid.UUID) ([]acceptedArtistCredit, error) {
	var fields, evidence, recordingKey string
	err := tx.NewRaw(`SELECT e.fields, e.field_evidence, r.provider_key FROM provider_recording r
		JOIN provider_source_entity e ON e.provider_id=r.provider_id AND e.provider_key=r.provider_key AND e.entity_kind='recording'
	WHERE r.provider_id=? AND r.id=? AND e.provider_source_id=?`, providerID, recordingID, sourceID).Scan(ctx, &fields, &evidence, &recordingKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("apply matching evaluation: read accepted recording artist credits: %w", err)
	}
	var fieldEvidence map[string]ProviderFieldEvidence
	if len(evidence) != 0 {
		if err := json.Unmarshal([]byte(evidence), &fieldEvidence); err != nil {
			return nil, fmt.Errorf("apply matching evaluation: decode recording field evidence: %w", err)
		}
	}
	creditEvidence := fieldEvidence["artist-credit"]
	var projection map[string]json.RawMessage
	if json.Unmarshal([]byte(fields), &projection) != nil {
		return nil, fmt.Errorf("apply matching evaluation: decode accepted recording projection")
	}
	var values []json.RawMessage
	if len(projection["artist-credit"]) == 0 || string(projection["artist-credit"]) == "null" {
		return nil, nil
	}
	if err := json.Unmarshal(projection["artist-credit"], &values); err != nil {
		return nil, fmt.Errorf("apply matching evaluation: decode accepted recording artist credits: %w", err)
	}
	credits := make([]acceptedArtistCredit, 0, len(values))
	for position, value := range values {
		var credit struct {
			Name       string          `json:"name"`
			JoinPhrase string          `json:"joinphrase"`
			Artist     json.RawMessage `json:"artist"`
		}
		if err := json.Unmarshal(value, &credit); err != nil {
			return nil, fmt.Errorf("apply matching evaluation: decode accepted recording artist credit: %w", err)
		}
		var artist struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if len(credit.Artist) == 0 || json.Unmarshal(credit.Artist, &artist) != nil || artist.ID == "" {
			continue
		}
		credits = append(credits, acceptedArtistCredit{
			Position: position, ProviderKey: strings.ToLower(artist.ID), Name: credit.Name, ArtistName: artist.Name, JoinPhrase: credit.JoinPhrase,
			Authority: creditEvidence.Authority, FetchOrder: creditEvidence.FetchOrder,
			SourceKind: "recording", SourceKey: recordingKey, SourceField: "artist-credit",
		})
	}
	return credits, nil
}

func acceptedCreditsFromFrozen(credits []FrozenArtistCredit, sourceKind, sourceKey, sourceField string, evidence ProviderFieldEvidence) []acceptedArtistCredit {
	result := make([]acceptedArtistCredit, 0, len(credits))
	for _, credit := range credits {
		result = append(result, acceptedArtistCredit{
			Position: credit.Position, ProviderKey: strings.ToLower(credit.ArtistProviderKey), Name: credit.Name, ArtistName: credit.ArtistName,
			JoinPhrase: credit.JoinPhrase, Authority: evidence.Authority, FetchOrder: evidence.FetchOrder,
			SourceKind: sourceKind, SourceKey: sourceKey, SourceField: sourceField,
		})
	}
	return result
}

func acceptedTrackArtistCredits(fields, evidence json.RawMessage, medium, position int, recordingKey, releaseKey string) ([]acceptedArtistCredit, error) {
	var collection []struct {
		Medium               int              `json:"medium"`
		Position             int              `json:"position"`
		RecordingProviderKey string           `json:"recording_provider_key"`
		ArtistCredit         *json.RawMessage `json:"artist-credit"`
	}
	var projection map[string]json.RawMessage
	if len(fields) != 0 {
		if err := json.Unmarshal(fields, &projection); err != nil {
			return nil, err
		}
	}
	if len(projection["normalized_tracks"]) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(projection["normalized_tracks"], &collection); err != nil {
		return nil, err
	}
	for _, track := range collection {
		if track.Medium != medium || track.Position != position || !strings.EqualFold(track.RecordingProviderKey, recordingKey) {
			continue
		}
		if track.ArtistCredit == nil {
			return nil, nil
		}
		var items []struct {
			Name       string `json:"name"`
			JoinPhrase string `json:"joinphrase"`
			Artist     struct {
				ID string `json:"id"`
			} `json:"artist"`
		}
		if err := json.Unmarshal(*track.ArtistCredit, &items); err != nil {
			return nil, err
		}
		var sourceEvidence map[string]ProviderFieldEvidence
		if len(evidence) != 0 {
			if err := json.Unmarshal(evidence, &sourceEvidence); err != nil {
				return nil, err
			}
		}
		selected := sourceEvidence["normalized_tracks"]
		credits := make([]acceptedArtistCredit, 0, len(items))
		for index, item := range items {
			if item.Artist.ID == "" {
				continue
			}
			credits = append(credits, acceptedArtistCredit{
				Position: index, ProviderKey: strings.ToLower(item.Artist.ID), Name: item.Name, JoinPhrase: item.JoinPhrase,
				Authority: selected.Authority, FetchOrder: selected.FetchOrder,
				SourceKind: "release", SourceKey: releaseKey, SourceField: "normalized_tracks",
			})
		}
		return credits, nil
	}
	return nil, nil
}

func acceptedTrackTitle(fields json.RawMessage, medium, position int, recordingKey string) string {
	var projection struct {
		Tracks []struct {
			Medium               int    `json:"medium"`
			Position             int    `json:"position"`
			RecordingProviderKey string `json:"recording_provider_key"`
			Title                string `json:"title"`
		} `json:"normalized_tracks"`
	}
	if json.Unmarshal(fields, &projection) != nil {
		return ""
	}
	for _, track := range projection.Tracks {
		if track.Medium == medium && track.Position == position && strings.EqualFold(track.RecordingProviderKey, recordingKey) {
			return track.Title
		}
	}
	return ""
}

func writeAutomaticMetadata(ctx context.Context, tx bun.Tx, table string, id uuid.UUID, field, entityKey string, sourceID, providerID uuid.UUID, revision string, fieldEvidence json.RawMessage) error {
	return writeMatchingMetadata(ctx, tx, table, id, field, entityKey, sourceID, providerID, revision, fieldEvidence, "automatic_matching")
}

func writeManualMetadata(ctx context.Context, tx bun.Tx, table string, id uuid.UUID, field, entityKey string, sourceID, providerID uuid.UUID, revision string, fieldEvidence json.RawMessage) error {
	return writeMatchingMetadata(ctx, tx, table, id, field, entityKey, sourceID, providerID, revision, fieldEvidence, "manual_matching")
}

func writeMatchingMetadata(ctx context.Context, tx bun.Tx, table string, id uuid.UUID, field, entityKey string, sourceID, providerID uuid.UUID, revision string, fieldEvidence json.RawMessage, provenanceKey string) error {
	return writeMatchingMetadataFromEntity(ctx, tx, table, id, field, entityKey, "", sourceID, providerID, revision, fieldEvidence, provenanceKey)
}

func writeMatchingMetadataFromEntity(ctx context.Context, tx bun.Tx, table string, id uuid.UUID, field, entityKey, entityKind string, sourceID, providerID uuid.UUID, revision string, fieldEvidence json.RawMessage, provenanceKey string) error {
	if table != "local_artist" && table != "local_release" && table != "local_recording" && table != "local_track" {
		return fmt.Errorf("apply matching evaluation: invalid provenance table")
	}
	var evidence map[string]ProviderFieldEvidence
	if len(fieldEvidence) != 0 {
		if err := json.Unmarshal(fieldEvidence, &evidence); err != nil {
			return err
		}
	}
	if entityKind == "" {
		entityKind = map[string]string{"local_release": "release", "local_recording": "recording", "local_track": "release"}[table]
		if table == "local_track" && field == "title" {
			entityKind = "recording"
		}
	}
	metadata, err := json.Marshal(map[string]any{provenanceKey: map[string]any{
		"source_id": sourceID, "provider_id": providerID, "source_entity_id": entityKey,
		"projection_revision": revision, "field_evidence": map[string]ProviderFieldEvidence{field: evidence[field]},
		"provider_fields_reference": map[string]any{
			"entity_kind":  entityKind,
			"provider_key": entityKey, "fields": []string{field},
		},
	}})
	if err != nil {
		return err
	}
	return writeLocalLibraryOwner(ctx, tx, strings.TrimPrefix(table, "local_"), `UPDATE `+table+` SET metadata=COALESCE(metadata,'{}'::jsonb) || jsonb_build_object(?, COALESCE(metadata->?, '{}'::jsonb) || (?::jsonb->?)), updated_at=now() WHERE id=?`, provenanceKey, provenanceKey, string(metadata), provenanceKey, id)
}

func recordingProviderKey(ctx context.Context, tx bun.Tx, providerID, recordingID uuid.UUID) string {
	var key string
	_ = tx.NewRaw(`SELECT provider_key FROM provider_recording WHERE provider_id=? AND id=?`, providerID, recordingID).Scan(ctx, &key)
	return key
}

func materializeMatchingArtistCredits(ctx context.Context, tx bun.Tx, providerID, sourceID, parentID uuid.UUID, relation string, credits []acceptedArtistCredit, policy, projectionRevision string, manual bool, bindings matchingBindingChanges) error {
	parentColumn := map[string]string{"release_artist": "release_id", "recording_artist": "recording_id", "track_artist": "track_id"}[relation]
	if parentColumn == "" {
		return fmt.Errorf("apply matching evaluation: invalid artist relation")
	}
	for _, credit := range credits {
		var providerArtistID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM provider_artist WHERE provider_id=? AND provider_key=?`, providerID, credit.ProviderKey).Scan(ctx, &providerArtistID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return fmt.Errorf("apply matching evaluation: resolve provider artist: %w", err)
		}
		providerArtistID, err := resolveMatchingAlias(ctx, tx, providerID, providerArtistID, "artist")
		if err != nil {
			return err
		}
		var acceptedName string
		var artistFields, artistEvidence string
		err = tx.NewRaw(`SELECT name, fields, field_evidence FROM provider_source_entity
			WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist' AND provider_key=? AND complete=true`, sourceID, providerID, credit.ProviderKey).Scan(ctx, &acceptedName, &artistFields, &artistEvidence)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("apply matching evaluation: read accepted artist projection: %w", err)
		}
		var projection map[string]json.RawMessage
		_ = json.Unmarshal([]byte(artistFields), &projection)
		if acceptedName == "" {
			_ = json.Unmarshal(projection["name"], &acceptedName)
		}
		var fieldEvidence map[string]ProviderFieldEvidence
		_ = json.Unmarshal([]byte(artistEvidence), &fieldEvidence)
		nameEvidence, hasNameEvidence := fieldEvidence["name"]
		nameUsable := strings.TrimSpace(acceptedName) != "" && hasNameEvidence
		if !nameUsable {
			acceptedName = credit.ArtistName
			if strings.TrimSpace(acceptedName) == "" {
				acceptedName = credit.Name
			}
		}
		var artistID uuid.UUID
		err = tx.NewRaw(`SELECT local_artist_id FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=? FOR UPDATE`, providerID, providerArtistID).Scan(ctx, &artistID)
		if errors.Is(err, sql.ErrNoRows) {
			if strings.TrimSpace(acceptedName) == "" {
				continue
			}
			artistID = uuid.New()
			nameField := "name"
			sourceKind, sourceKey := "artist", credit.ProviderKey
			if !nameUsable {
				nameEvidence = ProviderFieldEvidence{Authority: credit.Authority, FetchOrder: credit.FetchOrder}
				nameField = credit.SourceField
				if nameField == "" {
					nameField = "artist-credit"
				}
				if credit.SourceKind != "" {
					sourceKind = credit.SourceKind
				}
				if credit.SourceKey != "" {
					sourceKey = credit.SourceKey
				}
			}
			provenanceKey, mappingMethod := "automatic_matching", "automatic"
			if manual {
				provenanceKey, mappingMethod = "manual_matching", "manual"
			}
			var sortName string
			if _, accepted := fieldEvidence["sort-name"]; accepted {
				sortName = jsonString(projection["sort-name"])
			}
			provenance, marshalErr := encodeMatchedArtistMetadata(map[string]any{provenanceKey: map[string]any{
				"source_id": sourceID, "provider_id": providerID, "provider_artist_id": providerArtistID,
				"projection_revision": projectionRevision, "policy_version": policy,
				"source_entity_id": sourceKey, "field_evidence": map[string]ProviderFieldEvidence{nameField: nameEvidence},
				"name_source":               nameField,
				"provider_fields_reference": map[string]any{"entity_kind": sourceKind, "provider_key": sourceKey, "fields": []string{nameField}},
			}}, sortName, "sort-name", credit.ProviderKey)
			if marshalErr != nil {
				return fmt.Errorf("apply matching evaluation: encode artist provenance: %w", marshalErr)
			}
			if err := writeLocalLibraryOwner(ctx, tx, "artist", `INSERT INTO local_artist(id,name,metadata) VALUES (?,?,?::jsonb)`, artistID, acceptedName, string(provenance)); err != nil {
				return fmt.Errorf("apply matching evaluation: create local artist: %w", err)
			}
			if err := insertMatchingBinding(ctx, tx, "artist", providerID, providerArtistID, artistID, mappingMethod, optionalPolicy(policy, manual)); err != nil {
				return fmt.Errorf("apply matching evaluation: map provider artist: %w", err)
			}
			bindings.add("artist", providerID, artistID, providerArtistID)
		} else if err != nil {
			return fmt.Errorf("apply matching evaluation: read local artist mapping: %w", err)
		}
		if err := writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET catalog_visible=true WHERE id=? AND catalog_visible IS FALSE`, artistID); err != nil {
			return fmt.Errorf("apply matching evaluation: reactivate local artist: %w", err)
		}
		if err := writeLocalLibraryCredit(ctx, tx, parentColumn, `INSERT INTO `+relation+`(`+parentColumn+`,position,artist_id,name,name_join_phrase) VALUES (?,?,?,?,?) ON CONFLICT DO NOTHING`, parentID, credit.Position, artistID, credit.Name, credit.JoinPhrase); err != nil {
			return fmt.Errorf("apply matching evaluation: add %s credit: %w", relation, err)
		}
	}
	if relation == "release_artist" {
		return requireMatchingReleaseArtist(ctx, tx, parentID)
	}
	return nil
}

// Matching writes the release before its credits, some of which may be
// unresolvable. Check the actual edges after credit materialization.
func requireMatchingReleaseArtist(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	var hasArtist bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM release_artist WHERE release_id=?)`, releaseID).Scan(ctx, &hasArtist); err != nil {
		return fmt.Errorf("check local release artist: %w", err)
	}
	if !hasArtist {
		return fmt.Errorf("local release must have at least one release artist: %w", ErrIncomingMatchConflict)
	}
	return nil
}

func optionalPolicy(policy string, manual bool) any {
	if manual {
		return nil
	}
	return policy
}

func attachAutomaticTrackSource(ctx context.Context, tx bun.Tx, trackID, variantID uuid.UUID, policy string, metadataResultID ...*uuid.UUID) error {
	return attachTrackSource(ctx, tx, trackID, variantID, materializationAuthority{method: "automatic", policyVersion: &policy}, metadataResultID...)
}

func attachTrackSource(ctx context.Context, tx bun.Tx, trackID, variantID uuid.UUID, authority materializationAuthority, metadataResultID ...*uuid.UUID) error {
	var sourceMetadataResultID *uuid.UUID
	if len(metadataResultID) > 0 {
		sourceMetadataResultID = metadataResultID[0]
	}
	if err := rejectCleanupOwnedSourceVariant(ctx, tx, variantID); err != nil {
		return fmt.Errorf("apply matching evaluation: %w", err)
	}
	var existing []struct {
		TrackID  uuid.UUID  `bun:"track_id"`
		Method   string     `bun:"decision_method"`
		Metadata *uuid.UUID `bun:"source_metadata_result_id"`
	}
	if err := tx.NewRaw(`SELECT track_id, decision_method, source_metadata_result_id
		FROM track_source WHERE media_variant_id=? ORDER BY track_id FOR UPDATE`, variantID).Scan(ctx, &existing); err != nil {
		return fmt.Errorf("apply matching evaluation: inspect track source: %w", err)
	}
	for _, source := range existing {
		if authority.method == "automatic" && source.Method == "manual" && source.TrackID != trackID {
			return fmt.Errorf("apply matching evaluation: %w", ErrMatchingManualProtection)
		}
	}
	for _, source := range existing {
		if source.TrackID == trackID {
			if source.Method == "automatic" && authority.method == "manual" {
				if _, err := trackSourceWrite(tx, `UPDATE track_source SET decision_method='manual', policy_version=NULL WHERE track_id=? AND media_variant_id=? AND decision_method='automatic'`, trackID, variantID).Exec(ctx); err != nil {
					return fmt.Errorf("apply matching evaluation: promote source association: %w", err)
				}
			} else if authority.method == "automatic" && source.Method != authority.method {
				return fmt.Errorf("apply matching evaluation: %w", ErrMatchingManualProtection)
			}
			if sourceMetadataResultID != nil && !sameOptionalUUID(sourceMetadataResultID, source.Metadata) {
				if _, err := trackSourceWrite(tx, `UPDATE track_source SET source_metadata_result_id=? WHERE track_id=? AND media_variant_id=?`, sourceMetadataResultID, trackID, variantID).Exec(ctx); err != nil {
					return fmt.Errorf("apply matching evaluation: associate source metadata result: %w", err)
				}
				if source.Metadata != nil {
					pruning := sourceResultPruning{metadata: []uuid.UUID{*source.Metadata}}
					if err := pruning.deleteOrphans(ctx, tx); err != nil {
						return fmt.Errorf("apply matching evaluation: %w", err)
					}
				}
			}
			return nil
		}
	}
	if _, err := trackSourceWrite(tx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,policy_version,source_metadata_result_id) VALUES (?,?,?,false,true,?,?,?)`, uuid.New(), trackID, variantID, authority.method, authority.policyVersion, sourceMetadataResultID).Exec(ctx); err != nil {
		return fmt.Errorf("apply matching evaluation: attach source variant: %w", err)
	}
	return nil
}

// sourceWorkMetadataResultID returns only the metadata result frozen on this
// work's successful metadata step. It never follows a winner to a newer result.
func sourceWorkMetadataResultID(ctx context.Context, tx bun.IDB, workID uuid.UUID) (*uuid.UUID, error) {
	var resultID *uuid.UUID
	err := tx.NewRaw(`SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata' AND state='succeeded'`, workID).Scan(ctx, &resultID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read source work metadata result: %w", err)
	}
	return resultID, nil
}

func settleMatchingApplyOperation(operation *Operation, outcome string) {
	now := time.Now().UTC()
	operation.State, operation.Stage, operation.UpdatedAt, operation.FinishedAt = "succeeded", outcome, now, &now
	if outcome == "review_required" {
		reason := "The matching decision is stale or conflicts with a manual mapping; review this group manually."
		operation.SafeError = &reason
	} else {
		operation.SafeError = nil
	}
}

func ensureMatchingManualLocalRecording(ctx context.Context, tx bun.Tx, providerID, providerRecordingID uuid.UUID, title string, authority materializationAuthority, lockedParents ...map[uuid.UUID]struct{}) (uuid.UUID, bool, error) {
	var err error
	providerRecordingID, err = authority.resolveRecording(ctx, tx, providerID, providerRecordingID)
	if err != nil {
		return uuid.Nil, false, err
	}
	var localID uuid.UUID
	err = tx.NewRaw(`SELECT local_recording_id FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=? FOR UPDATE`, providerID, providerRecordingID).Scan(ctx, &localID)
	if err == nil {
		if len(lockedParents) != 0 {
			if _, locked := lockedParents[0][localID]; !locked {
				return uuid.Nil, false, ErrLibraryReleaseCreateProviderConflict
			}
		}
		if err := ensureManualRecordingAuthority(ctx, tx, providerID, providerRecordingID, authority); err != nil {
			return uuid.Nil, false, err
		}
		return localID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, err
	}
	localID = uuid.New()
	if err := insertLocalCatalogOwner(ctx, tx, "local_recording", localID, `INSERT INTO local_recording(id,title) VALUES (?,?)`, localID, title); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: create local recording: %w", err)
	}
	if err := insertMatchingBinding(ctx, tx, "recording", providerID, providerRecordingID, localID, "manual", nil); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching evaluation: map provider recording: %w", err)
	}
	authority.bindings.add("recording", providerID, localID, providerRecordingID)
	if len(lockedParents) != 0 {
		lockedParents[0][localID] = struct{}{}
	}
	return localID, true, nil
}

// ensureAutomaticLocalRecording keeps the provider recording's title separate
// from any release-track title override.
// The caller locks the resolved recording identities in canonical order.
func ensureAutomaticLocalRecording(ctx context.Context, tx bun.Tx, providerID, providerRecordingID uuid.UUID, title, policy string, bindings matchingBindingChanges) (uuid.UUID, bool, error) {
	var localID uuid.UUID
	var method string
	err := tx.NewRaw(`SELECT local_recording_id,method FROM provider_local_recording
		WHERE provider_id=? AND provider_recording_id=? FOR UPDATE`, providerID, providerRecordingID).Scan(ctx, &localID, &method)
	if err == nil {
		if method != "automatic" {
			return uuid.Nil, false, ErrMatchingManualProtection
		}
		return localID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, fmt.Errorf("apply matching operation: read local recording mapping: %w", err)
	}
	localID = uuid.New()
	if err := insertLocalCatalogOwner(ctx, tx, "local_recording", localID, `INSERT INTO local_recording(id,title) VALUES (?,?)`, localID, title); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching operation: create local recording: %w", err)
	}
	if err := insertMatchingBinding(ctx, tx, "recording", providerID, providerRecordingID, localID, "automatic", policy); err != nil {
		return uuid.Nil, false, fmt.Errorf("apply matching operation: map provider recording: %w", err)
	}
	bindings.add("recording", providerID, localID, providerRecordingID)
	return localID, true, nil
}

func writeProjectedMatchingMetadata(ctx context.Context, tx bun.Tx, table string, id uuid.UUID, field, entityKey string, sourceID, providerID uuid.UUID, revision string, fieldSource FrozenFieldSource) error {
	evidence, err := json.Marshal(map[string]ProviderFieldEvidence{field: {Authority: fieldSource.Authority, FetchOrder: fieldSource.FetchOrder}})
	if err != nil {
		return err
	}
	return writeMatchingMetadataFromEntity(ctx, tx, table, id, field, entityKey, fieldSource.EntityKind, sourceID, providerID, revision, evidence, "automatic_matching")
}

func materializeProjectedMatchingCredits(ctx context.Context, tx bun.Tx, sourceID, providerID, parentID uuid.UUID, relation string, credits []FrozenArtistCredit, policy, revision string, changes ...matchingBindingChanges) error {
	var bindings matchingBindingChanges
	if len(changes) > 0 {
		bindings = changes[0]
	}
	parentColumn := map[string]string{"release_artist": "release_id", "recording_artist": "recording_id", "track_artist": "track_id"}[relation]
	if parentColumn == "" {
		return fmt.Errorf("apply matching operation: invalid frozen artist relation")
	}
	providerArtistIDs := make(map[string]uuid.UUID, len(credits))
	for _, credit := range credits {
		key := strings.ToLower(strings.TrimSpace(credit.ArtistProviderKey))
		if key == "" {
			return ErrIncomingMatchConflict
		}
		if _, exists := providerArtistIDs[key]; exists {
			continue
		}
		var providerArtistID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM provider_artist WHERE provider_id=? AND provider_key=?`, providerID, key).Scan(ctx, &providerArtistID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			return fmt.Errorf("apply matching operation: resolve frozen artist identity: %w", err)
		}
		providerArtistID, err := resolveMatchingAlias(ctx, tx, providerID, providerArtistID, "artist")
		if err != nil {
			return err
		}
		providerArtistIDs[key] = providerArtistID
	}
	orderedIDs := make([]uuid.UUID, 0, len(providerArtistIDs))
	for _, id := range providerArtistIDs {
		orderedIDs = append(orderedIDs, id)
	}
	sort.Slice(orderedIDs, func(i, j int) bool { return orderedIDs[i].String() < orderedIDs[j].String() })
	for _, id := range orderedIDs {
		if err := lockAutomaticBinding(ctx, tx, "artist", providerID, id); err != nil {
			return err
		}
	}
	for _, credit := range credits {
		providerArtistID := providerArtistIDs[strings.ToLower(credit.ArtistProviderKey)]
		var artistID uuid.UUID
		var method string
		err := tx.NewRaw(`SELECT local_artist_id,method FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=? FOR UPDATE`, providerID, providerArtistID).Scan(ctx, &artistID, &method)
		if errors.Is(err, sql.ErrNoRows) {
			name := credit.ArtistName
			if strings.TrimSpace(name) == "" {
				name = credit.Name
			}
			if strings.TrimSpace(name) == "" {
				return ErrIncomingMatchConflict
			}
			artistID = uuid.New()
			sourceKind, sourceKey, field := "artist", credit.ArtistProviderKey, "artist-credit"
			ev := ProviderFieldEvidence{}
			if credit.Source != nil {
				sourceKind, sourceKey, field = credit.Source.EntityKind, credit.Source.ProviderKey, credit.Source.Field
				ev = ProviderFieldEvidence{Authority: credit.Source.Authority, FetchOrder: credit.Source.FetchOrder}
			}
			if credit.ArtistNameSource != nil {
				sourceKind, sourceKey, field = credit.ArtistNameSource.EntityKind, credit.ArtistNameSource.ProviderKey, credit.ArtistNameSource.Field
				ev = ProviderFieldEvidence{Authority: credit.ArtistNameSource.Authority, FetchOrder: credit.ArtistNameSource.FetchOrder}
			}
			provenance, marshalErr := encodeMatchedArtistMetadata(map[string]any{"automatic_matching": map[string]any{"source_id": sourceID, "provider_id": providerID, "provider_artist_id": providerArtistID, "projection_revision": revision, "policy_version": policy, "source_entity_id": sourceKey, "field_evidence": map[string]ProviderFieldEvidence{field: ev}, "name_source": field, "provider_fields_reference": map[string]any{"entity_kind": sourceKind, "provider_key": sourceKey, "fields": []string{field}}}}, credit.ArtistSortName, "sort-name", credit.ArtistProviderKey)
			if marshalErr != nil {
				return marshalErr
			}
			if err := writeLocalLibraryOwner(ctx, tx, "artist", `INSERT INTO local_artist(id,name,metadata) VALUES (?,?,?::jsonb)`, artistID, name, string(provenance)); err != nil {
				return err
			}
			if err := insertMatchingBinding(ctx, tx, "artist", providerID, providerArtistID, artistID, "automatic", policy); err != nil {
				return err
			}
			bindings.add("artist", providerID, artistID, providerArtistID)
		} else if err != nil {
			return fmt.Errorf("apply matching operation: read frozen artist mapping: %w", err)
		} else if method != "automatic" && method != "manual" {
			return ErrMatchingManualProtection
		}
		if err := writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET catalog_visible=true WHERE id=? AND catalog_visible IS FALSE`, artistID); err != nil {
			return fmt.Errorf("apply matching operation: reactivate local artist: %w", err)
		}
		if err := writeLocalLibraryCredit(ctx, tx, parentColumn, `INSERT INTO `+relation+`(`+parentColumn+`,position,artist_id,name,name_join_phrase) VALUES (?,?,?,?,?) ON CONFLICT DO NOTHING`, parentID, credit.Position, artistID, credit.Name, credit.JoinPhrase); err != nil {
			return fmt.Errorf("apply matching operation: add frozen artist credit: %w", err)
		}
	}
	return nil
}
