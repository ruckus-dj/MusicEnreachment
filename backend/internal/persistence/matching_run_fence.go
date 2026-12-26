package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

// MatchingRunFenceSnapshot is the immutable target authority a v2 evaluator
// binds into its result. Capture is the admission-time capture, never rebuilt
// from the mutable grouping tables by this reader.
type MatchingRunFenceSnapshot struct {
	Version       int
	GroupID       uuid.UUID
	GroupRevision string
	// ActiveGroupRevision is the frozen active-ready revision captured at
	// automatic admission. GroupRevision remains the raw incoming_group revision
	// used by seals and layout evidence. Raw-only fallback evidence does not carry
	// an active revision.
	ActiveGroupRevision string `json:"active_group_revision,omitempty"`
	Capture             json.RawMessage
	CaptureDigest       string
	LayoutTarget        json.RawMessage
}

func (repository *SetupManagerRepository) GetMatchingRunFence(ctx context.Context, runID uuid.UUID) (MatchingRunFenceSnapshot, bool, error) {
	var result MatchingRunFenceSnapshot
	invalidPlan := func(detail string) (MatchingRunFenceSnapshot, bool, error) {
		return result, false, deliverydiagnostic.WithFacts(fmt.Errorf("read matching run fence: %s", detail),
			deliverydiagnostic.Facts{Reason: "invalid_input", NextStep: deliverydiagnostic.NextCheckInputs})
	}
	if runID == uuid.Nil {
		return result, false, fmt.Errorf("read matching run fence: run id is required")
	}
	var row struct {
		IntentVersion int    `bun:"intent_version"`
		Intent        []byte `bun:"intent"`
		Plan          []byte `bun:"immutable_plan"`
		PlanDigest    []byte `bun:"plan_digest"`
	}
	err := repository.db.NewRaw(`SELECT COALESCE(a.intent_version,0) AS intent_version,COALESCE(a.intent,'null'::jsonb) AS intent,r.immutable_plan,r.plan_digest FROM matching_run r LEFT JOIN matching_acquisition a ON a.run_id=r.id WHERE r.id=?`, runID).Scan(ctx, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return result, false, nil
		}
		return result, false, fmt.Errorf("read matching run fence: %w", err)
	}
	var intent MatchingAcquisitionIntent
	var plan struct {
		SchemaVersion       int    `json:"schema_version"`
		Mode                string `json:"mode"`
		TargetCaptureDigest string `json:"target_capture_digest"`
	}
	canonicalPlan, err := canonicalMatchingJSON(row.Plan)
	if err != nil || json.Unmarshal(row.Plan, &plan) != nil {
		return invalidPlan("immutable run is not a supported version-2 automatic target")
	}
	if plan.SchemaVersion == 2 || plan.SchemaVersion == 3 {
		return result, false, nil
	}
	switch row.IntentVersion {
	case matchingAutomaticAcquisitionIntentVersion:
		if json.Unmarshal(row.Intent, &intent) != nil || intent.SchemaVersion != matchingAutomaticAcquisitionIntentVersion || intent.FenceVersion != 2 {
			return invalidPlan("version-2 acquisition intent is invalid")
		}
		if plan.SchemaVersion != 4 {
			return invalidPlan("version-2 immutable plan is invalid")
		}
	case matchingAutomaticFallbackAcquisitionIntentVersion:
		if json.Unmarshal(row.Intent, &intent) != nil || intent.SchemaVersion != matchingAutomaticFallbackAcquisitionIntentVersion || intent.FenceVersion != 2 || plan.SchemaVersion != 5 {
			return invalidPlan("version-3 fallback acquisition intent is invalid")
		}
	default:
		return invalidPlan("immutable plan version is unsupported")
	}
	if plan.Mode != "automatic" {
		return invalidPlan("version-2 acquisition intent is invalid or missing")
	}
	if plan.SchemaVersion == 5 {
		var immutable struct {
			Intent              string          `json:"intent"`
			TargetCaptureDigest string          `json:"target_capture_digest"`
			FallbackQueryPlan   json.RawMessage `json:"fallback_query_plan"`
		}
		immutableJSON, immutableErr := canonicalMatchingJSON(row.Plan)
		intentPlan, intentErr := policy.CanonicalFallbackQueryPlan(intent.FallbackQueryPlan)
		if immutableErr != nil || json.Unmarshal(immutableJSON, &immutable) != nil || intentErr != nil ||
			immutable.Intent != "automatic_fallback_acquisition" ||
			immutable.TargetCaptureDigest != intent.TargetCaptureDigest || len(immutable.FallbackQueryPlan) == 0 {
			return invalidPlan("fallback plan binding is invalid")
		}
		planBytes, planErr := policy.CanonicalFallbackQueryPlan(immutable.FallbackQueryPlan)
		if planErr != nil || !equalDigest(intentPlan, planBytes) {
			return invalidPlan("fallback plan binding changed")
		}
	}
	planDigest := sha256.Sum256(canonicalPlan)
	if !equalDigest(row.PlanDigest, planDigest[:]) {
		return invalidPlan("immutable plan digest changed")
	}
	var targets []struct {
		GroupID  uuid.UUID       `bun:"group_id"`
		Revision string          `bun:"captured_group_revision"`
		Capture  json.RawMessage `bun:"target_capture"`
		Digest   []byte          `bun:"target_capture_digest"`
	}
	if err := repository.db.NewRaw(`SELECT group_id,captured_group_revision,target_capture,target_capture_digest FROM matching_run_target WHERE run_id=? ORDER BY group_id`, runID).Scan(ctx, &targets); err != nil {
		return result, false, fmt.Errorf("read matching run fence: %w", err)
	}
	if len(targets) != 1 {
		return invalidPlan("version-2 target cardinality is invalid")
	}
	canonicalCapture, digest, err := automaticArtistTargetCaptureDigest(targets[0].Capture)
	if err != nil || !equalDigest(digest[:], targets[0].Digest) || hex.EncodeToString(digest[:]) != plan.TargetCaptureDigest {
		return invalidPlan("target capture digest changed")
	}
	var frozen struct {
		SchemaVersion       int    `json:"schema_version"`
		ActiveGroupRevision string `json:"active_group_revision"`
	}
	if err := json.Unmarshal(canonicalCapture, &frozen); err != nil || frozen.SchemaVersion != 2 || frozen.ActiveGroupRevision == "" {
		return invalidPlan("automatic target has no valid active group revision")
	}
	result = MatchingRunFenceSnapshot{
		Version: 2, GroupID: targets[0].GroupID, GroupRevision: targets[0].Revision,
		ActiveGroupRevision: frozen.ActiveGroupRevision,
		Capture:             canonicalCapture, CaptureDigest: hex.EncodeToString(digest[:]), LayoutTarget: intent.LayoutTarget,
	}
	return result, true, nil
}

// validateMatchingRunFence validates the semantic target fence for a run. The
// caller has already acquired the provider-configuration and source-mutation
// gates. Version 1 deliberately retains the legacy global-epoch checks at its
// call sites; version 2 binds the original complete target capture instead.
func validateMatchingRunFence(ctx context.Context, tx bun.Tx, runID uuid.UUID, fenceVersion int) error {
	return validateMatchingRunFenceWithFreshness(ctx, tx, runID, fenceVersion, true)
}

// validateMatchingRunFenceCurrentTarget ignores unrelated grouping refreshes;
// exact target capture, authority, and source identities are still revalidated.
func validateMatchingRunFenceCurrentTarget(ctx context.Context, tx bun.Tx, runID uuid.UUID, manualContexts ...*manualReviewFenceContext) error {
	if len(manualContexts) > 1 {
		return ErrIncomingMatchConflict
	}
	var manualContext *manualReviewFenceContext
	if len(manualContexts) == 1 {
		manualContext = manualContexts[0]
	}
	return validateMatchingRunFenceWithFreshnessAndManualContext(ctx, tx, runID, 2, false, manualContext)
}

func validateMatchingRunFenceWithFreshness(ctx context.Context, tx bun.Tx, runID uuid.UUID, fenceVersion int, requireFreshGrouping bool) error {
	return validateMatchingRunFenceWithRequestMode(ctx, tx, runID, fenceVersion, requireFreshGrouping, false, true, nil)
}

func validateMatchingRunFenceWithFreshnessAndManualContext(ctx context.Context, tx bun.Tx, runID uuid.UUID, fenceVersion int, requireFreshGrouping bool, manualContext *manualReviewFenceContext) error {
	return validateMatchingRunFenceWithRequestMode(ctx, tx, runID, fenceVersion, requireFreshGrouping, false, true, manualContext)
}

// validateMatchingRunFenceForObsolescence is used only under the canonical
// mutation/configuration gates by the obsolete-run classifier. It tolerates a
// strictly newer coalesced request while still validating every immutable and
// current target, authority, provider, and capture fence.
func validateMatchingRunFenceForObsolescence(ctx context.Context, tx bun.Tx, runID uuid.UUID) error {
	return validateMatchingRunFenceWithRequestMode(ctx, tx, runID, 2, true, true, false, nil)
}

func validateMatchingRunFenceWithRequestMode(ctx context.Context, tx bun.Tx, runID uuid.UUID, fenceVersion int, requireFreshGrouping, allowAdvancedRequest, requireCurrentCapture bool, manualContext *manualReviewFenceContext) error {
	return checkMatchingRunFence(ctx, tx, runID, fenceVersion, requireFreshGrouping, allowAdvancedRequest, requireCurrentCapture, manualContext, true)
}

func checkMatchingRunFence(ctx context.Context, tx bun.Tx, runID uuid.UUID, fenceVersion int, requireFreshGrouping, allowAdvancedRequest, requireCurrentCapture bool, manualContext *manualReviewFenceContext, locking bool) error {
	if fenceVersion != 2 {
		return fmt.Errorf("matching run fence version is unsupported")
	}
	var dirty bool
	if err := tx.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &dirty); err != nil {
		return fmt.Errorf("validate matching target fence: read grouping freshness: %w", err)
	}
	if dirty && requireFreshGrouping {
		return ErrMatchingTargetNeedsRefresh
	}
	var run struct {
		PlanDigest    []byte `bun:"plan_digest"`
		Plan          []byte `bun:"immutable_plan"`
		IntentDigest  []byte `bun:"intent_digest"`
		Intent        []byte `bun:"intent"`
		IntentVersion int    `bun:"intent_version"`
	}
	if err := tx.NewRaw(`SELECT run.plan_digest,run.immutable_plan,acquisition.intent_digest,acquisition.intent,acquisition.intent_version
		FROM matching_run run JOIN matching_acquisition acquisition ON acquisition.run_id=run.id WHERE run.id=?`, runID).
		Scan(ctx, &run.PlanDigest, &run.Plan, &run.IntentDigest, &run.Intent, &run.IntentVersion); err != nil {
		return fmt.Errorf("validate matching target fence: read immutable plan: %w", err)
	}
	var plan struct {
		SchemaVersion          int             `json:"schema_version"`
		Intent                 string          `json:"intent"`
		Mode                   string          `json:"mode"`
		TargetCaptureDigest    string          `json:"target_capture_digest"`
		MetadataCaptureDigest  string          `json:"metadata_capture_digest"`
		ArtistQueryPlanVersion int             `json:"artist_query_plan_version"`
		QueryDescriptor        json.RawMessage `json:"query_descriptor"`
		FallbackQueryPlan      json.RawMessage `json:"fallback_query_plan"`
	}
	if json.Unmarshal(run.Plan, &plan) != nil || plan.Mode != "automatic" || plan.TargetCaptureDigest == "" {
		return fmt.Errorf("validate matching target fence: version-2 plan is invalid")
	}
	switch {
	case plan.SchemaVersion == 4 && run.IntentVersion == matchingAutomaticAcquisitionIntentVersion:
		if plan.Intent != "automatic_artist_acquisition" || plan.ArtistQueryPlanVersion < 1 || len(plan.QueryDescriptor) == 0 {
			return fmt.Errorf("validate matching target fence: version-2 plan is invalid")
		}
	case plan.SchemaVersion == 5 && run.IntentVersion == matchingAutomaticFallbackAcquisitionIntentVersion:
		if plan.Intent != "automatic_fallback_acquisition" || plan.MetadataCaptureDigest == "" || len(plan.FallbackQueryPlan) == 0 {
			return fmt.Errorf("validate matching target fence: version-3 fallback plan is invalid")
		}
	default:
		return fmt.Errorf("validate matching target fence: version-2 plan is invalid")
	}
	canonicalPlan, err := canonicalMatchingJSON(run.Plan)
	if err != nil {
		return fmt.Errorf("validate matching target fence: canonicalize plan: %w", err)
	}
	planDigest := sha256.Sum256(canonicalPlan)
	if !equalDigest(run.PlanDigest, planDigest[:]) {
		return fmt.Errorf("validate matching target fence: immutable plan digest changed")
	}
	var intent MatchingAcquisitionIntent
	if json.Unmarshal(run.Intent, &intent) != nil || intent.FenceVersion != 2 || intent.SchemaVersion != run.IntentVersion ||
		(run.IntentVersion != matchingAutomaticAcquisitionIntentVersion && run.IntentVersion != matchingAutomaticFallbackAcquisitionIntentVersion) {
		return fmt.Errorf("validate matching target fence: automatic acquisition intent is invalid")
	}
	if err := validateCanonicalMatchingAcquisitionIntent(intent, run.IntentDigest, run.PlanDigest, run.Plan); err != nil {
		return fmt.Errorf("validate matching target fence: %w", err)
	}
	var targets []struct {
		GroupID           uuid.UUID       `bun:"group_id"`
		Revision          string          `bun:"captured_group_revision"`
		Capture           json.RawMessage `bun:"target_capture"`
		CaptureDigest     []byte          `bun:"target_capture_digest"`
		RequestGeneration *int64          `bun:"reconciliation_generation"`
	}
	var targetLock, generationLock, groupLock string
	if locking {
		targetLock, generationLock, groupLock = " FOR UPDATE", " FOR SHARE", " FOR NO KEY UPDATE"
	}
	if err := tx.NewRaw(`SELECT group_id,captured_group_revision,target_capture,target_capture_digest,reconciliation_generation
			FROM matching_run_target WHERE run_id=? ORDER BY group_id`+targetLock, runID).Scan(ctx, &targets); err != nil {
		return fmt.Errorf("validate matching target fence: read immutable targets: %w", err)
	}
	if len(targets) != 1 || len(targets[0].Capture) == 0 || len(targets[0].CaptureDigest) != sha256.Size {
		return fmt.Errorf("validate matching target fence: version-2 target capture is missing")
	}
	target := targets[0]
	if target.RequestGeneration != nil {
		var requested int64
		if err := tx.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`+generationLock, target.GroupID).Scan(ctx, &requested); err != nil || (requested != *target.RequestGeneration && (!allowAdvancedRequest || requested <= *target.RequestGeneration)) {
			return matchConflict("target_request_generation", slog.String("group_id", target.GroupID.String()), slog.Bool("generation_unavailable", err != nil),
				slog.Int64("expected_generation", *target.RequestGeneration), slog.Int64("observed_generation", requested))
		}
	}
	storedCanonical, storedHash, err := automaticArtistTargetCaptureDigest(target.Capture)
	if err != nil || !equalDigest(storedHash[:], target.CaptureDigest) || hex.EncodeToString(storedHash[:]) != plan.TargetCaptureDigest {
		return fmt.Errorf("validate matching target fence: immutable target digest differs")
	}
	var original automaticArtistTargetCapture
	if json.Unmarshal(storedCanonical, &original) != nil || original.SchemaVersion != 2 || original.GroupID != target.GroupID || original.GroupRevision != target.Revision {
		return fmt.Errorf("validate matching target fence: immutable target capture is invalid")
	}
	var authority IncomingGroupMatchingAuthority
	if locking {
		authority, err = lockIncomingGroupMatchingAuthority(ctx, tx, target.GroupID)
	} else {
		authority, err = readIncomingGroupMatchingAuthority(ctx, tx, target.GroupID, false)
	}
	if err != nil {
		return err
	}
	manualContinuation := manualContext != nil && manualContext.GroupID == target.GroupID && manualContext.EvaluationRevision != "" &&
		manualContext.CapturedAuthorityRevision == original.AuthorityRevision &&
		authority.Mode == "manual" && authority.Revision == original.AuthorityRevision+1
	automaticAuthorityCurrent := authority.Mode == "automatic" && authority.Revision == original.AuthorityRevision
	manualContinuation = manualContinuation && matchingManualContinuationReceiptExists(ctx, tx, *manualContext)
	if !automaticAuthorityCurrent && !manualContinuation {
		return matchConflict("target_authority", slog.String("group_id", target.GroupID.String()), slog.String("observed_mode", authority.Mode),
			slog.Int64("expected_revision", original.AuthorityRevision), slog.Int64("observed_revision", authority.Revision))
	}
	var group struct {
		Revision string `bun:"revision"`
	}
	// Match delivery's group lock without upgrading it against FK key shares.
	if err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=?`+groupLock, target.GroupID).Scan(ctx, &group); err != nil {
		return ErrIncomingMatchConflict
	}
	if !requireCurrentCapture {
		return nil
	}
	captureAuthorityRevision := authority.Revision
	if manualContinuation {
		captureAuthorityRevision = original.AuthorityRevision
	}
	// Live recapture requires the exact active-ready member identity while the
	// capture keeps the raw group revision for its historical shape.
	activity, err := ReadIncomingMembershipActivity(ctx, tx, target.GroupID)
	if err != nil {
		return fmt.Errorf("validate matching target fence: read target activity: %w", err)
	}
	if manualContext == nil && target.RequestGeneration != nil && (activity.ReviewOnly || len(activity.ActiveReady) == 0) {
		_, err := lateCatalogEvidence(ctx, tx, target.GroupID, runID, "local")
		if err == nil {
			activity.ActiveReady = nil
			for _, member := range original.Members {
				activity.ActiveReady = append(activity.ActiveReady, member.VariantID)
			}
		} else if !errors.Is(err, ErrIncomingMatchingTargetInactive) {
			return err
		}
	}
	if len(activity.ActiveReady) == 0 {
		return matchConflict("target_no_active_ready_members", slog.String("group_id", target.GroupID.String()), slog.Int("ready_count", activity.ReadyCount))
	}
	current, err := readAutomaticArtistTarget(ctx, tx, target.GroupID, group.Revision, captureAuthorityRevision, activity.ActiveReady, activity.ReadyCount, locking)
	if err != nil {
		return fmt.Errorf("validate matching target fence: capture current target: %w", err)
	}
	currentBytes, err := json.Marshal(current)
	if err != nil {
		return fmt.Errorf("validate matching target fence: encode current target: %w", err)
	}
	_, currentHash, err := automaticArtistTargetCaptureDigest(currentBytes)
	if err != nil || currentHash != storedHash {
		return matchConflict("current_target_capture", slog.String("group_id", target.GroupID.String()),
			slog.String("expected_digest", hex.EncodeToString(storedHash[:])), slog.String("observed_digest", hex.EncodeToString(currentHash[:])),
			matchingJSONDiff(storedCanonical, currentBytes))
	}
	return nil
}

func matchingManualContinuationReceiptExists(ctx context.Context, tx bun.Tx, manualContext manualReviewFenceContext) bool {
	var exists bool
	if tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM manual_matching_receipt WHERE group_id=? AND response->>'evaluation_revision'=?)`,
		manualContext.GroupID, manualContext.EvaluationRevision).Scan(ctx, &exists) != nil {
		return false
	}
	return exists
}
