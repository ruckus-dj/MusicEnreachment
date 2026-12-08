package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/matchingpolicy"
	"github.com/uptrace/bun"
)

var ErrIncomingMatchConflict = errors.New("incoming matching snapshot changed")

// ErrMatchingDiscoveryProvenanceMissing marks legacy discovery scopes that
// cannot be validated without re-planning. It remains a conflict for existing
// apply paths, which must not materialize an unproven evaluation.
var ErrMatchingDiscoveryProvenanceMissing = fmt.Errorf("owned discovery provenance is unavailable; replan required: %w", ErrIncomingMatchConflict)

// ErrMatchingTargetNeedsRefresh defers a version-2 automatic delivery while
// source grouping is dirty; the delivery must be retried after reconciliation.
var ErrMatchingTargetNeedsRefresh = errors.New("automatic matching target needs refresh")

// IncomingMatchMemberFence identifies a file member without retaining a
// foreign-key reference to the inventory or media-variant tables.
type IncomingMatchMemberFence struct {
	FileMemberID uuid.UUID
	WorkID       uuid.UUID
	SourceSHA256 []byte
}

type IncomingMatchPosition struct {
	TrackID  uuid.UUID
	Medium   int
	Position int
}

type IncomingMatchCandidate struct {
	FileMemberID     uuid.UUID
	ProviderID       uuid.UUID
	ProviderSourceID uuid.UUID
	ReleaseID        uuid.UUID
	Score            float64
	Evidence         json.RawMessage
	Positions        []IncomingMatchPosition
}

type IncomingMatchGroupEvaluation struct {
	GroupID               uuid.UUID
	GroupRevision         string
	Members               []IncomingMatchMemberFence
	Candidates            []IncomingMatchCandidate
	Evidence              json.RawMessage
	CanonicalDependencies *MatchingCanonicalDependencies
}

// IncomingMatchProviderFence is an accepted configuration/cache identity. The
// repository independently re-reads all three values under the config lock.
type IncomingMatchProviderFence struct {
	ProviderID                 uuid.UUID
	ProviderSourceID           uuid.UUID
	Namespace                  string
	Endpoint                   string
	ConfigurationIdentity      string
	CacheKey                   string
	CacheRevision              *string
	CacheRevisions             map[string]*string
	AcceptedProjectionRevision string
	ObservedProjection         *ProviderMatchingSnapshot `json:"-"`
	// ReleaseKeys is the exact canonical set of provider release keys the
	// evaluation covered. It is carried and persisted, never inferred from the
	// candidate outputs, so an evaluated-empty result still fences the releases
	// it read. Keys are strictly ascending and individually non-empty. The set
	// itself may be empty when the evaluated search inspected no releases.
	ReleaseKeys     []string                           `json:"release_keys"`
	AcoustID        []IncomingMatchAcoustIDFence       `json:"acoustid,omitempty"`
	AcoustIDSources []IncomingMatchAcoustIDSourceFence `json:"acoustid_sources,omitempty"`
}

// IncomingMatchAcoustIDFence binds optional scoring evidence to its exact
// per-file request key and accepted payload revision.
type IncomingMatchAcoustIDFence struct {
	FileMemberID     uuid.UUID                               `json:"file_member_id"`
	CacheKey         string                                  `json:"cache_key"`
	AcceptedRevision string                                  `json:"accepted_revision"`
	SourceInputs     []IncomingMatchAcoustIDSourceInputFence `json:"source_inputs"`
}

// IncomingMatchAcoustIDSourceFence retains every current source-work identity
// used for a requested per-file key, even when no accepted response exists.
type IncomingMatchAcoustIDSourceFence struct {
	FileMemberID             uuid.UUID                               `json:"file_member_id"`
	CacheKey                 string                                  `json:"cache_key"`
	ExpectedAcceptedRevision *string                                 `json:"expected_accepted_revision"`
	SourceInputs             []IncomingMatchAcoustIDSourceInputFence `json:"source_inputs"`
}

type IncomingMatchAcoustIDSourceInputFence struct {
	Capture         IncomingGroupingCapture `json:"capture"`
	RequestCacheKey string                  `json:"request_cache_key"`
}

type IncomingMatchEvaluation struct {
	// ScopeVersion 4 marks a persisted acquisition seal, rather than an
	// immutable search-key plan, as the authority for candidate scope.
	ScopeVersion int
	// TargetFenceVersion 2 binds an acquisition evaluation to its immutable,
	// single-group target capture. Zero retains legacy global-epoch semantics.
	TargetFenceVersion         int
	TargetCaptureDigest        string
	TargetRunID                uuid.UUID
	TargetCapture              json.RawMessage
	ExpectedGroupsRevision     string
	ExpectedGroupingEpoch      int64
	PolicyVersion              string
	MatchingAuthorityMode      string
	MatchingAuthorityRevisions map[uuid.UUID]int64
	Provider                   IncomingMatchProviderFence
	Groups                     []IncomingMatchGroupEvaluation
}

type IncomingMatchEvaluationHeader struct {
	GroupID                       uuid.UUID
	EvaluationRevision            string
	EvaluationEvidence            json.RawMessage
	GroupRevision                 string
	GroupsRevision                string
	GroupingEpoch                 int64
	PolicyVersion                 string
	ProviderID                    uuid.UUID
	ProviderSourceID              uuid.UUID
	ProviderConfigurationIdentity string
	ProviderNamespace             string
	ProviderEndpoint              string
	CacheKey                      string
	CacheRevision                 *string
	ProviderSnapshotRevision      string
	ProviderFences                json.RawMessage
	EvaluatedAt                   time.Time
	MatchingAuthorityMode         string
	MatchingAuthorityRevision     int64
	FenceVersion                  int
	TargetRunID                   uuid.UUID
	TargetCapture                 json.RawMessage
	TargetCaptureDigest           []byte
	FrozenAuthorityVersion        *int
	FrozenRunID                   *uuid.UUID
	FrozenWaitRevision            *int64
	FrozenSealDigest              []byte
	CanonicalDependencies         *MatchingCanonicalDependencies
	CanonicalReviewStale          bool
}

type IncomingMatchReviewSnapshot struct {
	Header                            *IncomingMatchEvaluationHeader
	Candidates                        []IncomingMatchCandidate
	Members                           []uuid.UUID
	AuthorityMode                     string
	AuthorityRevision                 int64
	CurrentLinkedManualMediaSourceIDs []uuid.UUID
}

type IncomingMatchCandidateRepository struct {
	db            *bun.DB
	riverInserter RiverInserter
	albumScorer   PublicationLayoutMatchingScorer
}

func NewIncomingMatchCandidateRepository(db *bun.DB) *IncomingMatchCandidateRepository {
	return &IncomingMatchCandidateRepository{db: db}
}

// WithRiverInserter wires follow-up jobs written in the matching transaction.
func (repository *IncomingMatchCandidateRepository) WithRiverInserter(inserter RiverInserter) *IncomingMatchCandidateRepository {
	if repository == nil {
		return nil
	}
	repository.riverInserter = inserter
	return repository
}

// WithAutomaticAlbumPublicationScorer binds the strict Local layout pair check
// used while freezing an automatic album grant. It is deliberately separate
// from WithRiverInserter so callers that only provide the queue
// continue to compile and run.
func (repository *IncomingMatchCandidateRepository) WithAutomaticAlbumPublicationScorer(scorer PublicationLayoutMatchingScorer) *IncomingMatchCandidateRepository {
	if repository == nil {
		return nil
	}
	repository.albumScorer = scorer
	return repository
}

// Replace atomically publishes evaluated results after validating the current
// group partition, analysis identities, provider configuration, and cache
// revision. Existing results remain untouched on every validation/write error.
func (repository *IncomingMatchCandidateRepository) Replace(ctx context.Context, evaluation IncomingMatchEvaluation) error {
	return repository.replace(ctx, evaluation, nil)
}

// ReplaceIfCurrent publishes only if every group's prior evaluation revision
// still matches the caller's snapshot. A nil revision means never evaluated.
func (repository *IncomingMatchCandidateRepository) ReplaceIfCurrent(ctx context.Context, evaluation IncomingMatchEvaluation, expected map[uuid.UUID]*string) error {
	if expected == nil {
		return fmt.Errorf("replace incoming matches: expected evaluation revisions are required")
	}
	return repository.replace(ctx, evaluation, expected)
}

// lockAndValidateMatchingPrelude establishes the shared mutation/configuration
// gates before locking source, grouping, and provider state. Both evaluation
// publication and decision application must follow this exact order.
type manualReviewFenceContext struct {
	GroupID                   uuid.UUID
	EvaluationRevision        string
	CapturedAuthorityRevision int64
}

func lockAndValidateMatchingPrelude(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation, operation string, manualContexts ...manualReviewFenceContext) error {
	if len(manualContexts) > 1 {
		return ErrIncomingMatchConflict
	}
	var manualContext *manualReviewFenceContext
	if len(manualContexts) == 1 {
		manualContext = &manualContexts[0]
		if len(evaluation.Groups) != 1 || manualContext.GroupID == uuid.Nil || manualContext.GroupID != evaluation.Groups[0].GroupID || manualContext.EvaluationRevision == "" {
			return ErrIncomingMatchConflict
		}
	}
	if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
		return fmt.Errorf("%s: lock source mutation gate: %w", operation, err)
	}
	if evaluation.TargetFenceVersion == 2 && manualContext == nil && evaluation.MatchingAuthorityMode != "manual_review" {
		var frozenLayout string
		err := tx.NewRaw(`SELECT COALESCE(intent->'layout_target', 'null'::jsonb)::text
			FROM matching_acquisition WHERE run_id=? AND intent_version=2`, evaluation.TargetRunID).Scan(ctx, &frozenLayout)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%s: read artist layout target: %w", operation, err)
		}
		layoutTarget := json.RawMessage(frozenLayout)
		if jsonObject(layoutTarget) {
			group := evaluation.Groups[0]
			reviewOnly, err := matchingProviderRefreshReviewOnly(group.Evidence)
			if err != nil {
				return err
			}
			if reviewOnly {
				var review struct {
					PairThreshold string `json:"layout_pair_threshold"`
				}
				var target matchingLayoutTargetEvidence
				if json.Unmarshal(group.Evidence, &review) != nil ||
					json.Unmarshal(layoutTarget, &target) != nil || review.PairThreshold == "" {
					return ErrIncomingMatchConflict
				}
				target.PairThreshold = review.PairThreshold
				layoutTarget, err = json.Marshal(target)
				if err != nil {
					return err
				}
			}
			if _, err := RecheckMatchingLayoutTargetTx(ctx, tx, evaluation.Groups[0].GroupID, MatchingLayoutPolicyVersion, layoutTarget); err != nil {
				return err
			}
		}
	}
	keys := matchingAcoustIDCacheKeys(evaluation.Provider)
	if len(keys) != 0 {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "acoustid-config"); err != nil {
			return fmt.Errorf("%s: lock AcoustID configuration: %w", operation, err)
		}
		if err := lockAcoustIDCacheKeys(ctx, tx, officialAcoustIDSourceID(), keys, false); err != nil {
			return fmt.Errorf("%s: lock AcoustID response keys: %w", operation, err)
		}
	}
	if err := lockCurrentIncomingSourceRows(ctx, tx); err != nil {
		return err
	}
	var state struct {
		Revision     int64 `bun:"revision"`
		NeedsRefresh bool  `bun:"needs_refresh"`
	}
	if err := tx.NewRaw(`SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true FOR SHARE`).Scan(ctx, &state); err != nil {
		return fmt.Errorf("%s: lock grouping state: %w", operation, err)
	}
	if state.NeedsRefresh || manualContext == nil && evaluation.TargetFenceVersion != 2 && state.Revision != evaluation.ExpectedGroupingEpoch {
		return matchConflict("grouping_state", slog.Bool("needs_refresh", state.NeedsRefresh),
			slog.Int64("expected_grouping_epoch", evaluation.ExpectedGroupingEpoch), slog.Int64("observed_grouping_epoch", state.Revision))
	}
	if err := validateCurrentMatchGroups(ctx, tx, evaluation, manualContext != nil); err != nil {
		return err
	}
	if evaluation.TargetFenceVersion == 2 {
		var target struct {
			GroupID uuid.UUID       `bun:"group_id"`
			Capture json.RawMessage `bun:"target_capture"`
			Digest  []byte          `bun:"target_capture_digest"`
		}
		if err := tx.NewRaw(`SELECT group_id,target_capture,target_capture_digest FROM matching_run_target WHERE run_id=?`, evaluation.TargetRunID).Scan(ctx, &target); err != nil ||
			target.GroupID != evaluation.Groups[0].GroupID || len(target.Digest) != sha256.Size || !equalDigest(target.Digest, mustDecodeSHA256(evaluation.TargetCaptureDigest)) {
			return matchConflict("target_identity_or_digest", slog.String("expected_digest", evaluation.TargetCaptureDigest), slog.String("observed_digest", hex.EncodeToString(target.Digest)))
		}
		canonicalCapture, err := canonicalMatchingJSON(evaluation.TargetCapture)
		canonicalTarget, targetErr := canonicalMatchingJSON(target.Capture)
		if err != nil || targetErr != nil || !bytes.Equal(canonicalCapture, canonicalTarget) {
			return matchConflict("target_capture_binding", matchingJSONDiff(evaluation.TargetCapture, target.Capture))
		}
		if err := validateMatchingRunFenceCurrentTarget(ctx, tx, evaluation.TargetRunID, manualContext); err != nil {
			return err
		}
		var generationCurrent bool
		if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM matching_run_target target
				JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
				WHERE target.run_id=? AND target.group_id=?
				AND generation.current_run_id=target.run_id AND generation.high_water=target.target_generation
				AND (
					(COALESCE((SELECT authority.mode FROM incoming_group_matching_authority authority WHERE authority.group_id=target.group_id),'automatic')='automatic'
					 AND COALESCE((SELECT authority.revision FROM incoming_group_matching_authority authority WHERE authority.group_id=target.group_id),0)=target.authority_revision)
					OR (?::uuid IS NOT NULL
					 AND target.group_id=? AND target.authority_revision=?
					 AND (SELECT authority.mode FROM incoming_group_matching_authority authority WHERE authority.group_id=target.group_id)='manual'
					 AND (SELECT authority.revision FROM incoming_group_matching_authority authority WHERE authority.group_id=target.group_id)=?+1
					 AND EXISTS (SELECT 1 FROM manual_matching_receipt receipt WHERE receipt.group_id=target.group_id AND receipt.response->>'evaluation_revision'=?))
				)
			)`, evaluation.TargetRunID, evaluation.Groups[0].GroupID,
			nullableManualContext(manualContext), nullableManualContext(manualContext), nullableManualAuthorityRevision(manualContext), nullableManualAuthorityRevision(manualContext), nullableManualEvaluationRevision(manualContext)).Scan(ctx, &generationCurrent); err != nil {
			return fmt.Errorf("%s: validate target generation: %w", operation, err)
		}
		if !generationCurrent {
			return matchConflict("target_generation_or_authority", slog.String("group_id", evaluation.Groups[0].GroupID.String()))
		}
	}
	return nil
}

func nullableManualContext(context *manualReviewFenceContext) any {
	if context == nil {
		return nil
	}
	return context.GroupID
}

func nullableManualAuthorityRevision(context *manualReviewFenceContext) any {
	if context == nil {
		return nil
	}
	return context.CapturedAuthorityRevision
}

func nullableManualEvaluationRevision(context *manualReviewFenceContext) any {
	if context == nil {
		return nil
	}
	return context.EvaluationRevision
}

func matchingAcoustIDCacheKeys(fence IncomingMatchProviderFence) []string {
	unique := make(map[string]bool, len(fence.AcoustID)+len(fence.AcoustIDSources))
	for _, response := range fence.AcoustID {
		if response.CacheKey != "" {
			unique[response.CacheKey] = true
		}
	}
	for _, source := range fence.AcoustIDSources {
		if source.CacheKey != "" {
			unique[source.CacheKey] = true
		}
	}
	keys := make([]string, 0, len(unique))
	for key := range unique {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (repository *IncomingMatchCandidateRepository) replace(ctx context.Context, evaluation IncomingMatchEvaluation, expected map[uuid.UUID]*string) error {
	if err := validateIncomingMatchEvaluation(evaluation); err != nil {
		return err
	}
	if evaluation.TargetFenceVersion == 2 && (evaluation.TargetRunID == uuid.Nil || len(evaluation.TargetCapture) == 0) {
		return fmt.Errorf("replace incoming matches: version-2 target authority is required")
	}
	if expected != nil {
		if len(expected) != len(evaluation.Groups) {
			return fmt.Errorf("replace incoming matches: expected one prior revision per group")
		}
		for _, group := range evaluation.Groups {
			if _, ok := expected[group.GroupID]; !ok {
				return fmt.Errorf("replace incoming matches: prior revision is missing for group")
			}
		}
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return replaceIncomingMatchesTx(ctx, tx, evaluation, expected, "automatic", lockAndValidateMatchProvider)
	})
}

// replaceIncomingMatchesTx publishes evaluated results inside a caller-owned
// transaction. Keep the shared validation, lock, CAS, and write path here so
// standalone evaluation and durable delivery publication have identical fences.
func replaceIncomingMatchesTx(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation, expected map[uuid.UUID]*string, allowedAuthorityMode string, validateProvider func(context.Context, bun.Tx, IncomingMatchEvaluation) error) error {
	if allowedAuthorityMode != "automatic" && allowedAuthorityMode != "manual_review" {
		return fmt.Errorf("replace incoming matches: invalid authority mode")
	}
	if err := validateIncomingMatchEvaluation(evaluation); err != nil {
		return err
	}
	if evaluation.TargetFenceVersion == 2 && (evaluation.TargetRunID == uuid.Nil || len(evaluation.TargetCapture) == 0) {
		return fmt.Errorf("replace incoming matches: version-2 target authority is required")
	}
	if expected != nil {
		if len(expected) != len(evaluation.Groups) {
			return fmt.Errorf("replace incoming matches: expected one prior revision per group")
		}
		for _, group := range evaluation.Groups {
			if _, ok := expected[group.GroupID]; !ok {
				return fmt.Errorf("replace incoming matches: prior revision is missing for group")
			}
		}
	}
	// Canonical lock order: source mutation gate, AcoustID configuration,
	// ordered cache-key gates, current source/group state, group authority,
	// provider rows, then evaluation revisions. Apply and publication share this
	// exact prelude.
	if err := lockAndValidateMatchingPrelude(ctx, tx, evaluation, "replace incoming matches"); err != nil {
		return err
	}
	if evaluation.MatchingAuthorityMode != "" && evaluation.MatchingAuthorityMode != allowedAuthorityMode {
		return fmt.Errorf("replace incoming matches: evaluation authority mode is invalid")
	}
	if len(evaluation.MatchingAuthorityRevisions) != 0 && len(evaluation.MatchingAuthorityRevisions) != len(evaluation.Groups) {
		return fmt.Errorf("replace incoming matches: captured authority scope differs from evaluation")
	}
	authorities := make(map[uuid.UUID]IncomingGroupMatchingAuthority, len(evaluation.Groups))
	for _, group := range evaluation.Groups {
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, group.GroupID)
		if err != nil {
			return err
		}
		expectedAuthorityRevision, hasAuthorityRevision := evaluation.MatchingAuthorityRevisions[group.GroupID]
		if len(evaluation.MatchingAuthorityRevisions) == 0 {
			expectedAuthorityRevision = authority.Revision
		} else if !hasAuthorityRevision {
			return fmt.Errorf("replace incoming matches: captured authority is missing for group")
		}
		modeAllowed := authority.Mode == "automatic"
		if allowedAuthorityMode == "manual_review" {
			modeAllowed = authority.Mode == "automatic" || authority.Mode == "manual"
		}
		if !modeAllowed || authority.Revision != expectedAuthorityRevision {
			return matchConflict("evaluation_authority", slog.String("group_id", group.GroupID.String()), slog.String("authority_mode", authority.Mode),
				slog.Int64("expected_revision", expectedAuthorityRevision), slog.Int64("observed_revision", authority.Revision))
		}
		authorities[group.GroupID] = authority
	}
	if err := validateProvider(ctx, tx, evaluation); err != nil {
		return err
	}
	orderedGroups := append([]IncomingMatchGroupEvaluation(nil), evaluation.Groups...)
	sort.Slice(orderedGroups, func(i, j int) bool { return orderedGroups[i].GroupID.String() < orderedGroups[j].GroupID.String() })
	for _, group := range orderedGroups {
		if expected == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+group.GroupID.String()); err != nil {
			return fmt.Errorf("replace incoming matches: lock prior evaluation: %w", err)
		}
		var current sql.NullString
		err := tx.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, group.GroupID).Scan(ctx, &current)
		if errors.Is(err, sql.ErrNoRows) {
			if expected[group.GroupID] != nil {
				return matchConflict("prior_evaluation_missing", slog.String("group_id", group.GroupID.String()), slog.Any("expected_revision", expected[group.GroupID]))
			}
		} else if err != nil {
			return fmt.Errorf("replace incoming matches: read prior evaluation revision: %w", err)
		} else if !current.Valid || expected[group.GroupID] == nil || current.String != *expected[group.GroupID] {
			return matchConflict("prior_evaluation_revision", slog.String("group_id", group.GroupID.String()),
				slog.Any("expected_revision", expected[group.GroupID]), slog.String("observed_revision", current.String))
		}
	}
	for _, group := range orderedGroups {
		if group.CanonicalDependencies != nil {
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *group.CanonicalDependencies); err != nil {
				return fmt.Errorf("replace incoming matches: validate canonical dependencies: %w", err)
			}
		}
	}
	// All group revisions are locked and compared before the first header is
	// removed, so no group can be published from a partially acquired snapshot.
	for _, group := range evaluation.Groups {
		authority := authorities[group.GroupID]
		if _, err := tx.NewRaw(`DELETE FROM incoming_match_evaluation WHERE group_id=?`, group.GroupID).Exec(ctx); err != nil {
			return fmt.Errorf("replace incoming match evaluation: remove previous result: %w", err)
		}
		providerFences, err := json.Marshal(evaluation.Provider)
		if err != nil {
			return fmt.Errorf("replace incoming match evaluation: encode provider fences: %w", err)
		}
		evaluationRevision := uuid.NewString()
		groupEvidence := group.Evidence
		if len(groupEvidence) == 0 {
			groupEvidence = json.RawMessage(`{}`)
		}
		if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation
				(group_id, evaluation_revision, evaluation_evidence, group_revision, groups_revision, grouping_epoch, policy_version,
				provider_source_id, provider_id, provider_configuration_identity, provider_namespace, provider_endpoint,
				cache_key, cache_revision, provider_snapshot_revision, provider_fences, matching_authority_mode, matching_authority_revision,
				fence_version, target_run_id, target_capture, target_capture_digest, canonical_dependencies)
			VALUES (?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?, ?::jsonb, ?, ?::jsonb)`, group.GroupID, evaluationRevision, string(groupEvidence), group.GroupRevision,
			evaluation.ExpectedGroupsRevision, evaluation.ExpectedGroupingEpoch, evaluation.PolicyVersion,
			evaluation.Provider.ProviderSourceID, evaluation.Provider.ProviderID,
			evaluation.Provider.ConfigurationIdentity, evaluation.Provider.Namespace, evaluation.Provider.Endpoint,
			evaluation.Provider.CacheKey, evaluation.Provider.CacheRevision, evaluation.Provider.AcceptedProjectionRevision, string(providerFences), allowedAuthorityMode, authority.Revision,
			persistedMatchingFenceVersion(evaluation.TargetFenceVersion), nullableMatchingRunID(evaluation.TargetFenceVersion, evaluation.TargetRunID), nullableJSON(evaluation.TargetCapture), nullableMatchingTargetDigest(evaluation.TargetFenceVersion, evaluation.TargetCaptureDigest), canonicalDependenciesJSON(group.CanonicalDependencies)).Exec(ctx); err != nil {
			return fmt.Errorf("replace incoming match evaluation: insert header: %w", err)
		}
		if err := insertMatchingCanonicalDependencyIndex(ctx, tx, group.GroupID, evaluationRevision, group.CanonicalDependencies); err != nil {
			return err
		}
		if err := copyIncomingMatchMembers(ctx, tx, group); err != nil {
			return err
		}
	}
	return nil
}

func validateIncomingMatchEvaluation(evaluation IncomingMatchEvaluation) error {
	return validateIncomingMatchEvaluationStructure(evaluation, true)
}

// validateIncomingMatchEvaluationStructure checks the caller-controlled shape
// before publisher authority is read. A delivery publisher may defer requiring
// the v2 run and capture until it derives those fields from the immutable run.
func validateIncomingMatchEvaluationStructure(evaluation IncomingMatchEvaluation, requireTargetAuthority bool) error {
	if evaluation.TargetFenceVersion != 0 && (evaluation.TargetFenceVersion != 2 || evaluation.TargetCaptureDigest == "" || len(evaluation.Groups) != 1) ||
		(evaluation.ScopeVersion != 0 && evaluation.ScopeVersion != 4) || evaluation.ExpectedGroupsRevision == "" || evaluation.ExpectedGroupingEpoch < 0 || !matchingpolicy.Supported(evaluation.PolicyVersion) ||
		evaluation.Provider.ProviderID == uuid.Nil || evaluation.Provider.ProviderSourceID == uuid.Nil ||
		evaluation.Provider.Namespace == "" || evaluation.Provider.Endpoint == "" || evaluation.Provider.ConfigurationIdentity == "" || evaluation.Provider.CacheKey == "" || evaluation.Provider.AcceptedProjectionRevision == "" || len(evaluation.Groups) == 0 {
		return fmt.Errorf("replace incoming matches: complete snapshot and provider fences are required")
	}
	if evaluation.TargetFenceVersion == 2 && (requireTargetAuthority && (evaluation.TargetRunID == uuid.Nil || !jsonObject(evaluation.TargetCapture)) ||
		len(evaluation.TargetCapture) > 0 && !jsonObject(evaluation.TargetCapture) || len(mustDecodeSHA256(evaluation.TargetCaptureDigest)) != sha256.Size) {
		return fmt.Errorf("replace incoming matches: version-2 target authority is incomplete")
	}
	if !canonicalReleaseKeys(evaluation.Provider.ReleaseKeys) {
		return fmt.Errorf("replace incoming matches: evaluated release keys must be sorted, deduplicated, and individually non-empty")
	}
	seenAcoustID := make(map[uuid.UUID]bool, len(evaluation.Provider.AcoustID))
	for _, fence := range evaluation.Provider.AcoustID {
		if fence.FileMemberID == uuid.Nil || fence.CacheKey == "" || fence.AcceptedRevision == "" || len(fence.SourceInputs) == 0 || seenAcoustID[fence.FileMemberID] {
			return fmt.Errorf("replace incoming matches: AcoustID cache fence is invalid")
		}
		matchedKey := false
		seenWork := make(map[uuid.UUID]bool, len(fence.SourceInputs))
		for _, input := range fence.SourceInputs {
			capture := input.Capture
			if capture.WorkID == uuid.Nil || capture.VariantID != fence.FileMemberID || capture.FingerprintResultID == nil || capture.FingerprintWinner == nil || capture.Fingerprint == nil || capture.FingerprintVersion == nil || capture.FingerprintAlgorithmNamespace == nil || capture.FingerprintAlgorithmID == nil || capture.FingerprintParserVersion == nil || input.RequestCacheKey == "" || seenWork[capture.WorkID] {
				return fmt.Errorf("replace incoming matches: AcoustID source input is invalid")
			}
			seenWork[capture.WorkID] = true
			if input.RequestCacheKey == fence.CacheKey {
				matchedKey = true
			}
			key, err := acoustIDRequestCacheKey(capture)
			if err != nil || key != input.RequestCacheKey {
				return fmt.Errorf("replace incoming matches: AcoustID request key differs from copied source input")
			}
		}
		if !matchedKey {
			return fmt.Errorf("replace incoming matches: AcoustID request key does not identify a current source input")
		}
		seenAcoustID[fence.FileMemberID] = true
	}
	seenAcoustIDSources := make(map[uuid.UUID]bool, len(evaluation.Provider.AcoustIDSources))
	for _, fence := range evaluation.Provider.AcoustIDSources {
		if fence.FileMemberID == uuid.Nil || fence.CacheKey == "" || fence.ExpectedAcceptedRevision != nil && *fence.ExpectedAcceptedRevision == "" || len(fence.SourceInputs) == 0 || seenAcoustIDSources[fence.FileMemberID] {
			return fmt.Errorf("replace incoming matches: AcoustID source fence is invalid")
		}
		matchedKey := false
		seenWork := make(map[uuid.UUID]bool, len(fence.SourceInputs))
		for _, input := range fence.SourceInputs {
			capture := input.Capture
			if capture.WorkID == uuid.Nil || capture.VariantID != fence.FileMemberID || input.RequestCacheKey == "" || seenWork[capture.WorkID] {
				return fmt.Errorf("replace incoming matches: AcoustID source input is invalid")
			}
			seenWork[capture.WorkID] = true
			if input.RequestCacheKey == fence.CacheKey {
				matchedKey = true
			}
			key, err := acoustIDRequestCacheKey(capture)
			if err != nil || key != input.RequestCacheKey {
				return fmt.Errorf("replace incoming matches: AcoustID request key differs from copied source input")
			}
		}
		if !matchedKey {
			return fmt.Errorf("replace incoming matches: AcoustID source key does not identify a current source input")
		}
		seenAcoustIDSources[fence.FileMemberID] = true
	}
	for _, fence := range evaluation.Provider.AcoustID {
		sourceFound := false
		for _, source := range evaluation.Provider.AcoustIDSources {
			if source.FileMemberID == fence.FileMemberID && source.CacheKey == fence.CacheKey &&
				source.ExpectedAcceptedRevision != nil && *source.ExpectedAcceptedRevision == fence.AcceptedRevision && reflect.DeepEqual(source.SourceInputs, fence.SourceInputs) {
				sourceFound = true
				break
			}
		}
		if !sourceFound {
			return fmt.Errorf("replace incoming matches: AcoustID response fence lacks its source fence")
		}
	}
	seenGroups := make(map[uuid.UUID]bool, len(evaluation.Groups))
	evaluatedMembers := make(map[uuid.UUID]bool)
	for _, group := range evaluation.Groups {
		if group.GroupID == uuid.Nil || group.GroupRevision == "" || len(group.Members) == 0 || seenGroups[group.GroupID] {
			return fmt.Errorf("replace incoming matches: group identity or members are invalid")
		}
		seenGroups[group.GroupID] = true
		members := make(map[uuid.UUID]bool, len(group.Members))
		for _, member := range group.Members {
			if member.FileMemberID == uuid.Nil || member.WorkID == uuid.Nil || members[member.FileMemberID] || len(member.SourceSHA256) != 0 && len(member.SourceSHA256) != 32 {
				return fmt.Errorf("replace incoming matches: member fence is invalid")
			}
			members[member.FileMemberID] = true
			evaluatedMembers[member.FileMemberID] = true
		}
		if len(group.Evidence) != 0 && !jsonObject(group.Evidence) {
			return fmt.Errorf("replace incoming matches: group evidence must be a JSON object")
		}
		for _, candidate := range group.Candidates {
			if !members[candidate.FileMemberID] || candidate.ProviderID != evaluation.Provider.ProviderID || candidate.ProviderSourceID != evaluation.Provider.ProviderSourceID || candidate.ReleaseID == uuid.Nil || math.IsNaN(candidate.Score) || math.IsInf(candidate.Score, 0) || candidate.Score < 0 || candidate.Score > 1 || !jsonObject(candidate.Evidence) {
				return fmt.Errorf("replace incoming matches: candidate is invalid")
			}
			positions := make(map[[2]int]bool, len(candidate.Positions))
			for _, position := range candidate.Positions {
				key := [2]int{position.Medium, position.Position}
				if position.TrackID == uuid.Nil || position.Medium < 0 || position.Position < 0 || positions[key] {
					return fmt.Errorf("replace incoming matches: candidate position is invalid")
				}
				positions[key] = true
			}
		}
	}
	for _, acoustID := range evaluation.Provider.AcoustIDSources {
		if !evaluatedMembers[acoustID.FileMemberID] {
			return fmt.Errorf("replace incoming matches: AcoustID source input is outside evaluated members")
		}
	}
	return nil
}

func nullableMatchingRunID(version int, runID uuid.UUID) any {
	if version != 2 {
		return nil
	}
	return runID
}

func persistedMatchingFenceVersion(version int) int {
	if version == 2 {
		return 2
	}
	return 1
}

func nullableMatchingTargetDigest(version int, digest string) any {
	if version != 2 {
		return nil
	}
	return mustDecodeSHA256(digest)
}

func canonicalReleaseKeys(keys []string) bool {
	for index, key := range keys {
		if key == "" || index > 0 && keys[index-1] >= key {
			return false
		}
	}
	return true
}

func jsonObject(data json.RawMessage) bool {
	var value map[string]json.RawMessage
	return len(data) > 0 && json.Unmarshal(data, &value) == nil && value != nil
}

func validateCurrentMatchGroups(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation, activeFence bool) error {
	if activeFence || evaluation.TargetFenceVersion == 2 {
		return validateActiveCurrentMatchGroups(ctx, tx, evaluation)
	}
	var currentGroups []struct {
		ID       uuid.UUID `bun:"id"`
		Revision string    `bun:"revision"`
	}
	if err := tx.NewRaw(`SELECT id, revision FROM incoming_group ORDER BY id FOR SHARE`).Scan(ctx, &currentGroups); err != nil {
		return fmt.Errorf("replace incoming matches: lock current groups: %w", err)
	}
	identities := make([]struct {
		ID       string   `json:"id"`
		Revision string   `json:"revision"`
		Members  []string `json:"members"`
	}, 0, len(currentGroups))
	for _, group := range currentGroups {
		var members []uuid.UUID
		if err := tx.NewRaw(`SELECT variant_id FROM incoming_group_member WHERE group_id=? AND ready=true ORDER BY variant_id FOR SHARE`, group.ID).Scan(ctx, &members); err != nil {
			return fmt.Errorf("replace incoming matches: lock current group members: %w", err)
		}
		if len(members) == 0 {
			continue
		}
		identity := struct {
			ID       string   `json:"id"`
			Revision string   `json:"revision"`
			Members  []string `json:"members"`
		}{ID: group.ID.String(), Revision: group.Revision, Members: make([]string, len(members))}
		for memberIndex, member := range members {
			identity.Members[memberIndex] = member.String()
		}
		identities = append(identities, identity)
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return fmt.Errorf("replace incoming matches: encode current groups revision: %w", err)
	}
	revision := sha256.Sum256(encoded)
	if evaluation.ExpectedGroupsRevision == "" || hex.EncodeToString(revision[:]) != evaluation.ExpectedGroupsRevision {
		return ErrIncomingMatchConflict
	}
	for _, expected := range evaluation.Groups {
		var actualRevision string
		if err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=? FOR SHARE`, expected.GroupID).Scan(ctx, &actualRevision); err != nil {
			return ErrIncomingMatchConflict
		}
		if actualRevision != expected.GroupRevision {
			return ErrIncomingMatchConflict
		}
		var actual []struct {
			VariantID uuid.UUID `bun:"variant_id"`
			Ready     bool      `bun:"ready"`
		}
		if err := tx.NewRaw(`SELECT variant_id, ready FROM incoming_group_member WHERE group_id=? ORDER BY variant_id FOR SHARE`, expected.GroupID).Scan(ctx, &actual); err != nil {
			return fmt.Errorf("replace incoming matches: read current group members: %w", err)
		}
		if len(actual) != len(expected.Members) {
			return ErrIncomingMatchConflict
		}
		members := append([]IncomingMatchMemberFence(nil), expected.Members...)
		sort.Slice(members, func(i, j int) bool { return members[i].FileMemberID.String() < members[j].FileMemberID.String() })
		for i, member := range actual {
			if !member.Ready || member.VariantID != members[i].FileMemberID {
				return ErrIncomingMatchConflict
			}
		}
	}
	byVariant, err := loadCurrentMatchWitnessCaptures(ctx, tx, evaluation.Groups)
	if err != nil {
		return err
	}
	for _, group := range evaluation.Groups {
		for _, member := range group.Members {
			captures := byVariant[member.FileMemberID]
			matched := false
			for _, capture := range captures {
				if capture.Ready && capture.WorkID == member.WorkID && equalOptionalBytes(capture.SourceSHA256, member.SourceSHA256) {
					matched = true
					break
				}
			}
			if !matched {
				return ErrIncomingMatchConflict
			}
		}
	}
	return nil
}

func validateActiveCurrentMatchGroups(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation) error {
	// Both scoped evaluators use the exact ready active membership. Sealed
	// automatic results carry the raw revision; manual release review carries
	// the active revision it received from the Incoming screen.
	if len(evaluation.Groups) != 1 {
		return ErrIncomingMatchConflict
	}
	expected := evaluation.Groups[0]
	fence, err := readIncomingActiveGroupFence(ctx, tx, expected.GroupID, true)
	if err != nil {
		return err
	}
	revision := fence.ActiveRevision
	if evaluation.TargetFenceVersion == 2 {
		revision = fence.RawRevision
	}
	if revision != expected.GroupRevision {
		return matchConflict("active_group_revision", slog.String("group_id", expected.GroupID.String()),
			slog.String("expected_revision", expected.GroupRevision), slog.String("observed_revision", revision))
	}
	members := append([]IncomingMatchMemberFence(nil), expected.Members...)
	sort.Slice(members, func(i, j int) bool { return members[i].FileMemberID.String() < members[j].FileMemberID.String() })
	if len(members) != len(fence.ActiveMembers) {
		return matchConflict("active_member_count", slog.String("group_id", expected.GroupID.String()),
			slog.Int("expected_count", len(members)), slog.Int("observed_count", len(fence.ActiveMembers)))
	}
	for i, member := range members {
		if member.FileMemberID != fence.ActiveMembers[i] {
			return matchConflict("active_member_identity", slog.String("group_id", expected.GroupID.String()),
				slog.String("expected_member_id", member.FileMemberID.String()), slog.String("observed_member_id", fence.ActiveMembers[i].String()))
		}
	}
	byVariant, err := loadCurrentMatchWitnessCaptures(ctx, tx, evaluation.Groups)
	if err != nil {
		return err
	}
	for _, member := range expected.Members {
		matched := false
		for _, capture := range byVariant[member.FileMemberID] {
			if capture.Ready && capture.WorkID == member.WorkID && equalOptionalBytes(capture.SourceSHA256, member.SourceSHA256) {
				matched = true
				break
			}
		}
		if !matched {
			return matchConflict("active_member_work", slog.String("group_id", expected.GroupID.String()),
				slog.String("member_id", member.FileMemberID.String()), slog.String("expected_work_id", member.WorkID.String()),
				slog.String("expected_source_sha256", hex.EncodeToString(member.SourceSHA256)),
				slog.Int("observed_capture_count", len(byVariant[member.FileMemberID])))
		}
	}
	return nil
}

// loadCurrentMatchWitnessCaptures reads exactly the saved locations of the
// evaluated members. The caller holds the matching prelude's source and group
// fences; a different copy of the variant cannot stand in for a saved witness.
func loadCurrentMatchWitnessCaptures(ctx context.Context, tx bun.Tx, groups []IncomingMatchGroupEvaluation) (map[uuid.UUID][]IncomingGroupingCapture, error) {
	var locations []IncomingGroupingMemberLocation
	for _, group := range groups {
		if len(group.Members) == 0 {
			return nil, ErrIncomingMatchConflict
		}
		members := make([]uuid.UUID, 0, len(group.Members))
		for _, member := range group.Members {
			members = append(members, member.FileMemberID)
		}
		var saved []IncomingGroupingMemberLocation
		if err := tx.NewRaw(`SELECT variant_id, source_root_id AS root_id, work_id, location_id,
				configured_path, inventory_path, relative_path, size_bytes, mtime
			FROM incoming_group_member_location WHERE group_id=? AND variant_id IN (?)`,
			group.GroupID, bun.List(members)).Scan(ctx, &saved); err != nil {
			return nil, fmt.Errorf("read saved matching member locations: %w", err)
		}
		locations = append(locations, saved...)
	}
	byVariant := make(map[uuid.UUID][]IncomingGroupingCapture)
	if len(locations) == 0 {
		return byVariant, nil
	}
	ids := make([]uuid.UUID, 0, len(locations))
	for _, location := range locations {
		ids = append(ids, location.LocationID)
	}
	captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	byLocation := make(map[uuid.UUID]IncomingGroupingCapture, len(captures))
	for _, capture := range captures {
		byLocation[capture.LocationID] = capture
	}
	for _, location := range locations {
		capture, ok := byLocation[location.LocationID]
		if !ok || !matchingLayoutTargetLocationMatches(location, capture) {
			return nil, matchConflict("member_location", slog.String("location_id", location.LocationID.String()))
		}
		byVariant[location.VariantID] = append(byVariant[location.VariantID], capture)
	}
	return byVariant, nil
}

func equalOptionalBytes(left, right []byte) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == 0 && len(right) == 0
	}
	return string(left) == string(right)
}

func lockAndValidateMatchProvider(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation) error {
	return lockAndValidateMatchProviderTx(ctx, tx, evaluation, false)
}

// lockAndValidateSealedMatchingProvider is shared by durable publication and
// apply. Artist runs compare exact accepted responses and semantic projections:
// a sibling lookup can advance observation order without changing any values.
func lockAndValidateSealedMatchingProvider(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation) error {
	if evaluation.TargetFenceVersion == 2 && evaluation.TargetRunID != uuid.Nil {
		artist, err := hasAcceptedArtistResponses(ctx, tx, evaluation.TargetRunID)
		if err != nil {
			return fmt.Errorf("read accepted artist response scope: %w", err)
		}
		if artist {
			return lockAndValidateMatchProviderTx(ctx, tx, evaluation, true)
		}
	}
	return lockAndValidateMatchProvider(ctx, tx, evaluation)
}

func lockAndValidateMatchProviderTx(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation, acceptedArtist bool) error {
	fence := evaluation.Provider
	versioned, err := canonicalProviderFenceVersion(evaluation)
	if err != nil {
		return err
	}
	if acceptedArtist && (evaluation.TargetFenceVersion != 2 || evaluation.TargetRunID == uuid.Nil) {
		return ErrIncomingMatchConflict
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
		return fmt.Errorf("replace incoming matches: lock provider configuration: %w", err)
	}
	var identity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil || identity != fence.ConfigurationIdentity {
		return matchConflict("provider_configuration", slog.String("expected_identity", fence.ConfigurationIdentity),
			slog.String("observed_identity", identity), slog.Bool("configuration_unavailable", err != nil))
	}
	var source struct {
		ConfigurationIdentity string `bun:"configuration_identity"`
		Namespace             string `bun:"namespace"`
		Endpoint              string `bun:"endpoint"`
	}
	if err := tx.NewRaw(`SELECT configuration_identity, namespace, endpoint FROM provider_source WHERE id=? AND provider_id=? FOR SHARE`, fence.ProviderSourceID, fence.ProviderID).Scan(ctx, &source); err != nil || source.ConfigurationIdentity != fence.ConfigurationIdentity || source.Namespace != fence.Namespace || source.Endpoint != fence.Endpoint {
		return ErrIncomingMatchConflict
	}
	queryRevisions := effectiveMatchCacheRevisions(fence)
	if revision, ok := queryRevisions[fence.CacheKey]; !ok || !equalOptionalString(revision, fence.CacheRevision) {
		return ErrIncomingMatchConflict
	}
	keys := make([]string, 0, len(queryRevisions))
	liveKeys := make([]string, 0, len(queryRevisions))
	for key := range queryRevisions {
		if key == "" {
			return ErrIncomingMatchConflict
		}
		keys = append(keys, key)
		if acceptedArtist && !strings.HasPrefix(key, "release-lookup:") {
			// Discovery is validated against the run-owned receipt and phase
			// provenance below, not the mutable shared search cache.
			continue
		}
		if legacyMatchingDiscoveryWithoutProvenance(acceptedArtist, evaluation.TargetFenceVersion, key) {
			// Legacy discovery has no owned proof; it must be replanned.
			return ErrMatchingDiscoveryProvenanceMissing
		}
		if !versioned {
			liveKeys = append(liveKeys, key)
		}
	}
	sort.Strings(keys)
	sort.Strings(liveKeys)
	for _, key := range liveKeys {
		var storedRevision sql.NullString
		err := tx.NewRaw(`SELECT revision FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? FOR SHARE`, fence.ProviderSourceID, key).Scan(ctx, &storedRevision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("replace incoming matches: read provider cache revision: %w", err)
		}
		var revision *string
		if err == nil && storedRevision.Valid {
			revision = &storedRevision.String
		}
		if !equalOptionalString(revision, queryRevisions[key]) {
			return matchConflict("provider_cache_revision", slog.String("cache_key_sha256", matchingDiagnosticHash(key)),
				slog.Any("expected_revision", queryRevisions[key]), slog.Any("observed_revision", revision))
		}
	}
	if len(fence.AcoustID) != 0 || len(fence.AcoustIDSources) != 0 {
		var sourceID, providerID uuid.UUID
		var endpoint, identity string
		if err := tx.NewRaw(`SELECT source.id, source.provider_id, source.endpoint, source.configuration_identity
			FROM provider_source source JOIN provider ON provider.id=source.provider_id WHERE provider.code='acoustid'`).Scan(ctx, &sourceID, &providerID, &endpoint, &identity); err != nil || identity != acoustIDSourceIdentity || endpoint != acoustIDOfficialEndpoint {
			return ErrIncomingMatchConflict
		}
		seenFiles := make(map[uuid.UUID]bool, len(fence.AcoustIDSources))
		var capturesByFile map[uuid.UUID][]IncomingGroupingCapture
		if len(fence.AcoustIDSources) != 0 {
			var err error
			capturesByFile, err = loadCurrentMatchWitnessCaptures(ctx, tx, evaluation.Groups)
			if err != nil {
				return err
			}
		}
		for _, expected := range fence.AcoustIDSources {
			if seenFiles[expected.FileMemberID] {
				return ErrIncomingMatchConflict
			}
			seenFiles[expected.FileMemberID] = true
			current := capturesByFile[expected.FileMemberID]
			if len(current) != len(expected.SourceInputs) {
				return ErrIncomingMatchConflict
			}
			sort.Slice(current, func(i, j int) bool { return current[i].LocationID.String() < current[j].LocationID.String() })
			copied := append([]IncomingMatchAcoustIDSourceInputFence(nil), expected.SourceInputs...)
			sort.Slice(copied, func(i, j int) bool {
				return copied[i].Capture.LocationID.String() < copied[j].Capture.LocationID.String()
			})
			for index, capture := range current {
				// The display-only overlay is intentionally outside this frozen
				// AcoustID evidence envelope.
				observed, frozen := capture, copied[index].Capture
				observed.TagEncoding, frozen.TagEncoding = nil, nil
				// CurrentCaptures joins only a work item whose root, location, and
				// inventory facts still agree. Recheck the operator-visible root
				// state as well: a disabled or stale root is not a current source.
				if !capture.Ready || capture.RootStale ||
					capture.LocationID == uuid.Nil || capture.RootID == uuid.Nil ||
					capture.ConfiguredPath == "" || capture.InventoryPath != capture.ConfiguredPath ||
					capture.RelativePath == "" || capture.SizeBytes < 0 ||
					!reflect.DeepEqual(observed, frozen) {
					return ErrIncomingMatchConflict
				}
				requestKey, keyErr := acoustIDRequestCacheKey(capture)
				if keyErr != nil || requestKey != copied[index].RequestCacheKey {
					return ErrIncomingMatchConflict
				}
			}
			if len(copied) == 0 {
				return ErrIncomingMatchConflict
			}
		}
		for _, expected := range fence.AcoustIDSources {
			var payload []byte
			err := tx.NewRaw(`SELECT payload FROM provider_response_cache WHERE provider_source_id=? AND provider_id=? AND cache_key=? FOR SHARE`, sourceID, providerID, expected.CacheKey).Scan(ctx, &payload)
			if errors.Is(err, sql.ErrNoRows) {
				if expected.ExpectedAcceptedRevision != nil {
					return ErrIncomingMatchConflict
				}
				continue
			}
			if err != nil {
				return ErrIncomingMatchConflict
			}
			if len(payload) == 0 {
				if expected.ExpectedAcceptedRevision != nil {
					return ErrIncomingMatchConflict
				}
				continue
			}
			digest := sha256.Sum256(payload)
			if expected.ExpectedAcceptedRevision == nil || hex.EncodeToString(digest[:]) != *expected.ExpectedAcceptedRevision {
				return ErrIncomingMatchConflict
			}
		}
	}
	// The evaluated release set is carried by the fence, not inferred from the
	// candidate outputs, so an evaluated-empty result still reads and fences the
	// exact releases it covered.
	releaseKeys := fence.ReleaseKeys
	releaseKeyByID := make(map[uuid.UUID]string, len(releaseKeys))
	for _, key := range releaseKeys {
		var id uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, fence.ProviderID, key).Scan(ctx, &id); err != nil {
			return ErrIncomingMatchConflict
		}
		releaseKeyByID[id] = key
	}
	if versioned {
		for _, group := range evaluation.Groups {
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *group.CanonicalDependencies); err != nil {
				return fmt.Errorf("replace incoming matches: validate canonical provider fence: %w", err)
			}
		}
	}
	snapshot, err := readMusicBrainzMatchingSnapshot(ctx, tx, fence.Endpoint, fence.ConfigurationIdentity, releaseKeys, liveKeys, false)
	if err != nil || snapshot.Source.ID != fence.ProviderSourceID || len(snapshot.Releases) != len(releaseKeys) {
		return matchConflict("provider_projection_scope", slog.String("expected_provider_source_id", fence.ProviderSourceID.String()),
			slog.String("observed_provider_source_id", snapshot.Source.ID.String()), slog.Int("expected_release_count", len(releaseKeys)),
			slog.Int("observed_release_count", len(snapshot.Releases)), slog.Bool("snapshot_unavailable", err != nil))
	}
	if acceptedArtist {
		acceptedSource := ProviderSource{
			ID: fence.ProviderSourceID, ProviderID: fence.ProviderID, Namespace: fence.Namespace,
			Endpoint: fence.Endpoint, ConfigurationIdentity: fence.ConfigurationIdentity,
		}
		if versioned {
			if err := validateCanonicalArtistReceiptOwnership(ctx, tx, evaluation.TargetRunID, acceptedSource, releaseKeys, keys); err != nil {
				return fmt.Errorf("replace incoming matches: validate accepted artist responses: %w", err)
			}
		} else if _, err := validateAcceptedMatchingArtistResponsesTx(ctx, tx, evaluation.TargetRunID, acceptedSource, snapshot, keys); err != nil {
			return fmt.Errorf("replace incoming matches: validate accepted artist responses: %w", err)
		}
	} else if !versioned && snapshot.AcceptedProjectionRevision != fence.AcceptedProjectionRevision {
		attrs := []slog.Attr{slog.String("provider_source_id", fence.ProviderSourceID.String()),
			slog.String("expected_revision", fence.AcceptedProjectionRevision), slog.String("observed_revision", snapshot.AcceptedProjectionRevision)}
		return matchConflict("provider_projection_revision", append(attrs, matchingProjectionDiagnostics(fence.ObservedProjection, snapshot)...)...)
	}
	type currentTrack struct {
		releaseKey string
		track      MatchingReleaseTrack
	}
	tracks := make(map[uuid.UUID]currentTrack)
	for _, release := range snapshot.Releases {
		for _, track := range release.Tracks {
			tracks[track.ID] = currentTrack{release.ProviderKey, track}
		}
	}
	for _, group := range evaluation.Groups {
		for _, candidate := range group.Candidates {
			releaseKey, ok := releaseKeyByID[candidate.ReleaseID]
			if !ok {
				return ErrIncomingMatchConflict
			}
			for _, position := range candidate.Positions {
				current, ok := tracks[position.TrackID]
				if !ok || current.releaseKey != releaseKey || current.track.Medium != position.Medium || current.track.Position != position.Position {
					return matchConflict("provider_track_position", slog.String("track_id", position.TrackID.String()), slog.Bool("found", ok),
						slog.String("expected_release_key", releaseKey), slog.String("observed_release_key", current.releaseKey),
						slog.Int("expected_medium", position.Medium), slog.Int("observed_medium", current.track.Medium),
						slog.Int("expected_position", position.Position), slog.Int("observed_position", current.track.Position))
				}
			}
		}
	}
	return nil
}

// A provider fence has one shared release scope. Do not combine different
// groups' snapshots to prove it, or silently mix versioned and legacy fences.
func canonicalProviderFenceVersion(evaluation IncomingMatchEvaluation) (bool, error) {
	versioned := false
	for _, group := range evaluation.Groups {
		if group.CanonicalDependencies != nil {
			versioned = true
			break
		}
	}
	if !versioned {
		return false, nil
	}
	for _, group := range evaluation.Groups {
		deps := group.CanonicalDependencies
		if deps == nil || !canonicalDependenciesValid(*deps) ||
			deps.Scope.ProviderSourceID != evaluation.Provider.ProviderSourceID ||
			deps.Scope.ConfigurationIdentity != evaluation.Provider.ConfigurationIdentity {
			return false, ErrIncomingMatchConflict
		}
		releases := make(map[string]bool)
		for _, ref := range deps.Entities {
			if ref.Kind == "release" && !ref.Absent {
				releases[ref.MBID] = true
			}
		}
		for _, key := range evaluation.Provider.ReleaseKeys {
			if !releases[key] {
				return false, ErrIncomingMatchConflict
			}
		}
	}
	return true, nil
}

// Keep the run-owned receipt and discovery provenance proof without comparing
// the receipt to a mutable shared response or its legacy projection digest.
func validateCanonicalArtistReceiptOwnership(ctx context.Context, tx bun.Tx, runID uuid.UUID, source ProviderSource, releaseKeys, keys []string) error {
	// Reconstruct from the sealed discovery and hydration manifests, which name
	// exact requests. A compact header and a full lookup may share a cache key.
	snapshot, err := readCanonicalAcceptedArtistMatchingSnapshot(ctx, tx, runID, releaseKeys, keys)
	if err != nil {
		return err
	}
	if snapshot.Source.ID != source.ID || snapshot.Source.ProviderID != source.ProviderID ||
		snapshot.Source.Namespace != source.Namespace || snapshot.Source.Endpoint != source.Endpoint ||
		snapshot.Source.ConfigurationIdentity != source.ConfigurationIdentity {
		return errors.New("accepted artist matching source differs from seal")
	}
	return nil
}

func legacyMatchingDiscoveryWithoutProvenance(acceptedArtist bool, targetFenceVersion int, key string) bool {
	return !acceptedArtist && targetFenceVersion != 2 &&
		(strings.HasPrefix(key, "artist-search:") || strings.HasPrefix(key, "artist-release-browse:") || strings.HasPrefix(key, "artist-discography:") ||
			strings.HasPrefix(key, "release-search:") || strings.HasPrefix(key, "recording-search:"))
}

func equalOptionalString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func copyIncomingMatchMembers(ctx context.Context, tx bun.Tx, group IncomingMatchGroupEvaluation) error {
	for _, member := range group.Members {
		if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation_member(group_id, file_member_id, work_id, source_sha256) VALUES (?, ?, ?, ?)`, group.GroupID, member.FileMemberID, member.WorkID, nullableBytes(member.SourceSHA256)).Exec(ctx); err != nil {
			return fmt.Errorf("replace incoming matches: copy member fence: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO incoming_match_evaluation_location
			(group_id, file_member_id, source_root_id, location_id, configured_path, inventory_path, relative_path, size_bytes, mtime)
			SELECT group_id, variant_id, source_root_id, location_id, configured_path, inventory_path, relative_path, size_bytes, mtime
			FROM incoming_group_member_location WHERE group_id=? AND variant_id=?`, group.GroupID, member.FileMemberID).Exec(ctx); err != nil {
			return fmt.Errorf("replace incoming matches: copy member locations: %w", err)
		}
	}
	return nil
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

// Get returns the current evaluation authority, including evaluated-empty.
func (repository *IncomingMatchCandidateRepository) Get(ctx context.Context, groupID uuid.UUID) (*IncomingMatchEvaluationHeader, []IncomingMatchCandidate, error) {
	var header IncomingMatchEvaluationHeader
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		err := tx.NewRaw(`SELECT group_id, evaluation_revision, evaluation_evidence, group_revision, groups_revision, grouping_epoch,
		policy_version, provider_id, provider_source_id, provider_configuration_identity, provider_namespace, provider_endpoint,
		cache_key, cache_revision, provider_snapshot_revision, provider_fences, evaluated_at,
		matching_authority_mode, matching_authority_revision, fence_version, target_run_id, target_capture, target_capture_digest,
		frozen_authority_version, frozen_run_id, frozen_wait_revision, frozen_seal_digest, canonical_dependencies, canonical_review_stale
		FROM incoming_match_evaluation WHERE group_id=?`, groupID).Scan(ctx, &header)
		if errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil {
			return fmt.Errorf("get incoming match evaluation: %w", err)
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &header, nil, nil
}

// GetReviewSnapshot reads the current review scope and decision authority.
func (repository *IncomingMatchCandidateRepository) GetReviewSnapshot(ctx context.Context, groupID uuid.UUID) (*IncomingMatchReviewSnapshot, error) {
	result := &IncomingMatchReviewSnapshot{}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		result.AuthorityMode = "automatic"
		if err := tx.NewRaw(`SELECT mode,revision FROM incoming_group_matching_authority WHERE group_id=?`, groupID).Scan(ctx, &result.AuthorityMode, &result.AuthorityRevision); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("get incoming match review authority: %w", err)
		}
		result.CurrentLinkedManualMediaSourceIDs = make([]uuid.UUID, 0)
		if err := tx.NewRaw(`SELECT DISTINCT identity.media_variant_id
			FROM incoming_group_member_location member
			JOIN source_work_variant_identity identity ON identity.work_id=member.work_id
			JOIN track_source source ON source.media_variant_id=identity.media_variant_id AND source.decision_method='manual'
			WHERE member.group_id=? ORDER BY identity.media_variant_id`, groupID).Scan(ctx, &result.CurrentLinkedManualMediaSourceIDs); err != nil {
			return fmt.Errorf("get incoming match review manual links: %w", err)
		}
		var header IncomingMatchEvaluationHeader
		err := tx.NewRaw(`SELECT group_id, evaluation_revision, evaluation_evidence, group_revision, groups_revision, grouping_epoch,
			policy_version, provider_id, provider_source_id, provider_configuration_identity, provider_namespace, provider_endpoint,
			cache_key, cache_revision, provider_snapshot_revision, provider_fences, evaluated_at,
			matching_authority_mode, matching_authority_revision, fence_version, target_run_id, target_capture, target_capture_digest,
			frozen_authority_version, frozen_run_id, frozen_wait_revision, frozen_seal_digest, canonical_dependencies, canonical_review_stale FROM incoming_match_evaluation WHERE group_id=?`, groupID).Scan(ctx, &header)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get incoming match review: %w", err)
		}
		var rawRevision string
		if err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=?`, groupID).Scan(ctx, &rawRevision); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("get incoming match review group revision: %w", err)
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
		if err != nil {
			return err
		}
		result.Members = activity.ActiveReady
		active := incomingActiveGroupFence{
			RawRevision: rawRevision, ActiveRevision: IncomingActiveRevision(rawRevision, activity.ReadyCount, activity.ActiveReady),
			ActiveMembers: activity.ActiveReady,
		}
		current, err := incomingEvaluationMatchesActiveMembers(ctx, tx, header, active)
		if err != nil {
			return err
		}
		if current {
			result.Header = &header
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}
