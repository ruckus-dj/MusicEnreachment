package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type manualReviewRefreshEvidence struct {
	Authority struct {
		Version             int       `json:"version"`
		ExecutionMode       string    `json:"execution_mode"`
		SelectedReleaseMBID uuid.UUID `json:"selected_release_mbid"`
	} `json:"manual_authority"`
	Lookup struct {
		RequestID         uuid.UUID `json:"request_id"`
		GroupID           uuid.UUID `json:"group_id"`
		LookupOperationID uuid.UUID `json:"lookup_operation_id"`
		PayloadSHA256     string    `json:"payload_sha256"`
	} `json:"manual_lookup"`
}

// LoadCanonicalManualMatchingReviewRefresh locates the immutable manual
// admission behind the exact review observed by the canonical drift scanner.
// Publication must repeat all checks under the mutation and evaluation gates.
func (repository *SetupManagerRepository) LoadCanonicalManualMatchingReviewRefresh(ctx context.Context, drift MatchingCanonicalReviewDrift) (ManualMatchingRunSnapshot, bool, error) {
	if drift.GroupID == uuid.Nil || drift.EvaluationRevision == "" ||
		(drift.AuthorityMode != "automatic" && drift.AuthorityMode != "manual") {
		return ManualMatchingRunSnapshot{}, false, nil
	}
	var row struct {
		RunID         uuid.UUID `bun:"target_run_id"`
		Evidence      []byte    `bun:"evaluation_evidence"`
		Dependencies  []byte    `bun:"canonical_dependencies"`
		SourceID      uuid.UUID `bun:"provider_source_id"`
		Configuration string    `bun:"provider_configuration_identity"`
		GroupRevision string    `bun:"group_revision"`
	}
	err := repository.db.NewRaw(`SELECT run.id AS target_run_id,h.evaluation_evidence,h.canonical_dependencies,
		h.provider_source_id,h.provider_configuration_identity,h.group_revision
		FROM incoming_match_evaluation h
		JOIN manual_matching_admission admission ON admission.group_id=h.group_id
			AND admission.request_id::text=h.evaluation_evidence->'manual_lookup'->>'request_id'
		JOIN matching_run run ON run.id=admission.run_id
		JOIN manual_matching_lookup_seal seal ON seal.request_id=admission.request_id
			AND seal.lookup_operation_id=admission.lookup_operation_id AND seal.cache_key=admission.cache_key
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id
			AND dependency.request_id=seal.lookup_operation_id AND dependency.cache_key=seal.cache_key
		JOIN operation lookup ON lookup.id=seal.lookup_operation_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=h.group_id
		WHERE h.group_id=? AND h.evaluation_revision=? AND h.matching_authority_mode='manual_review'
		AND h.fence_version=1 AND h.target_run_id IS NULL AND h.frozen_authority_version IS NULL AND NOT h.canonical_review_stale
		AND h.canonical_dependencies IS NOT NULL AND COALESCE(a.mode,'automatic')=?
		AND COALESCE(a.revision,0)=? AND run.state='succeeded'
		AND h.group_revision=admission.group_revision AND seal.sealed_at IS NOT NULL
		AND dependency.terminal_outcome='succeeded' AND lookup.state='succeeded'
		AND run.quiesced_at IS NULL AND run.active_river_job_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
			WHERE d.run_id=run.id AND d.consumed_at IS NULL AND j.finalized_at IS NULL)`,
		drift.GroupID, drift.EvaluationRevision, drift.AuthorityMode, drift.AuthorityRevision).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManualMatchingRunSnapshot{}, false, nil
	}
	if err != nil {
		return ManualMatchingRunSnapshot{}, false, fmt.Errorf("load canonical manual review: %w", err)
	}
	var evidence manualReviewRefreshEvidence
	var previous MatchingCanonicalDependencies
	if json.Unmarshal(row.Evidence, &evidence) != nil || json.Unmarshal(row.Dependencies, &previous) != nil ||
		!canonicalDependenciesValid(previous) || evidence.Authority.Version != 1 ||
		evidence.Authority.ExecutionMode != "manual_review" || evidence.Lookup.RequestID == uuid.Nil ||
		evidence.Lookup.GroupID != drift.GroupID {
		return ManualMatchingRunSnapshot{}, false, nil
	}
	snapshot, found, err := repository.GetManualReleaseMatchingRun(ctx, evidence.Lookup.RequestID)
	if err != nil || !found {
		return ManualMatchingRunSnapshot{}, false, err
	}
	if snapshot.GroupRevision != row.GroupRevision || !manualReviewRefreshSnapshotMatches(snapshot, row.RunID, row.SourceID, row.Configuration, evidence, previous) {
		return ManualMatchingRunSnapshot{}, false, nil
	}
	return snapshot, true, nil
}

func manualReviewRefreshSnapshotMatches(snapshot ManualMatchingRunSnapshot, runID, sourceID uuid.UUID, configuration string, evidence manualReviewRefreshEvidence, previous MatchingCanonicalDependencies) bool {
	if evidence.Authority.Version != 1 || evidence.Authority.ExecutionMode != "manual_review" ||
		!canonicalDependenciesValid(previous) || snapshot.Pending || snapshot.RunID != runID || snapshot.GroupID != evidence.Lookup.GroupID ||
		snapshot.RequestID != evidence.Lookup.RequestID || snapshot.LookupOperationID != evidence.Lookup.LookupOperationID ||
		snapshot.SelectedReleaseMBID == uuid.Nil || snapshot.SelectedReleaseMBID != evidence.Authority.SelectedReleaseMBID ||
		snapshot.CacheKey != "release-lookup:"+strings.ToLower(snapshot.SelectedReleaseMBID.String()) ||
		snapshot.AcceptedProviderSourceID != sourceID || snapshot.AcceptedConfigurationID != configuration ||
		sourceID == uuid.Nil || configuration == "" || snapshot.CanonicalDependencies == nil ||
		!canonicalDependenciesValid(*snapshot.CanonicalDependencies) ||
		snapshot.CanonicalDependencies.Scope != previous.Scope ||
		previous.Scope.ProviderSourceID != sourceID || previous.Scope.ConfigurationIdentity != configuration ||
		len(mustDecodeSHA256(snapshot.AcceptedPayloadSHA256)) != sha256.Size ||
		len(mustDecodeSHA256(snapshot.AcceptedProjectionSHA256)) != sha256.Size ||
		!equalDigest(mustDecodeSHA256(snapshot.AcceptedPayloadSHA256), mustDecodeSHA256(evidence.Lookup.PayloadSHA256)) {
		return false
	}
	selected := snapshot.SelectedReleaseMBID.String()
	for _, deps := range []*MatchingCanonicalDependencies{snapshot.CanonicalDependencies, &previous} {
		found := false
		for _, ref := range deps.Entities {
			if ref.Kind == "release" && ref.MBID == selected && !ref.Absent && ref.ContentRevision > 0 {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	var members []IncomingMatchMemberFence
	return json.Unmarshal(snapshot.OriginalMembers, &members) == nil && len(members) > 0
}

// PublishCanonicalManualMatchingReviewRefresh replaces review evidence only.
// The original manual admission and its lookup seal remain immutable.
func (repository *SetupManagerRepository) PublishCanonicalManualMatchingReviewRefresh(ctx context.Context, drift MatchingCanonicalReviewDrift, snapshot ManualMatchingRunSnapshot, evaluation IncomingMatchEvaluation) (bool, error) {
	if drift.GroupID == uuid.Nil || drift.EvaluationRevision == "" ||
		(drift.AuthorityMode != "automatic" && drift.AuthorityMode != "manual") ||
		snapshot.GroupID != drift.GroupID || snapshot.RunID == uuid.Nil || snapshot.RequestID == uuid.Nil ||
		snapshot.CanonicalDependencies == nil || !canonicalDependenciesValid(*snapshot.CanonicalDependencies) {
		return false, nil
	}
	if err := validateIncomingMatchEvaluationStructure(evaluation, false); err != nil {
		return false, err
	}
	if evaluation.ScopeVersion != 4 || evaluation.TargetFenceVersion != 0 ||
		len(evaluation.Groups) != 1 || evaluation.Groups[0].GroupID != drift.GroupID ||
		evaluation.Groups[0].GroupRevision != snapshot.GroupRevision ||
		evaluation.Groups[0].CanonicalDependencies == nil ||
		!canonicalDependenciesValid(*evaluation.Groups[0].CanonicalDependencies) ||
		evaluation.Groups[0].CanonicalDependencies.Scope != snapshot.CanonicalDependencies.Scope {
		return false, nil
	}
	// Copy the group slice before attaching the review-only marker or historical
	// receipt, so the caller's evaluated graph is never modified.
	evaluation.Groups = append([]IncomingMatchGroupEvaluation(nil), evaluation.Groups...)
	evidence, err := markMatchingProviderRefreshReview(evaluation.Groups[0].Evidence)
	if err != nil {
		return false, err
	}
	evaluation.Groups[0].Evidence = evidence
	evaluation.MatchingAuthorityMode = "manual_review"
	evaluation.MatchingAuthorityRevisions = map[uuid.UUID]int64{drift.GroupID: drift.AuthorityRevision}

	changed := false
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		var run matchingPublisherRunPlan
		var capturedAuthority int64
		var runPlanDigest, admissionPlanDigest []byte
		err := tx.NewRaw(`SELECT run.immutable_plan,run.grouping_epoch,run.policy_version,run.provider_source_id,
			run.provider_configuration_identity,run.fence_version,target.authority_revision,run.plan_digest,admission.plan_digest
			FROM matching_run run
			JOIN manual_matching_admission admission ON admission.run_id=run.id
			JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=admission.group_id
			WHERE run.id=? AND admission.request_id=? AND admission.group_id=? AND run.state='succeeded'
			AND run.quiesced_at IS NULL AND run.active_river_job_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
				WHERE d.run_id=run.id AND d.consumed_at IS NULL AND j.finalized_at IS NULL)`,
			snapshot.RunID, snapshot.RequestID, drift.GroupID).Scan(ctx, &run.Plan, &run.GroupingEpoch, &run.PolicyVersion,
			&run.ProviderSourceID, &run.ConfigurationIdentity, &run.FenceVersion, &capturedAuthority, &runPlanDigest, &admissionPlanDigest)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return fmt.Errorf("publish canonical manual review: read run: %w", err)
		}
		if capturedAuthority != drift.AuthorityRevision || run.PolicyVersion != evaluation.PolicyVersion ||
			len(runPlanDigest) != sha256.Size || !equalDigest(runPlanDigest, admissionPlanDigest) {
			return ErrIncomingMatchConflict
		}
		validate := func(ctx context.Context, tx bun.Tx, candidate IncomingMatchEvaluation) error {
			authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, drift.GroupID)
			if err != nil {
				return err
			}
			if authority.Mode != drift.AuthorityMode || authority.Revision != drift.AuthorityRevision {
				return ErrIncomingMatchConflict
			}
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
				return fmt.Errorf("publish canonical manual review: lock provider configuration: %w", err)
			}
			// Exclusive source locking also fences insertion of previously absent
			// canonical entities while checking whether the old witness drifted.
			var sourceID uuid.UUID
			if err := tx.NewRaw(`SELECT id FROM provider_source WHERE id=? FOR UPDATE`, snapshot.AcceptedProviderSourceID).Scan(ctx, &sourceID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrIncomingMatchConflict
				}
				return err
			}
			if err := lockAndValidateMatchProvider(ctx, tx, candidate); err != nil {
				return err
			}
			graph, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, candidate.Provider.Endpoint,
				candidate.Provider.ConfigurationIdentity, []string{snapshot.SelectedReleaseMBID.String()}, nil, false)
			if err != nil || graph.CanonicalDependencies == nil ||
				!reflect.DeepEqual(graph.CanonicalDependencies, candidate.Groups[0].CanonicalDependencies) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return ErrIncomingMatchConflict
			}
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+drift.GroupID.String()); err != nil {
				return fmt.Errorf("publish canonical manual review: lock evaluation: %w", err)
			}
			var header struct {
				Revision      string    `bun:"evaluation_revision"`
				GroupRevision string    `bun:"group_revision"`
				Evidence      []byte    `bun:"evaluation_evidence"`
				Dependencies  []byte    `bun:"canonical_dependencies"`
				SourceID      uuid.UUID `bun:"provider_source_id"`
				Configuration string    `bun:"provider_configuration_identity"`
			}
			err = tx.NewRaw(`SELECT evaluation_revision,group_revision,evaluation_evidence,canonical_dependencies,
				provider_source_id,provider_configuration_identity FROM incoming_match_evaluation
				WHERE group_id=? AND evaluation_revision=? AND matching_authority_mode='manual_review'
				AND fence_version=1 AND target_run_id IS NULL AND frozen_authority_version IS NULL
				AND NOT canonical_review_stale FOR UPDATE`, drift.GroupID, drift.EvaluationRevision).Scan(ctx, &header)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			if err != nil {
				return fmt.Errorf("publish canonical manual review: read evaluation: %w", err)
			}
			var oldEvidence manualReviewRefreshEvidence
			var oldDeps MatchingCanonicalDependencies
			if json.Unmarshal(header.Evidence, &oldEvidence) != nil || json.Unmarshal(header.Dependencies, &oldDeps) != nil ||
				header.GroupRevision != snapshot.GroupRevision ||
				!manualReviewRefreshSnapshotMatches(snapshot, snapshot.RunID, header.SourceID, header.Configuration, oldEvidence, oldDeps) {
				return ErrIncomingMatchConflict
			}
			var oldMembers []IncomingMatchMemberFence
			if err := tx.NewRaw(`SELECT file_member_id,work_id,source_sha256 FROM incoming_match_evaluation_member
				WHERE group_id=? ORDER BY file_member_id`, drift.GroupID).Scan(ctx, &oldMembers); err != nil {
				return fmt.Errorf("publish canonical manual review: read evaluation members: %w", err)
			}
			var admittedMembers []IncomingMatchMemberFence
			if json.Unmarshal(snapshot.OriginalMembers, &admittedMembers) != nil || !sameManualMembers(oldMembers, admittedMembers) {
				return ErrIncomingMatchConflict
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, oldDeps); err == nil {
				return ErrIncomingMatchConflict
			} else if !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
				return err
			}
			// The validator authenticates the historical seal, not the current
			// graph. Preserve the current dependencies for the actual write.
			historical := candidate
			historical.Groups = append([]IncomingMatchGroupEvaluation(nil), candidate.Groups...)
			historical.Groups[0].CanonicalDependencies = snapshot.CanonicalDependencies
			historical.ExpectedGroupingEpoch = run.GroupingEpoch
			if err := validateManualMatchingPlanEvaluation(ctx, tx, snapshot.RunID, run, historical); err != nil {
				return ErrIncomingMatchConflict
			}
			historical.Groups[0].Evidence = header.Evidence
			if err := validateManualMatchingPlanEvaluation(ctx, tx, snapshot.RunID, run, historical); err != nil {
				return ErrIncomingMatchConflict
			}
			// Verify the supplied projection digest as well; the plan validator
			// checks the seal's shape, but does not compare this snapshot field.
			var payload, projection []byte
			var members []byte
			var cacheRevision *string
			err = tx.NewRaw(`SELECT seal.payload_sha256,seal.projection_sha256,seal.cache_revision,admission.original_members
				FROM manual_matching_admission admission JOIN manual_matching_lookup_seal seal ON seal.request_id=admission.request_id
				WHERE admission.request_id=? AND admission.run_id=? AND seal.sealed_at IS NOT NULL FOR SHARE OF admission,seal`,
				snapshot.RequestID, snapshot.RunID).Scan(ctx, &payload, &projection, &cacheRevision, &members)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrIncomingMatchConflict
				}
				return err
			}
			if hex.EncodeToString(payload) != snapshot.AcceptedPayloadSHA256 ||
				hex.EncodeToString(projection) != snapshot.AcceptedProjectionSHA256 ||
				!equalOptionalString(cacheRevision, snapshot.AcceptedCacheRevision) || !matchingJSONEqual(members, snapshot.OriginalMembers) {
				return ErrIncomingMatchConflict
			}
			return nil
		}
		expected := map[uuid.UUID]*string{drift.GroupID: &drift.EvaluationRevision}
		if err := replaceIncomingMatchesTx(ctx, tx, evaluation, expected, "manual_review", validate); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		return false, nil
	}
	return changed, err
}
