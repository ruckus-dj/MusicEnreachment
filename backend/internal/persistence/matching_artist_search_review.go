package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

func acceptedArtistSearchNamespace(ctx context.Context, tx bun.Tx, runID uuid.UUID, request json.RawMessage,
	provenance matchingAcquisitionResponseProvenance, source matchingAcquisitionSourceFence,
) (string, error) {
	var namespace string
	err := tx.NewRaw(`SELECT source.namespace
		FROM matching_run run
		JOIN provider_source source ON source.id=run.provider_source_id
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id
		JOIN operation child ON child.id=dependency.request_id
		WHERE run.id=? AND dependency.request_id=? AND dependency.cache_key=?
		AND dependency.terminal_outcome='succeeded' AND dependency.settled_at IS NOT NULL
		AND child.state='succeeded' AND child.kind='provider_artist_search' AND child.provider_execution_epoch>0
		AND child.provider_source_id=run.provider_source_id
		AND child.provider_configuration_identity=run.provider_configuration_identity
		AND child.provider_cache_key=dependency.cache_key AND child.input_snapshot=?::jsonb
		AND source.id=? AND source.provider_id=? AND source.endpoint=?
		AND source.configuration_identity=? AND run.provider_configuration_identity=?`,
		runID, provenance.RequestID, provenance.CacheKey, string(request), source.SourceID, source.ProviderID, source.Endpoint, source.Identity, source.Identity).
		Scan(ctx, &namespace)
	if err != nil {
		return "", fmt.Errorf("accepted artist-search receipt has invalid or foreign terminal authority: %w", err)
	}
	if namespace == "" {
		return "", fmt.Errorf("accepted artist-search receipt source is invalid")
	}
	return namespace, nil
}

// persistAutomaticArtistSearchReview turns only an accepted automatic artist
// search with no usable result into the existing evaluated review contract.
// It runs in the caller's park transaction so neither half can become visible
// without the other.
func persistAutomaticArtistSearchReview(
	ctx context.Context,
	tx bun.Tx,
	runID uuid.UUID,
	intent MatchingAcquisitionIntent,
	request json.RawMessage,
	provenance matchingAcquisitionResponseProvenance,
	payload json.RawMessage,
	source matchingAcquisitionSourceFence,
	canonicalDeps *MatchingCanonicalDependencies,
	card *matchingArtistCardReviewEvidence,
) error {
	if intent.SchemaVersion != matchingAutomaticAcquisitionIntentVersion || len(intent.CapturedMembers) == 0 ||
		!intent.EvaluationRevisionCaptured || provenance.RequestID == uuid.Nil || provenance.CacheKey == "" || len(payload) == 0 {
		return fmt.Errorf("automatic artist-search review evidence is incomplete")
	}
	if intent.ExpectedEvaluationRevision != nil && *intent.ExpectedEvaluationRevision == "" {
		return fmt.Errorf("expected evaluation revision is invalid")
	}
	var target struct {
		GroupID           uuid.UUID `json:"group_id"`
		Revision          string    `json:"group_revision"`
		AuthorityRevision int64     `json:"authority_revision"`
		Members           []struct {
			VariantID domain.MediaVariantID            `json:"variant_id"`
			Locations []IncomingGroupingMemberLocation `json:"locations"`
		} `json:"members"`
	}
	var storedTarget struct {
		TargetCapture json.RawMessage `bun:"target_capture"`
		TargetDigest  []byte          `bun:"target_capture_digest"`
	}
	if err := tx.NewRaw(`SELECT target_capture,target_capture_digest FROM matching_run_target WHERE run_id=?`, runID).Scan(ctx, &storedTarget); err != nil {
		return fmt.Errorf("read immutable target capture: %w", err)
	}
	targetRaw := storedTarget.TargetCapture
	targetDigest := storedTarget.TargetDigest
	canonicalTarget, digest, err := automaticArtistTargetCaptureDigest(targetRaw)
	if err != nil || !equalDigest(digest[:], targetDigest) || json.Unmarshal(canonicalTarget, &target) != nil || target.GroupID == uuid.Nil || target.Revision == "" || len(target.Members) == 0 {
		return fmt.Errorf("immutable target capture is invalid")
	}
	searchDigest := sha256.Sum256(payload)
	if fmt.Sprintf("%x", searchDigest[:]) != provenance.PayloadSHA {
		return fmt.Errorf("accepted search digest changed")
	}
	if len(intent.InitialProviderInputs) != 1 {
		return fmt.Errorf("accepted artist-search receipt has no unique admitted request")
	}
	initial := intent.InitialProviderInputs[0]
	if initial.Kind != "provider_artist_search" || initial.OperationID != provenance.RequestID ||
		initial.CacheKey != provenance.CacheKey || !matchingJSONEqual(initial.Input, request) {
		return fmt.Errorf("accepted artist-search receipt does not belong to the admitted request")
	}
	receipt, err := validateAcceptedMatchingArtistResponse(ctx, tx, runID, provenance)
	if err != nil {
		return fmt.Errorf("accepted artist-search receipt is missing, foreign, or invalid: %w", err)
	}
	if receipt.Kind != "provider_artist_search" || !matchingJSONEqual(receipt.Payload, payload) {
		return fmt.Errorf("accepted artist-search receipt payload or kind differs from review evidence")
	}
	namespace, err := acceptedArtistSearchNamespace(ctx, tx, runID, request, provenance, source)
	if err != nil {
		return err
	}
	var currentMembers []struct {
		VariantID domain.IncomingMemberID `bun:"variant_id"`
	}
	if err := tx.NewRaw(`SELECT variant_id FROM incoming_group_member WHERE group_id=? ORDER BY variant_id`, target.GroupID).Scan(ctx, &currentMembers); err != nil {
		return fmt.Errorf("read current group members: %w", err)
	}
	if len(currentMembers) != len(target.Members) {
		return fmt.Errorf("current group differs from target capture")
	}
	memberCapture := make(map[domain.MediaVariantID]MatchingAcquisitionCapturedMember, len(intent.CapturedMembers))
	for _, member := range intent.CapturedMembers {
		if member.WorkID == uuid.Nil || !json.Valid(member.Tags) {
			return fmt.Errorf("captured member metadata is invalid")
		}
		if _, exists := memberCapture[member.MemberID]; exists {
			return fmt.Errorf("captured member metadata is duplicated")
		}
		memberCapture[member.MemberID] = member
	}
	if len(memberCapture) != len(target.Members) {
		return fmt.Errorf("captured metadata does not cover target members")
	}
	proposalFiles := make([]map[string]any, 0, len(target.Members))
	locationsByMember := make(map[domain.MediaVariantID][]IncomingGroupingMemberLocation, len(target.Members))
	for index, member := range target.Members {
		if domain.MediaMember(member.VariantID) != currentMembers[index].VariantID {
			return fmt.Errorf("current group member differs from target capture")
		}
		metadata, ok := memberCapture[member.VariantID]
		if !ok || len(member.Locations) == 0 {
			return fmt.Errorf("target member metadata or locations are missing")
		}
		for _, location := range member.Locations {
			if location.VariantID != domain.MediaMember(member.VariantID) || location.RootID == uuid.Nil || location.LocationID == uuid.Nil || location.WorkID == uuid.Nil {
				return fmt.Errorf("target member location fence is invalid")
			}
			locationsByMember[member.VariantID] = append(locationsByMember[member.VariantID], location)
		}
		var rawTags map[string][]string
		if err := json.Unmarshal(metadata.Tags, &rawTags); err != nil || rawTags == nil {
			return fmt.Errorf("captured raw tags are invalid")
		}
		proposalFiles = append(proposalFiles, map[string]any{"file_member_id": member.VariantID, "raw_tags": rawTags, "diagnostics": []any{}})
	}
	for memberID := range memberCapture {
		found := false
		for _, member := range target.Members {
			if member.VariantID == memberID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("captured metadata contains non-target members")
		}
	}
	var requestObject map[string]any
	if err := json.Unmarshal(request, &requestObject); err != nil || requestObject == nil {
		return fmt.Errorf("accepted artist-search request is invalid")
	}
	reviewProposal, err := json.Marshal(map[string]any{"version": 1, "group_id": target.GroupID, "selected_release": nil, "releases": []any{}, "files": proposalFiles})
	if err != nil {
		return fmt.Errorf("encode review proposal: %w", err)
	}
	evidenceObject := map[string]any{
		"evaluation_decision":    map[string]any{"version": MatchingDecisionVersion, "group_id": target.GroupID, "outcome": "review", "selected_release": nil, "assignments": []any{}},
		"review_proposal":        json.RawMessage(reviewProposal),
		"accepted_artist_search": map[string]any{"request_id": provenance.RequestID, "cache_key": provenance.CacheKey, "request": requestObject, "payload_sha256": provenance.PayloadSHA, "payload_base64": base64.StdEncoding.EncodeToString(payload)},
	}
	if card != nil {
		evidenceObject["accepted_artist_card"] = map[string]any{"request_id": card.Provenance.RequestID, "cache_key": card.Provenance.CacheKey, "payload_sha256": card.Provenance.PayloadSHA, "payload_base64": base64.StdEncoding.EncodeToString(card.Payload)}
	}
	evidence, err := json.Marshal(evidenceObject)
	if err != nil {
		return fmt.Errorf("encode artist-search review evidence: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+target.GroupID.String()); err != nil {
		return fmt.Errorf("lock prior evaluation revision: %w", err)
	}
	var prior sql.NullString
	priorErr := tx.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, target.GroupID).Scan(ctx, &prior)
	if priorErr != nil && priorErr != sql.ErrNoRows {
		return fmt.Errorf("read prior evaluation revision: %w", priorErr)
	}
	if priorErr == sql.ErrNoRows {
		prior.Valid = false
	}
	if intent.ExpectedEvaluationRevision == nil {
		if prior.Valid {
			return fmt.Errorf("evaluation revision changed since automatic artist admission")
		}
	} else if !prior.Valid || prior.String != *intent.ExpectedEvaluationRevision {
		return fmt.Errorf("evaluation revision changed since automatic artist admission")
	}
	var groupingEpoch int64
	if err := tx.NewRaw(`SELECT revision FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &groupingEpoch); err != nil {
		return fmt.Errorf("read grouping epoch: %w", err)
	}
	providerFences, _ := json.Marshal(map[string]any{"release_keys": []string{}, "accepted_artist_search": map[string]any{"request_id": provenance.RequestID, "cache_key": provenance.CacheKey, "payload_sha256": provenance.PayloadSHA}})
	if canonicalDeps != nil {
		if canonicalDeps.Scope.ProviderSourceID != source.SourceID || canonicalDeps.Scope.ConfigurationIdentity != source.Identity {
			return fmt.Errorf("canonical review dependency scope differs from source")
		}
		if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *canonicalDeps); err != nil {
			return fmt.Errorf("canonical review dependencies changed: %w", err)
		}
	}
	if _, err := tx.NewRaw(`DELETE FROM incoming_match_evaluation WHERE group_id=?`, target.GroupID).Exec(ctx); err != nil {
		return fmt.Errorf("remove prior evaluation: %w", err)
	}
	evaluationRevision := uuid.NewString()
	if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation
		(group_id,evaluation_revision,evaluation_evidence,group_revision,groups_revision,grouping_epoch,
		provider_source_id,provider_id,provider_configuration_identity,provider_namespace,provider_endpoint,cache_key,cache_revision,
		provider_snapshot_revision,provider_fences,matching_authority_mode,matching_authority_revision,result_kind,fence_version,target_run_id,target_capture,target_capture_digest,canonical_dependencies)
		VALUES (?,?,?::jsonb,?,?,?,?,?,?,?,?,?,?,?,?::jsonb,'automatic',?,?,2,?,?,?,?::jsonb)`, target.GroupID, evaluationRevision, string(evidence), target.Revision,
		target.Revision, groupingEpoch, source.SourceID, source.ProviderID, source.Identity, namespace, source.Endpoint,
		provenance.CacheKey, receipt.Revision, provenance.PayloadSHA, string(providerFences), target.AuthorityRevision, MatchingProviderFencedResultKind, runID, string(canonicalTarget), targetDigest, canonicalDependenciesJSON(canonicalDeps)).Exec(ctx); err != nil {
		return fmt.Errorf("insert evaluated review header: %w", err)
	}
	if err := insertMatchingCanonicalDependencyIndex(ctx, tx, target.GroupID, evaluationRevision, canonicalDeps); err != nil {
		return fmt.Errorf("index canonical review dependencies: %w", err)
	}
	for _, member := range target.Members {
		metadata := memberCapture[member.VariantID]
		if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation_member(group_id,file_member_id,work_id)
			VALUES (?,?,?)`, target.GroupID, member.VariantID, metadata.WorkID).Exec(ctx); err != nil {
			return fmt.Errorf("copy evaluated review member: %w", err)
		}
		for _, location := range locationsByMember[member.VariantID] {
			if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation_location
				(group_id,file_member_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
				VALUES (?,?,?,?,?,?,?,?,?)`, target.GroupID, member.VariantID, location.RootID, location.LocationID,
				location.ConfiguredPath, location.InventoryPath, location.RelativePath, location.SizeBytes, fileversion.NormalizeMTime(location.Mtime)).Exec(ctx); err != nil {
				return fmt.Errorf("copy evaluated review location: %w", err)
			}
		}
	}
	return notifyIncomingGroups(ctx, tx, false, false, target.GroupID)
}
