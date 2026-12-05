package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

// CanonicalFallbackMatchingReviewScope retains the original publication
// authority alongside the ordered immutable calculation inputs. Publication
// must independently recheck the drift witness and current authority.
type CanonicalFallbackMatchingReviewScope struct {
	Seal          MatchingFallbackSealAuthority
	History       []MatchingFallbackCalculationContext
	PairThreshold string
}

// CanonicalFallbackMatchingReviewStage is the current proof for one consulted
// historical search stage. It is not a new acquisition receipt.
type CanonicalFallbackMatchingReviewStage struct {
	Reference    MatchingFallbackSealCalculationReference
	Shortlist    MatchingAcceptedShortlist
	Dependencies MatchingCanonicalDependencies
	Decision     MatchingLayoutDecision
}

type canonicalFallbackReviewProvenance struct {
	Version      int                                        `json:"version"`
	RunID        uuid.UUID                                  `json:"run_id"`
	WaitRevision int64                                      `json:"wait_revision"`
	SealDigest   string                                     `json:"seal_digest"`
	References   []MatchingFallbackSealCalculationReference `json:"references"`
	Threshold    string                                     `json:"pair_threshold"`
}

func decodeCanonicalFallbackReviewProvenance(evidence json.RawMessage) (canonicalFallbackReviewProvenance, bool) {
	var envelope struct {
		Provenance *canonicalFallbackReviewProvenance `json:"canonical_fallback_review"`
	}
	reviewOnly, err := matchingProviderRefreshReviewOnly(evidence)
	if err != nil || !reviewOnly || json.Unmarshal(evidence, &envelope) != nil || envelope.Provenance == nil {
		return canonicalFallbackReviewProvenance{}, false
	}
	p := *envelope.Provenance
	threshold, err := strconv.ParseFloat(p.Threshold, 64)
	canonical, thresholdErr := CanonicalMatchingLayoutThreshold(threshold)
	if p.Version != 1 || p.RunID == uuid.Nil || p.WaitRevision < 1 ||
		len(mustDecodeSHA256(p.SealDigest)) != 32 || err != nil || thresholdErr != nil || canonical != p.Threshold ||
		len(p.References) == 0 {
		return canonicalFallbackReviewProvenance{}, false
	}
	return p, true
}

func canonicalFallbackReviewProvenanceMatches(p canonicalFallbackReviewProvenance, seal MatchingFallbackSealAuthority) bool {
	if p.RunID != seal.RunID || p.WaitRevision != seal.WaitRevision || p.SealDigest != seal.Digest ||
		len(p.References) == 0 || len(p.References) > len(seal.ProofHistory) {
		return false
	}
	for i, ref := range p.References {
		if ref.StageIndex != i || ref != seal.ProofHistory[i] {
			return false
		}
	}
	return true
}

// LoadCanonicalFallbackMatchingReviewRefresh loads a single exact current
// frozen review without consulting the old live canonical revisions or writing
// any work. All reads are from one repeatable-read snapshot.
func (repository *SetupManagerRepository) LoadCanonicalFallbackMatchingReviewRefresh(
	ctx context.Context, drift MatchingCanonicalReviewDrift,
) (CanonicalFallbackMatchingReviewScope, bool, error) {
	var result CanonicalFallbackMatchingReviewScope
	if drift.GroupID == uuid.Nil || drift.EvaluationRevision == "" || drift.AuthorityMode != "automatic" {
		return result, false, nil
	}
	tx, err := repository.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, false, fmt.Errorf("load canonical fallback review: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var row struct {
		RunID         uuid.UUID       `bun:"run_id"`
		WaitRevision  *int64          `bun:"frozen_wait_revision"`
		FrozenVersion *int            `bun:"frozen_authority_version"`
		FrozenRunID   *uuid.UUID      `bun:"frozen_run_id"`
		SealDigest    []byte          `bun:"frozen_seal_digest"`
		Evidence      json.RawMessage `bun:"evaluation_evidence"`
		GroupRevision string          `bun:"group_revision"`
		SourceID      uuid.UUID       `bun:"provider_source_id"`
		Configuration string          `bun:"provider_configuration_identity"`
		ProviderID    uuid.UUID       `bun:"provider_id"`
		Endpoint      string          `bun:"provider_endpoint"`
		PolicyVersion string          `bun:"policy_version"`
		TargetCapture json.RawMessage `bun:"target_capture"`
		TargetDigest  []byte          `bun:"target_capture_digest"`
	}
	err = tx.NewRaw(`SELECT run.id AS run_id,e.frozen_wait_revision,e.frozen_authority_version,e.frozen_run_id,e.frozen_seal_digest,
		e.evaluation_evidence,
		e.group_revision,e.provider_source_id,e.provider_configuration_identity,e.provider_id,e.provider_endpoint,e.policy_version,
		target.target_capture,target.target_capture_digest
		FROM incoming_match_evaluation e
		JOIN matching_run run ON run.id=e.target_run_id
		JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=e.group_id
		JOIN incoming_matching_generation generation ON generation.group_id=e.group_id
		JOIN incoming_group g ON g.id=e.group_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=e.group_id
		WHERE e.group_id=? AND e.evaluation_revision=?
		AND e.canonical_dependencies IS NOT NULL AND NOT e.canonical_review_stale
		AND e.fence_version=2 AND e.matching_authority_mode='automatic'
		AND e.matching_authority_revision=? AND e.matching_authority_revision=target.authority_revision
		AND COALESCE(a.mode,'automatic')='automatic' AND COALESCE(a.revision,0)=?
		AND e.group_revision=target.captured_group_revision AND g.revision=target.captured_group_revision
		AND e.provider_source_id=run.provider_source_id
		AND e.provider_configuration_identity=run.provider_configuration_identity
		AND e.target_capture=target.target_capture AND e.target_capture_digest=target.target_capture_digest
		AND run.fence_version=2 AND run.state='succeeded' AND run.quiesced_at IS NULL
		AND run.active_river_job_id IS NULL
		AND run.immutable_plan->>'schema_version'='5'
		AND run.immutable_plan->>'intent'='automatic_fallback_acquisition'
		AND run.immutable_plan->>'mode'='automatic' AND target.target_capture IS NOT NULL
		AND generation.current_run_id=run.id AND generation.high_water=target.target_generation
		AND generation.requested_generation=generation.reconciled_generation
		AND (target.reconciliation_generation IS NULL OR generation.requested_generation=target.reconciliation_generation)
		AND NOT EXISTS (SELECT 1 FROM incoming_grouping_state WHERE singleton=true AND needs_refresh=true)
		AND NOT EXISTS (SELECT 1 FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
			WHERE d.run_id=run.id AND d.consumed_at IS NULL AND j.finalized_at IS NULL)
		AND EXISTS (SELECT 1 FROM incoming_match_evaluation_member WHERE group_id=e.group_id)
		AND NOT EXISTS (
			(SELECT m.variant_id FROM incoming_group_member m WHERE m.group_id=e.group_id AND m.ready
				AND NOT EXISTS (SELECT 1 FROM incoming_group_member_location l
					JOIN source_work_variant_identity i ON i.work_id=l.work_id
					JOIN track_source s ON s.media_variant_id=i.media_variant_id
					WHERE l.group_id=m.group_id AND l.variant_id=m.variant_id)
			 EXCEPT SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=e.group_id)
			UNION ALL
			(SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=e.group_id
			 EXCEPT SELECT m.variant_id FROM incoming_group_member m WHERE m.group_id=e.group_id AND m.ready
				AND NOT EXISTS (SELECT 1 FROM incoming_group_member_location l
					JOIN source_work_variant_identity i ON i.work_id=l.work_id
					JOIN track_source s ON s.media_variant_id=i.media_variant_id
					WHERE l.group_id=m.group_id AND l.variant_id=m.variant_id))
		)`, drift.GroupID, drift.EvaluationRevision, drift.AuthorityRevision, drift.AuthorityRevision).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, fmt.Errorf("load canonical fallback review: read current review: %w", err)
	}
	var provenance canonicalFallbackReviewProvenance
	var waitRevision int64
	if row.FrozenVersion != nil {
		if *row.FrozenVersion != MatchingFrozenAuthorityVersion || row.FrozenRunID == nil ||
			*row.FrozenRunID != row.RunID || row.WaitRevision == nil || *row.WaitRevision < 1 || len(row.SealDigest) != 32 {
			return result, false, nil
		}
		waitRevision = *row.WaitRevision
	} else {
		var ok bool
		provenance, ok = decodeCanonicalFallbackReviewProvenance(row.Evidence)
		if !ok || row.FrozenRunID != nil || row.WaitRevision != nil || len(row.SealDigest) != 0 || provenance.RunID != row.RunID {
			return result, false, nil
		}
		waitRevision = provenance.WaitRevision
	}
	seal, found, err := readMatchingFallbackAuthoritySeal(ctx, tx, row.RunID, waitRevision)
	if err != nil {
		return result, false, fmt.Errorf("load canonical fallback review: read seal: %w", err)
	}
	if !found || seal.Target.GroupID != drift.GroupID || seal.GroupAuthority.Mode != drift.AuthorityMode ||
		seal.GroupAuthority.Revision != drift.AuthorityRevision ||
		seal.Target.GroupRevision != row.GroupRevision || seal.SourceID != row.SourceID ||
		seal.SourceConfiguration != row.Configuration || seal.ProviderID != row.ProviderID ||
		seal.Endpoint != row.Endpoint || seal.Intent.PolicyVersion != row.PolicyVersion ||
		!matchingJSONEqual(seal.Target.Capture, row.TargetCapture) ||
		!equalDigest(row.TargetDigest, mustDecodeSHA256(seal.Target.CaptureDigest)) ||
		seal.CanonicalDependencies == nil || (seal.Disposition != "review_exhausted" && seal.Disposition != "review_indeterminate") {
		return result, false, nil
	}
	if row.FrozenVersion != nil {
		var original struct {
			Frozen struct {
				Authority struct {
					Disposition string `json:"seal_disposition"`
				} `json:"authority"`
			} `json:"frozen_publication"`
		}
		if !equalDigest(row.SealDigest, mustDecodeSHA256(seal.Digest)) ||
			json.Unmarshal(row.Evidence, &original) != nil || original.Frozen.Authority.Disposition != seal.Disposition {
			return result, false, nil
		}
	} else if !canonicalFallbackReviewProvenanceMatches(provenance, seal) {
		return result, false, nil
	}
	result.Seal = seal
	result.History = make([]MatchingFallbackCalculationContext, 0, len(seal.ProofHistory))
	for _, reference := range seal.ProofHistory {
		receipt, err := getMatchingFallbackCalculationReceipt(ctx, tx, seal.RunID, reference.AcquisitionRevision)
		if err != nil {
			return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: read calculation: %w", err)
		}
		if receipt == nil || matchingFallbackSealCalculationReference(receipt) != reference {
			return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: calculation reference changed")
		}
		var stage MatchingFallbackCalculationContext
		if err := json.Unmarshal(receipt.Context, &stage); err != nil {
			return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: decode calculation: %w", err)
		}
		scope := MatchingFallbackProviderSource{ID: seal.SourceID, ProviderID: seal.ProviderID, Endpoint: seal.Endpoint, ConfigurationIdentity: seal.SourceConfiguration}
		if err := validateFallbackLayoutStageSearchTx(ctx, tx, scope, stage); err != nil {
			return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: validate search: %w", err)
		}
		for _, lookup := range stage.LookupReceipts {
			saved, err := getMatchingFallbackLookupReceipt(ctx, tx, seal.RunID, lookup.RequestID)
			if err != nil {
				return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: read lookup: %w", err)
			}
			if err := canonicalFallbackReviewReceiptEqual(lookup, saved); err != nil {
				return CanonicalFallbackMatchingReviewScope{}, false, err
			}
		}
		result.History = append(result.History, stage)
	}
	for _, lookup := range seal.ReviewLookupReceipts {
		saved, err := getMatchingFallbackLookupReceipt(ctx, tx, seal.RunID, lookup.RequestID)
		if err != nil {
			return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: read review lookup: %w", err)
		}
		if err := canonicalFallbackReviewReceiptEqual(lookup, saved); err != nil {
			return CanonicalFallbackMatchingReviewScope{}, false, err
		}
	}
	result.PairThreshold, err = readMatchingLayoutPairThreshold(ctx, tx, false)
	if err != nil {
		return CanonicalFallbackMatchingReviewScope{}, false, fmt.Errorf("load canonical fallback review: read threshold: %w", err)
	}
	return result, true, nil
}

func canonicalFallbackReviewReceiptEqual(expected MatchingFallbackLookupReceipt, saved *MatchingFallbackLookupReceipt) error {
	if saved == nil {
		return fmt.Errorf("load canonical fallback review: lookup receipt missing")
	}
	want, err := json.Marshal(expected)
	if err != nil {
		return fmt.Errorf("load canonical fallback review: encode lookup receipt: %w", err)
	}
	got, err := json.Marshal(saved)
	if err != nil {
		return fmt.Errorf("load canonical fallback review: encode saved lookup receipt: %w", err)
	}
	if !matchingJSONEqual(want, got) {
		return fmt.Errorf("load canonical fallback review: lookup receipt changed")
	}
	return nil
}

// PublishCanonicalFallbackMatchingReviewRefresh replaces only review data; it
// never converts a newly selected layout into automatic apply authority.
func (repository *SetupManagerRepository) PublishCanonicalFallbackMatchingReviewRefresh(
	ctx context.Context, drift MatchingCanonicalReviewDrift, scope CanonicalFallbackMatchingReviewScope,
	stages []CanonicalFallbackMatchingReviewStage, evaluation IncomingMatchEvaluation,
) (bool, error) {
	seal := scope.Seal
	if drift.GroupID == uuid.Nil || drift.EvaluationRevision == "" || drift.AuthorityMode != "automatic" ||
		seal.RunID == uuid.Nil || seal.WaitRevision < 1 || seal.Target.GroupID != drift.GroupID ||
		seal.GroupAuthority.Mode != drift.AuthorityMode || seal.GroupAuthority.Revision != drift.AuthorityRevision ||
		len(evaluation.Groups) != 1 || evaluation.Groups[0].GroupID != drift.GroupID ||
		evaluation.Groups[0].GroupRevision != seal.Target.GroupRevision ||
		evaluation.ScopeVersion != 4 || evaluation.TargetFenceVersion != 2 ||
		evaluation.PolicyVersion != seal.Intent.PolicyVersion ||
		(evaluation.TargetRunID != uuid.Nil && evaluation.TargetRunID != seal.RunID) ||
		evaluation.TargetCaptureDigest != seal.Target.CaptureDigest ||
		(len(evaluation.TargetCapture) != 0 && !matchingJSONEqual(evaluation.TargetCapture, seal.Target.Capture)) ||
		evaluation.Provider.ProviderSourceID != seal.SourceID || evaluation.Provider.ProviderID != seal.ProviderID ||
		evaluation.Provider.ConfigurationIdentity != seal.SourceConfiguration || evaluation.Provider.Endpoint != seal.Endpoint {
		return false, ErrIncomingMatchConflict
	}
	if err := validateIncomingMatchEvaluationStructure(evaluation, false); err != nil {
		return false, err
	}
	if evaluation.Groups[0].CanonicalDependencies == nil || len(stages) == 0 {
		return false, ErrIncomingMatchConflict
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(evaluation.Groups[0].Evidence, &envelope) != nil || envelope == nil ||
		!jsonObject(envelope["review_proposal"]) {
		return false, fmt.Errorf("publish canonical fallback review: generic review proposal is required")
	}
	delete(envelope, "evaluation_decision")
	delete(envelope, "frozen_publication")
	provenance := canonicalFallbackReviewProvenance{Version: 1, RunID: seal.RunID, WaitRevision: seal.WaitRevision, SealDigest: seal.Digest, Threshold: scope.PairThreshold}
	for _, stage := range stages {
		provenance.References = append(provenance.References, stage.Reference)
	}
	encoded, err := json.Marshal(provenance)
	if err != nil {
		return false, fmt.Errorf("publish canonical fallback review: encode provenance: %w", err)
	}
	envelope["canonical_fallback_review"] = encoded
	evidence, err := json.Marshal(envelope)
	if err != nil {
		return false, fmt.Errorf("publish canonical fallback review: encode evidence: %w", err)
	}
	evaluation.Groups[0].Evidence, err = markMatchingProviderRefreshReview(evidence)
	if err != nil {
		return false, err
	}
	evaluation.TargetRunID = seal.RunID
	evaluation.TargetCapture = append(json.RawMessage(nil), seal.Target.Capture...)
	evaluation.TargetCaptureDigest = seal.Target.CaptureDigest
	evaluation.MatchingAuthorityMode = "automatic"
	evaluation.MatchingAuthorityRevisions = map[uuid.UUID]int64{drift.GroupID: drift.AuthorityRevision}

	changed := false
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		if err := lockToolsMoveGateShared(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("publish canonical fallback review: lock provider configuration: %w", err)
		}
		validate := func(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation) error {
			if err := lockAndValidateMatchProvider(ctx, tx, evaluation); err != nil {
				return err
			}
			currentSeal, found, err := readMatchingFallbackAuthoritySeal(ctx, tx, seal.RunID, seal.WaitRevision)
			if err != nil {
				return err
			}
			want, wantErr := json.Marshal(seal)
			got, gotErr := json.Marshal(currentSeal)
			if !found || wantErr != nil || gotErr != nil || !matchingJSONEqual(want, got) ||
				(seal.Disposition != "review_exhausted" && seal.Disposition != "review_indeterminate") ||
				seal.CanonicalDependencies == nil {
				return ErrIncomingMatchConflict
			}
			candidate := FrozenMatchingReviewRefreshCandidate{GroupID: drift.GroupID, RunID: seal.RunID,
				EvaluationRevision: drift.EvaluationRevision, WaitRevision: seal.WaitRevision}
			current, err := validateFrozenMatchingReviewRefreshCurrent(ctx, tx, candidate, seal)
			if err != nil {
				return err
			}
			if !current {
				current, err = validateCanonicalFallbackReplacementCurrent(ctx, tx, drift, seal)
				if err != nil {
					return err
				}
				if !current {
					return ErrIncomingMatchConflict
				}
			}
			var eligible bool
			if err := tx.NewRaw(`SELECT NOT EXISTS (SELECT 1 FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
				WHERE d.run_id=? AND d.consumed_at IS NULL AND j.finalized_at IS NULL)
				AND NOT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE parent_run_id=? AND terminal_outcome IS NULL)
				AND EXISTS (SELECT 1 FROM incoming_match_evaluation WHERE group_id=? AND evaluation_revision=?
					AND canonical_dependencies IS NOT NULL AND NOT canonical_review_stale
					AND provider_id=? AND provider_endpoint=? AND policy_version=?
					AND target_capture=?::jsonb AND target_capture_digest=?
					AND (frozen_authority_version IS NULL OR
						evaluation_evidence->'frozen_publication'->'authority'->>'seal_disposition'=?))`,
				seal.RunID, seal.RunID, drift.GroupID, drift.EvaluationRevision, seal.ProviderID, seal.Endpoint, seal.Intent.PolicyVersion, string(seal.Target.Capture),
				mustDecodeSHA256(seal.Target.CaptureDigest), seal.Disposition).Scan(ctx, &eligible); err != nil {
				return fmt.Errorf("publish canonical fallback review: validate run: %w", err)
			}
			if !eligible {
				return ErrIncomingMatchConflict
			}
			threshold, err := matchingLayoutTargetPairThreshold(ctx, tx)
			if err != nil {
				return err
			}
			if threshold != scope.PairThreshold {
				return ErrIncomingMatchConflict
			}
			return validateCanonicalFallbackReviewStages(ctx, tx, seal, scope.History, stages, threshold, evaluation)
		}
		if err := replaceIncomingMatchesTx(ctx, tx, evaluation, map[uuid.UUID]*string{drift.GroupID: &drift.EvaluationRevision}, "automatic", validate); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// validateCanonicalFallbackReplacementCurrent rechecks the full current target
// and generation independently of the untrusted review proposal.
func validateCanonicalFallbackReplacementCurrent(ctx context.Context, tx bun.Tx, drift MatchingCanonicalReviewDrift, seal MatchingFallbackSealAuthority) (bool, error) {
	if err := validateMatchingRunFenceCurrentTarget(ctx, tx, seal.RunID); err != nil {
		if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			return false, nil
		}
		return false, err
	}
	var header struct {
		Evidence json.RawMessage `bun:"evaluation_evidence"`
	}
	err := tx.NewRaw(`SELECT e.evaluation_evidence FROM incoming_match_evaluation e
		JOIN matching_run run ON run.id=e.target_run_id
		JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=e.group_id
		JOIN incoming_matching_generation generation ON generation.group_id=e.group_id
		JOIN incoming_group g ON g.id=e.group_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=e.group_id
		WHERE e.group_id=? AND e.evaluation_revision=? AND e.target_run_id=?
		AND e.frozen_authority_version IS NULL AND e.frozen_run_id IS NULL
		AND e.frozen_wait_revision IS NULL AND e.frozen_seal_digest IS NULL
		AND e.fence_version=2 AND e.matching_authority_mode='automatic' AND e.matching_authority_revision=?
		AND e.matching_authority_revision=target.authority_revision
		AND COALESCE(a.mode,'automatic')='automatic' AND COALESCE(a.revision,0)=?
		AND e.group_revision=? AND e.group_revision=target.captured_group_revision AND g.revision=target.captured_group_revision
		AND e.provider_source_id=? AND e.provider_configuration_identity=? AND e.provider_id=? AND e.provider_endpoint=? AND e.policy_version=?
		AND e.target_capture=?::jsonb AND e.target_capture_digest=?
		AND run.fence_version=2 AND run.state='succeeded' AND run.quiesced_at IS NULL AND run.active_river_job_id IS NULL
		AND run.provider_source_id=? AND run.provider_configuration_identity=?
		AND generation.current_run_id=run.id AND generation.high_water=target.target_generation
		AND generation.requested_generation=generation.reconciled_generation
		AND (target.reconciliation_generation IS NULL OR generation.requested_generation=target.reconciliation_generation)
		AND NOT EXISTS (SELECT 1 FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
			WHERE d.run_id=run.id AND d.consumed_at IS NULL AND j.finalized_at IS NULL)
		FOR UPDATE OF e,generation,run`, drift.GroupID, drift.EvaluationRevision, seal.RunID,
		drift.AuthorityRevision, drift.AuthorityRevision, seal.Target.GroupRevision, seal.SourceID, seal.SourceConfiguration, seal.ProviderID, seal.Endpoint, seal.Intent.PolicyVersion,
		string(seal.Target.Capture), mustDecodeSHA256(seal.Target.CaptureDigest), seal.SourceID, seal.SourceConfiguration).Scan(ctx, &header)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("publish canonical fallback review: read replacement header: %w", err)
	}
	provenance, ok := decodeCanonicalFallbackReviewProvenance(header.Evidence)
	return ok && canonicalFallbackReviewProvenanceMatches(provenance, seal), nil
}

func validateCanonicalFallbackReviewStages(
	ctx context.Context, tx bun.Tx, seal MatchingFallbackSealAuthority, history []MatchingFallbackCalculationContext,
	stages []CanonicalFallbackMatchingReviewStage, thresholdText string, evaluation IncomingMatchEvaluation,
) error {
	var plan policy.TypedFallbackQueryPlan
	if _, err := policy.CanonicalFallbackQueryPlan(seal.Intent.FallbackQueryPlan); err != nil ||
		json.Unmarshal(seal.Intent.FallbackQueryPlan, &plan) != nil || len(history) != len(seal.ProofHistory) ||
		len(stages) == 0 || len(stages) > len(history) || len(stages) > len(plan.Stages) {
		return ErrIncomingMatchConflict
	}
	captures, _, err := DecodeMatchingLayoutTarget(seal.Intent.LayoutTarget, seal.Target.GroupID, MatchingLayoutPolicyVersion)
	if err != nil {
		return err
	}
	threshold, err := strconv.ParseFloat(thresholdText, 64)
	if err != nil {
		return ErrIncomingMatchConflict
	}
	members := make([]uuid.UUID, 0, len(captures))
	seen := make(map[uuid.UUID]bool)
	for _, capture := range captures {
		if !seen[capture.VariantID] {
			members = append(members, capture.VariantID)
			seen[capture.VariantID] = true
		}
	}
	var sets []MatchingCanonicalDependencies
	for i, stage := range stages {
		historical := history[i]
		receipt, err := getMatchingFallbackCalculationReceipt(ctx, tx, seal.RunID, stage.Reference.AcquisitionRevision)
		if err != nil {
			return err
		}
		digest, digestErr := MatchingFallbackCalculationInputDigest(historical)
		kind, _, known := policy.ProviderKindForFallbackStage(plan.Stages[i].Kind)
		if receipt == nil || digestErr != nil || stage.Reference != seal.ProofHistory[i] ||
			stage.Reference != matchingFallbackSealCalculationReference(receipt) || digest != stage.Reference.InputDigest ||
			!known || historical.SearchKind != kind || historical.RunID != seal.RunID ||
			historical.CanonicalUniverse == nil || ValidateMatchingFallbackUniverse(*historical.CanonicalUniverse, historical.SearchReceipt) != nil ||
			stage.Shortlist.ValidateFallbackSearch(historical.SearchKind, historical.SearchReceipt) != nil ||
			stage.Decision.PairThreshold != thresholdText ||
			stage.Dependencies.Scope != (MatchingCanonicalScope{ProviderSourceID: seal.SourceID, ConfigurationIdentity: seal.SourceConfiguration}) ||
			len(stage.Dependencies.Discographies) != 0 ||
			(i+1 < len(stages) && stage.Decision.Status != MatchingLayoutDecisionNone) ||
			(i+1 == len(stages) && stage.Decision.Status != MatchingLayoutDecisionSelected &&
				(stage.Decision.Status != MatchingLayoutDecisionNone || len(stages) != len(plan.Stages))) {
			return ErrIncomingMatchConflict
		}
		source := MatchingFallbackProviderSource{ID: seal.SourceID, ProviderID: seal.ProviderID,
			Endpoint: seal.Endpoint, ConfigurationIdentity: seal.SourceConfiguration}
		if err := validateFallbackLayoutStageSearchTx(ctx, tx, source, historical); err != nil {
			return err
		}
		for _, lookup := range historical.LookupReceipts {
			saved, err := getMatchingFallbackLookupReceipt(ctx, tx, seal.RunID, lookup.RequestID)
			if err != nil {
				return err
			}
			if err := canonicalFallbackReviewReceiptEqual(lookup, saved); err != nil {
				return err
			}
		}
		if err := validateMatchingCanonicalDependenciesTx(ctx, tx, stage.Dependencies); err != nil {
			return err
		}
		refs := make(map[string]bool)
		for _, ref := range stage.Dependencies.Entities {
			if ref.Kind == "release" && !ref.Absent {
				refs[ref.MBID] = true
			}
		}
		for _, id := range historical.CanonicalUniverse.ReleaseIDs {
			if !refs[id] {
				return ErrIncomingMatchConflict
			}
		}
		var releases []MatchingRelease
		headerDeps := MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion, Scope: stage.Dependencies.Scope,
			Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}
		for _, ref := range stage.Dependencies.Entities {
			for _, id := range historical.CanonicalUniverse.ReleaseIDs {
				if ref.Kind == "release" && ref.MBID == id && !ref.Absent {
					headerDeps.Entities = append(headerDeps.Entities, ref)
				}
			}
		}
		expectedDeps := headerDeps
		if len(stage.Shortlist.RankedReleaseIDs) > 0 {
			keys := make([]string, len(stage.Shortlist.RankedReleaseIDs))
			for j, id := range stage.Shortlist.RankedReleaseIDs {
				keys[j] = "release-lookup:" + id
			}
			graph, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, seal.Endpoint, seal.SourceConfiguration, stage.Shortlist.RankedReleaseIDs, keys, false)
			if err != nil {
				return fmt.Errorf("publish canonical fallback review: read stage graph: %w", err)
			}
			if graph.CanonicalDependencies == nil || graph.Source.ID != seal.SourceID {
				return ErrIncomingMatchConflict
			}
			expectedDeps, err = MergeMatchingCanonicalDependencies(headerDeps, *graph.CanonicalDependencies)
			if err != nil {
				return ErrIncomingMatchConflict
			}
			releases = graph.Releases
		}
		a, aErr := json.Marshal(expectedDeps)
		b, bErr := json.Marshal(stage.Dependencies)
		if aErr != nil || bErr != nil || !matchingJSONEqual(a, b) {
			return ErrIncomingMatchConflict
		}
		if err := stage.Decision.Validate(MatchingLayoutPolicyVersion, threshold, members, releases); err != nil {
			return err
		}
		sets = append(sets, stage.Dependencies)
	}
	terminalStage := stages[len(stages)-1]
	terminalHistory := history[len(stages)-1]
	terminal := append([]string(nil), terminalHistory.CanonicalUniverse.ReleaseIDs...)
	sort.Strings(terminal)
	if !equalStringSlices(terminal, evaluation.Provider.ReleaseKeys) || evaluation.Provider.CacheKey != terminalHistory.SearchCacheKey {
		return ErrIncomingMatchConflict
	}
	merged, err := MergeMatchingCanonicalDependencies(sets...)
	if err != nil {
		return ErrIncomingMatchConflict
	}
	graph, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, seal.Endpoint, seal.SourceConfiguration, terminal, []string{terminalHistory.SearchCacheKey}, false)
	if err != nil {
		return fmt.Errorf("publish canonical fallback review: read terminal inventory: %w", err)
	}
	if graph.CanonicalDependencies == nil || graph.Source.ID != seal.SourceID || graph.Source.ProviderID != seal.ProviderID ||
		graph.Source.Endpoint != seal.Endpoint || graph.Source.ConfigurationIdentity != seal.SourceConfiguration {
		return ErrIncomingMatchConflict
	}
	merged, err = MergeMatchingCanonicalDependencies(merged, *graph.CanonicalDependencies)
	a, aErr := json.Marshal(merged)
	b, bErr := json.Marshal(evaluation.Groups[0].CanonicalDependencies)
	if err != nil || aErr != nil || bErr != nil || !matchingJSONEqual(a, b) {
		return ErrIncomingMatchConflict
	}
	return validateCanonicalFallbackReviewProposal(evaluation, graph.Releases, terminalStage.Decision)
}

func validateCanonicalFallbackReviewProposal(evaluation IncomingMatchEvaluation, releases []MatchingRelease, decision MatchingLayoutDecision) error {
	type position struct {
		TrackID         uuid.UUID `json:"track_id"`
		Medium          int       `json:"medium"`
		Position        int       `json:"position"`
		DisplayedNumber string    `json:"displayed_number"`
		RecordingID     string    `json:"recording_id"`
		Title           string    `json:"title"`
	}
	type releaseLayout struct {
		ProviderReleaseID uuid.UUID  `json:"provider_release_id"`
		ReleaseID         string     `json:"release_id"`
		Title             string     `json:"title"`
		TracklistComplete bool       `json:"tracklist_complete"`
		Positions         []position `json:"positions"`
	}
	var envelope struct {
		Proposal struct {
			Version         int             `json:"version"`
			GroupID         uuid.UUID       `json:"group_id"`
			SelectedRelease *releaseLayout  `json:"selected_release"`
			Releases        []releaseLayout `json:"releases"`
			Files           []struct {
				FileMemberID uuid.UUID `json:"file_member_id"`
			} `json:"files"`
		} `json:"review_proposal"`
	}
	if json.Unmarshal(evaluation.Groups[0].Evidence, &envelope) != nil ||
		envelope.Proposal.Version != 1 || envelope.Proposal.GroupID != evaluation.Groups[0].GroupID ||
		len(envelope.Proposal.Releases) != len(releases) || len(envelope.Proposal.Files) != len(evaluation.Groups[0].Members) {
		return ErrIncomingMatchConflict
	}
	members := make(map[uuid.UUID]bool, len(evaluation.Groups[0].Members))
	for _, member := range evaluation.Groups[0].Members {
		members[member.FileMemberID] = true
	}
	for _, file := range envelope.Proposal.Files {
		if !members[file.FileMemberID] {
			return ErrIncomingMatchConflict
		}
		delete(members, file.FileMemberID)
	}
	expected := make(map[string]releaseLayout, len(releases))
	for _, release := range releases {
		layout := releaseLayout{ProviderReleaseID: release.ID, ReleaseID: release.ProviderKey, Title: release.Name,
			TracklistComplete: release.Complete, Positions: make([]position, 0, len(release.Tracks))}
		for _, track := range release.Tracks {
			title := track.TrackTitle
			if title == "" {
				title = track.RecordingTitle
			}
			layout.Positions = append(layout.Positions, position{TrackID: track.ID, Medium: track.Medium, Position: track.Position,
				DisplayedNumber: track.DisplayedNumber, RecordingID: track.RecordingProviderKey, Title: title})
		}
		sort.Slice(layout.Positions, func(i, j int) bool {
			a, b := layout.Positions[i], layout.Positions[j]
			if a.Medium != b.Medium {
				return a.Medium < b.Medium
			}
			if a.Position != b.Position {
				return a.Position < b.Position
			}
			return a.TrackID.String() < b.TrackID.String()
		})
		if _, exists := expected[release.ProviderKey]; exists {
			return ErrIncomingMatchConflict
		}
		expected[release.ProviderKey] = layout
	}
	var selected *releaseLayout
	for _, layout := range envelope.Proposal.Releases {
		want, exists := expected[layout.ReleaseID]
		actualJSON, actualErr := json.Marshal(layout)
		wantJSON, wantErr := json.Marshal(want)
		if !exists || actualErr != nil || wantErr != nil || !matchingJSONEqual(actualJSON, wantJSON) {
			return ErrIncomingMatchConflict
		}
		if decision.ProviderReleaseID != nil && layout.ProviderReleaseID == *decision.ProviderReleaseID {
			copy := layout
			selected = &copy
		}
		delete(expected, layout.ReleaseID)
	}
	actualJSON, actualErr := json.Marshal(envelope.Proposal.SelectedRelease)
	wantJSON, wantErr := json.Marshal(selected)
	if len(expected) != 0 || (decision.Status == MatchingLayoutDecisionSelected && selected == nil) ||
		actualErr != nil || wantErr != nil || !matchingJSONEqual(actualJSON, wantJSON) {
		return ErrIncomingMatchConflict
	}
	return nil
}
