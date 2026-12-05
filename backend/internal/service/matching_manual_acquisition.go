package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/matchingpolicy"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingCanonicalSnapshotReader interface {
	GetCanonicalMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error)
}

var errManualReviewUnprovable = errors.New("manual matching review is unprovable")

// PrepareManualReleaseLookup evaluates a single explicitly selected release
// from its accepted lookup response. It reuses the regular diagnostic kernel,
// but records manual authority separately from the kernel's decision.
func (evaluator *MatchingEvaluationService) PrepareManualReleaseLookup(
	ctx context.Context,
	snapshot persistence.ManualMatchingRunSnapshot,
) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	if snapshot.RequestID == uuid.Nil || snapshot.RunID == uuid.Nil || snapshot.GroupID == uuid.Nil ||
		snapshot.SelectedReleaseMBID == uuid.Nil || snapshot.LookupOperationID == uuid.Nil ||
		snapshot.CacheKey != "release-lookup:"+strings.ToLower(snapshot.SelectedReleaseMBID.String()) ||
		snapshot.Pending || len(snapshot.AcceptedPayloadSHA256) != sha256.Size*2 {
		return prepared, fmt.Errorf("manual matching lookup is not accepted")
	}
	if _, err := hex.DecodeString(snapshot.AcceptedPayloadSHA256); err != nil {
		return prepared, fmt.Errorf("manual matching lookup payload digest is invalid")
	}
	if _, err := hex.DecodeString(snapshot.AcceptedProjectionSHA256); err != nil || len(snapshot.AcceptedProjectionSHA256) != sha256.Size*2 ||
		snapshot.AcceptedProviderSourceID == uuid.Nil || snapshot.AcceptedConfigurationID == "" {
		return prepared, fmt.Errorf("manual matching accepted projection seal is invalid")
	}
	if snapshot.CanonicalDependencies == nil {
		return prepared, fmt.Errorf("manual matching canonical receipt is stale; reacquire the release")
	}
	config, err := evaluator.config.GetMusicBrainzConfig(ctx)
	if err != nil {
		return prepared, err
	}
	if config.Identity == "" {
		return prepared, fmt.Errorf("manual matching provider configuration is unavailable")
	}
	canonicalReader, ok := evaluator.provider.(matchingCanonicalSnapshotReader)
	if !ok {
		return prepared, fmt.Errorf("manual matching canonical snapshot reader is unavailable")
	}
	providerSnapshot, err := canonicalReader.GetCanonicalMusicBrainzMatchingSnapshot(ctx, musicBrainzEndpoint(config), config.Identity,
		[]string{snapshot.SelectedReleaseMBID.String()}, []string{snapshot.CacheKey})
	if err != nil {
		return prepared, err
	}
	response := providerSnapshot.Responses[snapshot.CacheKey]
	if len(providerSnapshot.Releases) != 1 || providerSnapshot.Releases[0].ProviderKey != snapshot.SelectedReleaseMBID.String() || !providerSnapshot.Releases[0].Complete || response == nil || len(response.Payload) == 0 {
		return prepared, fmt.Errorf("manual matching accepted release graph is incomplete")
	}
	if !manualCanonicalReceiptMatches(snapshot, providerSnapshot) {
		return prepared, fmt.Errorf("manual matching canonical receipt is stale; reacquire the release")
	}
	return evaluator.prepareManualReleaseReview(ctx, snapshot, providerSnapshot, snapshot.ExpectedEvaluationRevision)
}

// prepareManualReleaseReview builds the same diagnostic evidence for both the
// accepted delivery and a later canonical-only review refresh.
func (evaluator *MatchingEvaluationService) prepareManualReleaseReview(
	ctx context.Context,
	snapshot persistence.ManualMatchingRunSnapshot,
	providerSnapshot persistence.ProviderMatchingSnapshot,
	expectedRevision *string,
) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	var members []persistence.IncomingMatchMemberFence
	if err := json.Unmarshal(snapshot.OriginalMembers, &members); err != nil || len(members) == 0 {
		return prepared, fmt.Errorf("%w: manual matching captured member scope is invalid", errManualReviewUnprovable)
	}
	evidenceKeys := make(map[uuid.UUID][]string, len(members))
	for _, member := range members {
		if member.FileMemberID == uuid.Nil || member.WorkID == uuid.Nil || (len(member.SourceSHA256) != 0 && len(member.SourceSHA256) != sha256.Size) {
			return prepared, fmt.Errorf("%w: manual matching captured member fence is invalid", errManualReviewUnprovable)
		}
		evidenceKeys[member.FileMemberID] = []string{snapshot.CacheKey}
	}
	input := persistence.MatchingAcquisitionEvaluationInput{
		SchemaVersion: 1, GroupIDs: []uuid.UUID{snapshot.GroupID},
		ReleaseIDs:              []string{snapshot.SelectedReleaseMBID.String()},
		EvidenceCacheKeysByFile: evidenceKeys,
	}
	prepared, err := evaluator.prepareSealed(ctx, input, nil, func(_ context.Context, _, _ []string) (persistence.ProviderMatchingSnapshot, error) {
		return providerSnapshot, nil
	}, nil)
	if err != nil {
		return prepared, err
	}
	if len(prepared.ExpectedRevisions) != 1 {
		return PreparedMatchingEvaluation{}, fmt.Errorf("%w: manual matching evaluation revision scope is invalid", errManualReviewUnprovable)
	}
	if !sameOptionalRevision(prepared.ExpectedRevisions[snapshot.GroupID], expectedRevision) {
		return PreparedMatchingEvaluation{}, fmt.Errorf("manual matching evaluation header changed after admission: %w", persistence.ErrIncomingMatchConflict)
	}
	if !matchingpolicy.Supported(prepared.evaluation.PolicyVersion) {
		return PreparedMatchingEvaluation{}, fmt.Errorf("%w: manual matching policy is unsupported", errManualReviewUnprovable)
	}
	// The matching decision remains the actual output of the scoring kernel.
	// The user-selected release is additional, independent authority.
	for index := range prepared.evaluation.Groups {
		group := &prepared.evaluation.Groups[index]
		if group.GroupID != snapshot.GroupID {
			return PreparedMatchingEvaluation{}, fmt.Errorf("%w: manual matching evaluation escaped its captured group", errManualReviewUnprovable)
		}
		group.CanonicalDependencies = snapshot.CanonicalDependencies
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(group.Evidence, &envelope); err != nil || envelope == nil {
			return PreparedMatchingEvaluation{}, fmt.Errorf("%w: manual matching diagnostic evidence is invalid", errManualReviewUnprovable)
		}
		authority, err := json.Marshal(struct {
			Version             int       `json:"version"`
			ExecutionMode       string    `json:"execution_mode"`
			SelectedReleaseMBID uuid.UUID `json:"selected_release_mbid"`
		}{1, "manual_review", snapshot.SelectedReleaseMBID})
		if err != nil {
			return PreparedMatchingEvaluation{}, err
		}
		envelope["manual_authority"] = authority
		lookupEvidence, err := json.Marshal(struct {
			RequestID         uuid.UUID `json:"request_id"`
			GroupID           uuid.UUID `json:"group_id"`
			LookupOperationID uuid.UUID `json:"lookup_operation_id"`
			PayloadSHA256     string    `json:"payload_sha256"`
		}{snapshot.RequestID, snapshot.GroupID, snapshot.LookupOperationID, snapshot.AcceptedPayloadSHA256})
		if err != nil {
			return PreparedMatchingEvaluation{}, err
		}
		envelope["manual_lookup"] = lookupEvidence
		group.Evidence, err = json.Marshal(envelope)
		if err != nil {
			return PreparedMatchingEvaluation{}, fmt.Errorf("encode manual matching authority: %w", err)
		}
	}
	return prepared, nil
}

func manualCanonicalReceiptMatches(run persistence.ManualMatchingRunSnapshot, current persistence.ProviderMatchingSnapshot) bool {
	deps := run.CanonicalDependencies
	if deps == nil || deps.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion ||
		current.Source.ID != run.AcceptedProviderSourceID || current.Source.ConfigurationIdentity != run.AcceptedConfigurationID ||
		deps.Scope.ProviderSourceID != run.AcceptedProviderSourceID || deps.Scope.ConfigurationIdentity != run.AcceptedConfigurationID ||
		!reflect.DeepEqual(current.CanonicalDependencies, deps) {
		return false
	}
	for _, entity := range deps.Entities {
		if entity.Kind == "release" && entity.MBID == run.SelectedReleaseMBID.String() && !entity.Absent && entity.ContentRevision > 0 {
			return true
		}
	}
	return false
}

func sameOptionalRevision(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
