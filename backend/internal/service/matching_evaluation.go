package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"reflect"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var ErrMatchingEvaluationDeferred = errors.New("matching evaluation deferred")

// ErrMatchingGroupingDirty is transient: the grouping writer has not yet
// refreshed the globally invalidated partition.
var ErrMatchingGroupingDirty = fmt.Errorf("%w: grouping is dirty", ErrMatchingEvaluationDeferred)

type matchingGroupingSnapshotReader interface {
	Snapshot(context.Context) (IncomingGroupingSnapshot, error)
}

type currentMatchingGroupingReader struct {
	groups *IncomingGroups
}

func (reader currentMatchingGroupingReader) Snapshot(ctx context.Context) (IncomingGroupingSnapshot, error) {
	return reader.groups.snapshot(ctx, false)
}

type matchingCaptureReader interface {
	CurrentCaptures(context.Context) ([]persistence.IncomingGroupingCapture, error)
}

type matchingProviderSnapshotReader interface {
	GetMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error)
}

type matchingAcoustIDSnapshotReader interface {
	GetAcoustIDMatchingSnapshot(context.Context, []string) (persistence.AcoustIDCachedResponseSnapshot, error)
}

type matchingEvaluationStore interface {
	Get(context.Context, uuid.UUID) (*persistence.IncomingMatchEvaluationHeader, []persistence.IncomingMatchCandidate, error)
	ReplaceIfCurrent(context.Context, persistence.IncomingMatchEvaluation, map[uuid.UUID]*string) error
}

type matchingDeliveryPublisher interface {
	PublishMatchingEvaluationForDelivery(context.Context, uuid.UUID, int, int64, int64, persistence.IncomingMatchEvaluation, map[uuid.UUID]*string) (bool, error)
}

type matchingConfigurationReader interface {
	GetMusicBrainzConfig(context.Context) (settings.MusicBrainzConfig, error)
}

// MatchingEvaluationQueryScope contains caller-selected exact cache identities.
// A file has one key per query family; the evaluator never invents, combines,
// or fans out provider searches.
type MatchingEvaluationQueryScope struct {
	GroupIDs           []uuid.UUID                      `json:"group_ids"`
	ReleaseKeysByFile  map[uuid.UUID][]string           `json:"release_keys_by_file"`
	SearchKeysByFile   map[uuid.UUID]MatchingSearchKeys `json:"search_keys_by_file"`
	AcoustIDKeysByFile map[uuid.UUID]string             `json:"acoustid_keys_by_file,omitempty"`
}

// MatchingEvaluationService composes persisted grouping/capture snapshots,
// saved MusicBrainz configuration, exact cached provider snapshots, pure
// evaluation, and CAS-protected result publication. Dependencies are narrow
// repository/service interfaces; this layer has no Bun or SQL access.
type MatchingEvaluationService struct {
	releaseReader catalogdb.ReleaseReader
	groups        matchingGroupingSnapshotReader
	captures      matchingCaptureReader
	provider      matchingProviderSnapshotReader
	results       matchingEvaluationStore
	config        matchingConfigurationReader
	acoustID      matchingAcoustIDSnapshotReader
}

func (evaluator *MatchingEvaluationService) WithReleaseReader(reader catalogdb.ReleaseReader) *MatchingEvaluationService {
	evaluator.releaseReader = reader
	return evaluator
}

type PreparedMatchingEvaluation struct {
	ExpectedRevisions map[uuid.UUID]*string
	Results           []MatchingGroupEvaluationResult
	evaluation        persistence.IncomingMatchEvaluation
}

func NewMatchingEvaluationService(groups *IncomingGroups, captures *persistence.IncomingGroupingRepository, provider *persistence.ProviderCacheRepository, results *persistence.IncomingMatchCandidateRepository, config *settings.Registry) *MatchingEvaluationService {
	return newMatchingEvaluationService(currentMatchingGroupingReader{groups: groups}, captures, provider, results, config)
}

func newMatchingEvaluationService(groups matchingGroupingSnapshotReader, captures matchingCaptureReader, provider matchingProviderSnapshotReader, results matchingEvaluationStore, config matchingConfigurationReader) *MatchingEvaluationService {
	evaluator := &MatchingEvaluationService{groups: groups, captures: captures, provider: provider, results: results, config: config}
	if reader, ok := provider.(matchingAcoustIDSnapshotReader); ok {
		evaluator.acoustID = reader
	}
	return evaluator
}

// EvaluateAndPersist reads only saved captures and provider cache state. If any
// group is unready, it returns deferred results without publishing any group.
func (evaluator *MatchingEvaluationService) EvaluateAndPersist(ctx context.Context, scope MatchingEvaluationQueryScope) ([]MatchingGroupEvaluationResult, error) {
	prepared, err := evaluator.Prepare(ctx, scope)
	if err != nil {
		return prepared.Results, err
	}
	if err := evaluator.results.ReplaceIfCurrent(ctx, prepared.evaluation, prepared.ExpectedRevisions); err != nil {
		return nil, err
	}
	return prepared.Results, nil
}

// Prepare evaluates exact persisted inputs and captures the prior evaluation
// revisions before reading any mutable evaluation inputs. It performs no writes.
func (evaluator *MatchingEvaluationService) Prepare(ctx context.Context, scope MatchingEvaluationQueryScope) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	if evaluator == nil || evaluator.groups == nil || evaluator.captures == nil || evaluator.provider == nil || evaluator.results == nil || evaluator.config == nil {
		return prepared, fmt.Errorf("matching evaluation dependencies are unavailable")
	}
	if len(scope.GroupIDs) == 0 {
		return prepared, fmt.Errorf("matching evaluation requires an explicit group scope")
	}
	expectedRevisions, err := captureMatchingEvaluationRevisions(ctx, scope.GroupIDs, evaluator.results)
	if err != nil {
		return prepared, err
	}
	prepared.ExpectedRevisions = expectedRevisions
	grouping, err := evaluator.groups.Snapshot(ctx)
	if err != nil {
		return prepared, err
	}
	requestedGroups, err := requestedMatchingGroups(grouping.Groups, scope.GroupIDs)
	if err != nil {
		return prepared, err
	}
	scope, err = exactMatchingEvaluationScope(scope, requestedGroups)
	if err != nil {
		return prepared, err
	}
	for _, group := range requestedGroups {
		if len(group.UnreadyMembers) != 0 {
			deferred := make([]MatchingGroupEvaluationResult, len(requestedGroups))
			for index, current := range requestedGroups {
				deferred[index] = MatchingGroupEvaluationResult{GroupID: current.ID, Decision: MatchingDecisionDeferred, Reason: "requested scope contains an unready group; no partial publication is allowed"}
			}
			prepared.Results = deferred
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	captures, err := evaluator.readMatchingWitnessCaptures(ctx, grouping, requestedGroups)
	if err != nil {
		return prepared, err
	}
	config, err := evaluator.config.GetMusicBrainzConfig(ctx)
	if err != nil {
		return prepared, err
	}
	if config.Identity == "" {
		return prepared, fmt.Errorf("matching evaluation requires saved MusicBrainz configuration identity")
	}
	memberIDs := make(map[uuid.UUID]bool)
	for _, group := range requestedGroups {
		for _, member := range group.Members {
			memberIDs[member] = true
		}
	}
	releaseSet, querySet := make(map[string]bool), make(map[string]bool)
	for member := range memberIDs {
		releases, ok := scope.ReleaseKeysByFile[member]
		if !ok || !canonicalMatchingReleaseKeys(releases) {
			return prepared, fmt.Errorf("matching evaluation requires sorted explicit release keys for every group member")
		}
		for _, key := range releases {
			releaseSet[key] = true
		}
		keys, ok := scope.SearchKeysByFile[member]
		if !ok || keys.Release == "" || keys.Recording == "" {
			return prepared, fmt.Errorf("matching evaluation requires exactly one release and recording search key per group member")
		}
		querySet[keys.Release], querySet[keys.Recording] = true, true
	}
	providerSnapshot, err := evaluator.provider.GetMusicBrainzMatchingSnapshot(ctx,
		musicBrainzEndpoint(config), config.Identity,
		sortedMatchingKeys(releaseSet), sortedMatchingKeys(querySet))
	if err != nil {
		return prepared, err
	}
	var acoustIDSnapshot persistence.AcoustIDCachedResponseSnapshot
	acoustIDScores := make(map[MatchingAcoustIDKey]float64)
	acoustIDInputs := make(map[uuid.UUID][]persistence.IncomingMatchAcoustIDSourceInputFence)
	acoustIDDiagnostics := make(map[uuid.UUID]string)
	if len(scope.AcoustIDKeysByFile) != 0 {
		if evaluator.acoustID == nil {
			return prepared, fmt.Errorf("matching evaluation AcoustID cache reader is unavailable")
		}
		keys := make(map[string]bool)
		for _, key := range scope.AcoustIDKeysByFile {
			keys[key] = true
		}
		acoustIDSnapshot, err = evaluator.acoustID.GetAcoustIDMatchingSnapshot(ctx, sortedMatchingKeys(keys))
		if err != nil {
			return prepared, err
		}
		for fileID, key := range scope.AcoustIDKeysByFile {
			memberCaptures := allCapturesForMember(captures, fileID)
			matched := false
			consistent := len(memberCaptures) != 0
			var first persistence.IncomingGroupingCapture
			for index, capture := range memberCaptures {
				requestKey, keyErr := persistence.AcoustIDRequestCacheKeyForCapture(capture)
				if keyErr != nil {
					return prepared, fmt.Errorf("matching evaluation AcoustID source input is incomplete: %w", keyErr)
				}
				if requestKey == key {
					matched = true
				}
				if index == 0 {
					first = capture
				} else if !persistence.SameAcoustIDFingerprintIdentity(first, capture) {
					consistent = false
				}
				acoustIDInputs[fileID] = append(acoustIDInputs[fileID], persistence.IncomingMatchAcoustIDSourceInputFence{Capture: capture, RequestCacheKey: requestKey})
			}
			if !matched {
				return prepared, fmt.Errorf("matching evaluation AcoustID cache key does not match any current selected fingerprint input")
			}
			if !consistent {
				acoustIDDiagnostics[fileID] = "shared source locations have conflicting selected fingerprint identities; AcoustID evidence was not applied"
			}
			response := acoustIDSnapshot.Responses[key]
			if response == nil || !consistent {
				continue
			}
			var cached acoustIDCachedResponse
			if err := json.Unmarshal(response.Payload, &cached); err != nil {
				return prepared, fmt.Errorf("decode cached AcoustID response: %w", err)
			}
			if !cached.Available {
				continue
			}
			for _, release := range providerSnapshot.Releases {
				for _, track := range release.Tracks {
					id := track.RecordingProviderKey
					if score := acoustid.MaxScoreForRecording(acoustid.LookupResult{Available: true, Matches: cached.Results}, id); score != nil {
						k := MatchingAcoustIDKey{FileID: fileID, RecordingID: id}
						if old, ok := acoustIDScores[k]; !ok || *score > old {
							acoustIDScores[k] = *score
						}
					}
				}
			}
		}
	}
	results, err := EvaluateMatchingSnapshot(ctx, MatchingEvaluationSnapshot{
		releaseReader: evaluator.releaseReader,
		Grouping:      grouping, Captures: captures, Provider: providerSnapshot,
		RequestedGroupIDs: scope.GroupIDs, ReleaseKeysByFile: scope.ReleaseKeysByFile, SearchKeysByFile: scope.SearchKeysByFile,
		acoustIDScores: acoustIDScores, acoustIDResponses: acoustIDSnapshot.Responses, acoustIDKeysByFile: scope.AcoustIDKeysByFile,
		acoustIDSourceInputs: acoustIDInputs, acoustIDDiagnostics: acoustIDDiagnostics,
	})
	if err != nil {
		return prepared, err
	}
	if len(results) == 0 {
		return prepared, fmt.Errorf("matching evaluation produced no groups")
	}
	for _, result := range results {
		if result.Decision == MatchingDecisionDeferred {
			prepared.Results = results
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	combined, err := combineMatchingGroupResults(results, providerSnapshot, sortedMatchingKeys(releaseSet), sortedMatchingKeys(querySet))
	if err != nil {
		return prepared, err
	}
	prepared.Results = results
	prepared.evaluation = combined
	return prepared, nil
}

// readMatchingWitnessCaptures binds live evaluation to the locations selected
// by grouping, before AcoustID or scoring can inspect a same-SHA copy.
func (evaluator *MatchingEvaluationService) readMatchingWitnessCaptures(ctx context.Context, grouping IncomingGroupingSnapshot, groups []IncomingGroup) ([]persistence.IncomingGroupingCapture, error) {
	captures, err := evaluator.captures.CurrentCaptures(ctx)
	if err != nil {
		return nil, err
	}
	byLocation := make(map[uuid.UUID]persistence.IncomingGroupingCapture, len(captures))
	for _, capture := range captures {
		byLocation[capture.LocationID] = capture
	}
	files := incomingFilesByVariant(grouping.Files)
	var selected []persistence.IncomingGroupingCapture
	for _, group := range groups {
		for _, member := range group.Members {
			file := files[member]
			if len(file.Locations) == 0 {
				return nil, fmt.Errorf("%w: member has no selected capture locations", ErrMatchingEvaluationDeferred)
			}
			for _, location := range file.Locations {
				capture, ok := byLocation[location.LocationID]
				technicalIdentity := location.TechnicalIdentity
				location.TechnicalIdentity = "" // Compare the physical witness separately.
				if !ok || location.LocationID == uuid.Nil || capture.VariantID != member || capture.RootStale ||
					incomingInventoryLocation(capture) != location {
					return nil, fmt.Errorf("%w: selected member location changed", ErrMatchingEvaluationDeferred)
				}
				if technicalIdentity != "" {
					observed, err := incomingTechnicalIdentity(capture)
					if err != nil {
						return nil, err
					}
					if observed != technicalIdentity {
						return nil, fmt.Errorf("%w: selected member analysis changed", ErrMatchingEvaluationDeferred)
					}
				}
				selected = append(selected, capture)
			}
		}
	}
	return selected, nil
}

// PublishForDelivery publishes only a prepared evaluation through the durable
// matching delivery fence. Evaluation and its parent completion share a tx.
func (evaluator *MatchingEvaluationService) PublishForDelivery(ctx context.Context, publisher matchingDeliveryPublisher, prepared PreparedMatchingEvaluation, operationID uuid.UUID, attempt int, riverJobID int64, executionEpoch int64) (bool, error) {
	if publisher == nil || len(prepared.ExpectedRevisions) == 0 || len(prepared.evaluation.Groups) == 0 {
		return false, fmt.Errorf("matching evaluation delivery is not prepared")
	}
	return publisher.PublishMatchingEvaluationForDelivery(ctx, operationID, attempt, riverJobID, executionEpoch, prepared.evaluation, prepared.ExpectedRevisions)
}

func exactMatchingEvaluationScope(scope MatchingEvaluationQueryScope, groups []IncomingGroup) (MatchingEvaluationQueryScope, error) {
	memberIDs := make(map[uuid.UUID]struct{})
	for _, group := range groups {
		for _, member := range group.Members {
			memberIDs[member] = struct{}{}
		}
		for _, member := range group.UnreadyMembers {
			memberIDs[member] = struct{}{}
		}
	}
	if len(scope.ReleaseKeysByFile) != len(memberIDs) || len(scope.SearchKeysByFile) != len(memberIDs) {
		return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation query scope must cover exactly the selected group members")
	}
	copyScope := MatchingEvaluationQueryScope{
		GroupIDs:           append([]uuid.UUID(nil), scope.GroupIDs...),
		ReleaseKeysByFile:  make(map[uuid.UUID][]string, len(memberIDs)),
		SearchKeysByFile:   make(map[uuid.UUID]MatchingSearchKeys, len(memberIDs)),
		AcoustIDKeysByFile: make(map[uuid.UUID]string),
	}
	for member := range memberIDs {
		releases, releaseOK := scope.ReleaseKeysByFile[member]
		keys, searchOK := scope.SearchKeysByFile[member]
		if !releaseOK || !searchOK {
			return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation requires explicit query identities for every selected file")
		}
		copyScope.ReleaseKeysByFile[member] = append([]string{}, releases...)
		copyScope.SearchKeysByFile[member] = keys
		if key, ok := scope.AcoustIDKeysByFile[member]; ok {
			if key == "" {
				return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation AcoustID cache key must be non-empty")
			}
			copyScope.AcoustIDKeysByFile[member] = key
		}
	}
	for member := range scope.AcoustIDKeysByFile {
		if _, ok := memberIDs[member]; !ok {
			return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation AcoustID scope contains an unselected member")
		}
	}
	return copyScope, nil
}

func captureMatchingEvaluationRevisions(ctx context.Context, groupIDs []uuid.UUID, store matchingEvaluationStore) (map[uuid.UUID]*string, error) {
	expected := make(map[uuid.UUID]*string, len(groupIDs))
	for _, groupID := range groupIDs {
		if groupID == uuid.Nil {
			return nil, fmt.Errorf("matching evaluation group scope has an invalid ID")
		}
		if _, duplicate := expected[groupID]; duplicate {
			return nil, fmt.Errorf("matching evaluation group scope has a duplicate ID")
		}
		header, _, err := store.Get(ctx, groupID)
		if err != nil {
			return nil, err
		}
		if header == nil {
			expected[groupID] = nil
			continue
		}
		revision := header.EvaluationRevision
		expected[groupID] = &revision
	}
	return expected, nil
}

func combineMatchingGroupResults(results []MatchingGroupEvaluationResult, provider persistence.ProviderMatchingSnapshot, releaseKeys, queryKeys []string) (persistence.IncomingMatchEvaluation, error) {
	if len(results) == 0 {
		return persistence.IncomingMatchEvaluation{}, fmt.Errorf("matching evaluation results are required")
	}
	combined := results[0].Result
	combined.Groups = nil
	combined.Provider.AcoustID = nil
	combined.Provider.AcoustIDSources = nil
	combined.Provider.ReleaseKeys = append([]string(nil), releaseKeys...)
	combined.Provider.CacheRevisions = make(map[string]*string, len(queryKeys))
	for _, key := range queryKeys {
		combined.Provider.CacheRevisions[key] = matchingCachedRevision(provider.Responses[key])
	}
	combined.Provider.CacheKey = queryKeys[0]
	combined.Provider.CacheRevision = copyString(combined.Provider.CacheRevisions[combined.Provider.CacheKey])
	acoustIDByFile := make(map[uuid.UUID]persistence.IncomingMatchAcoustIDFence)
	acoustIDSourcesByFile := make(map[uuid.UUID]persistence.IncomingMatchAcoustIDSourceFence)
	for _, result := range results {
		if len(result.Result.Groups) != 1 {
			return persistence.IncomingMatchEvaluation{}, fmt.Errorf("matching evaluation result must contain one group")
		}
		combined.Groups = append(combined.Groups, result.Result.Groups[0])
		for _, fence := range result.Result.Provider.AcoustID {
			if previous, exists := acoustIDByFile[fence.FileMemberID]; exists && !reflect.DeepEqual(previous, fence) {
				return persistence.IncomingMatchEvaluation{}, fmt.Errorf("matching evaluation groups disagree about AcoustID evidence for one file")
			}
			acoustIDByFile[fence.FileMemberID] = fence
		}
		for _, fence := range result.Result.Provider.AcoustIDSources {
			if previous, exists := acoustIDSourcesByFile[fence.FileMemberID]; exists && !reflect.DeepEqual(previous, fence) {
				return persistence.IncomingMatchEvaluation{}, fmt.Errorf("matching evaluation groups disagree about AcoustID source inputs for one file")
			}
			acoustIDSourcesByFile[fence.FileMemberID] = fence
		}
	}
	for _, fence := range acoustIDByFile {
		combined.Provider.AcoustID = append(combined.Provider.AcoustID, fence)
	}
	for _, fence := range acoustIDSourcesByFile {
		combined.Provider.AcoustIDSources = append(combined.Provider.AcoustIDSources, fence)
	}
	sort.Slice(combined.Provider.AcoustID, func(i, j int) bool {
		return combined.Provider.AcoustID[i].FileMemberID.String() < combined.Provider.AcoustID[j].FileMemberID.String()
	})
	sort.Slice(combined.Provider.AcoustIDSources, func(i, j int) bool {
		return combined.Provider.AcoustIDSources[i].FileMemberID.String() < combined.Provider.AcoustIDSources[j].FileMemberID.String()
	})
	return combined, nil
}

// MatchingEvaluationSnapshot is a complete, read-only calculation input. Search
// keys and release keys are explicit per-file cache identities; a full provider
// union snapshot is retained for its projection fence and filtered only here.
type MatchingEvaluationSnapshot struct {
	releaseReader          catalogdb.ReleaseReader
	Grouping               IncomingGroupingSnapshot
	Captures               []persistence.IncomingGroupingCapture
	Provider               persistence.ProviderMatchingSnapshot
	RequestedGroupIDs      []uuid.UUID
	TargetFenceVersion     int
	ReleaseKeysByFile      map[uuid.UUID][]string
	SearchKeysByFile       map[uuid.UUID]MatchingSearchKeys
	allowMissingSearchKeys bool
	layoutThreshold        *float64
	acoustIDScores         map[MatchingAcoustIDKey]float64
	acoustIDResponses      map[string]*persistence.ProviderCachedResponse
	acoustIDKeysByFile     map[uuid.UUID]string
	acoustIDSourceInputs   map[uuid.UUID][]persistence.IncomingMatchAcoustIDSourceInputFence
	acoustIDDiagnostics    map[uuid.UUID]string
}

type MatchingGroupDecision string

const (
	MatchingDecisionReview   MatchingGroupDecision = "review"
	MatchingDecisionSelected MatchingGroupDecision = "selected"
	MatchingDecisionDeferred MatchingGroupDecision = "deferred"
)

type MatchingGroupEvaluationResult struct {
	GroupID  uuid.UUID
	Decision MatchingGroupDecision
	Reason   string
	Result   persistence.IncomingMatchEvaluation
}

// MatchingGroupEvaluationInput is the complete immutable input to the shared
// matching decision kernel. Files and release layouts are supplied explicitly;
// the kernel has no access to repositories, provider clients, settings, or disk.
type MatchingGroupEvaluationInput struct {
	Members                 []persistence.IncomingMatchMemberFence
	Inputs                  []MatchingInput
	Files                   []IncomingFile
	ReleaseLayouts          []catalogdb.MatchingRelease
	ConflictingFingerprints map[uuid.UUID]bool
}

// MatchingGroupEvaluationDecisionResult contains only calculated decision data,
// not persistence DTOs or publication evidence.
type MatchingGroupEvaluationDecisionResult struct {
	ReleaseSelection       ReleaseSelectionResult
	SelectedReleaseID      string
	Decision               MatchingGroupDecision
	Reason                 string
	Outcome                MatchingEvaluationDecisionOutcome
	AllMembersReleaseReady bool
	Assignment             MatchingAssignmentResult
	AssignmentCandidates   []MatchingAssignmentCandidate
	PositionsByFileRelease map[matchingGroupEdgeKey][]persistence.IncomingMatchPosition
}

type matchingGroupEdgeKey struct {
	file    uuid.UUID
	release string
}

// EvaluateMatchingGroupFromInputs calculates release selection and assignment
// exclusively from frozen, typed inputs. Coordinates remain zero-based here;
// persistence serialization performs the existing one-based conversion once.
func EvaluateMatchingGroupFromInputs(ctx context.Context, input MatchingGroupEvaluationInput) (MatchingGroupEvaluationDecisionResult, error) {
	type edge struct{ input MatchingInput }
	if len(input.Members) == 0 {
		return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation group has no members")
	}
	members := make(map[uuid.UUID]bool, len(input.Members))
	for _, member := range input.Members {
		if member.FileMemberID == uuid.Nil || members[member.FileMemberID] {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation group member identity is invalid or duplicated")
		}
		members[member.FileMemberID] = true
	}
	files := make(map[uuid.UUID]IncomingFile, len(input.Files))
	for _, file := range input.Files {
		if file.VariantID == uuid.Nil || files[file.VariantID].VariantID != uuid.Nil {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation file identity is invalid or duplicated")
		}
		if !members[file.VariantID] {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation files contain a foreign group member")
		}
		files[file.VariantID] = file
	}
	for memberID := range members {
		if _, exists := files[memberID]; !exists {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation member is absent from frozen files")
		}
	}
	releases := make(map[string]map[[2]int]uuid.UUID, len(input.ReleaseLayouts))
	trackIDs := make(map[uuid.UUID]string)
	for _, release := range input.ReleaseLayouts {
		if release.ProviderKey == "" || releases[release.ProviderKey] != nil {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation release layout identity is invalid or duplicated")
		}
		positions := make(map[[2]int]uuid.UUID, len(release.Tracks))
		for _, track := range release.Tracks {
			coordinate := [2]int{track.Medium, track.Position}
			if track.ID == uuid.Nil || track.Medium < 0 || track.Position < 0 || positions[coordinate] != uuid.Nil {
				return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation release layout position is invalid or duplicated")
			}
			if previous, duplicate := trackIDs[track.ID]; duplicate {
				return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation track identity is duplicated in releases %q and %q", previous, release.ProviderKey)
			}
			trackIDs[track.ID] = release.ProviderKey
			positions[coordinate] = track.ID
		}
		releases[release.ProviderKey] = positions
	}
	byFileRelease := make(map[matchingGroupEdgeKey][]edge)
	releaseBest := make(map[matchingGroupEdgeKey]float64)
	seenEdges := make(map[string]bool)
	for _, candidate := range input.Inputs {
		if !members[candidate.FileID] {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge references a foreign file member")
		}
		positions, exists := releases[candidate.ReleaseID]
		if !exists {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge references unknown release %q", candidate.ReleaseID)
		}
		if positions[[2]int{candidate.Medium, candidate.Track}] == uuid.Nil {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge references unknown release position")
		}
		if candidate.Medium < 0 || candidate.Track < 0 {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge has a negative release position")
		}
		if candidate.ReleaseScore.Profile != matching.ReleaseMatchingProfile || candidate.AssignmentScore.Profile != matching.RecordingReleaseMatchingProfile {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge has an invalid scoring profile")
		}
		if !validMatchingConfidence(candidate.ReleaseScore.Confidence) || !validMatchingConfidence(candidate.AssignmentScore.Confidence) {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge has an invalid confidence")
		}
		if candidate.ReleaseScore.PolicyVersion != "" && candidate.ReleaseScore.PolicyVersion != matching.MatchingPolicyVersion ||
			candidate.AssignmentScore.PolicyVersion != "" && candidate.AssignmentScore.PolicyVersion != matching.MatchingPolicyVersion {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation edge has an invalid scoring policy version")
		}
		edgeIdentity := fmt.Sprintf("%s/%s/%d/%d", candidate.FileID, candidate.ReleaseID, candidate.Medium, candidate.Track)
		if seenEdges[edgeIdentity] {
			return MatchingGroupEvaluationDecisionResult{}, fmt.Errorf("matching evaluation contains a duplicate file-release-position edge")
		}
		seenEdges[edgeIdentity] = true
		key := matchingGroupEdgeKey{candidate.FileID, candidate.ReleaseID}
		byFileRelease[key] = append(byFileRelease[key], edge{candidate})
		if score, exists := releaseBest[key]; !exists || candidate.ReleaseScore.Confidence > score {
			releaseBest[key] = candidate.ReleaseScore.Confidence
		}
	}
	releaseFiles := make([]ReleaseSelectionFile, 0, len(input.Members))
	for _, member := range input.Members {
		file := ReleaseSelectionFile{ID: member.FileMemberID.String()}
		for key, score := range releaseBest {
			if key.file == member.FileMemberID {
				file.Candidates = append(file.Candidates, ReleaseSelectionCandidate{ReleaseID: key.release, Score: matching.MatchingScore{Profile: matching.ReleaseMatchingProfile, Confidence: score}})
			}
		}
		releaseFiles = append(releaseFiles, file)
	}
	selection, err := SelectReleaseGroup(releaseFiles)
	if err != nil {
		return MatchingGroupEvaluationDecisionResult{}, err
	}
	result := MatchingGroupEvaluationDecisionResult{
		ReleaseSelection: selection, SelectedReleaseID: selection.SelectedReleaseID,
		Decision: MatchingDecisionReview, Reason: "release selection is ambiguous or below threshold",
		Outcome:                MatchingDecisionOutcomeInfeasible,
		AllMembersReleaseReady: selection.Reason == ReleaseSelectionSelected,
		PositionsByFileRelease: make(map[matchingGroupEdgeKey][]persistence.IncomingMatchPosition),
		AssignmentCandidates:   make([]MatchingAssignmentCandidate, 0),
	}
	switch selection.Reason {
	case ReleaseSelectionReview:
		result.Outcome = MatchingDecisionOutcomeTie
	case ReleaseSelectionSelected:
		result.Outcome = MatchingDecisionOutcomeUnique
		result.Decision, result.Reason = MatchingDecisionSelected, "unique release selection and assignment"
	}
	for _, member := range input.Members {
		if input.ConflictingFingerprints[member.FileMemberID] {
			result.AllMembersReleaseReady = false
			result.Decision, result.Reason = MatchingDecisionReview, "shared source locations have conflicting selected fingerprint identities; group requires review"
			result.Outcome = MatchingDecisionOutcomeReview
		}
	}
	for key, edges := range byFileRelease {
		for _, item := range edges {
			result.PositionsByFileRelease[key] = append(result.PositionsByFileRelease[key], persistence.IncomingMatchPosition{
				TrackID: matchingGroupTrackID(input.ReleaseLayouts, item.input.ReleaseID, item.input.Medium, item.input.Track),
				Medium:  item.input.Medium, Position: item.input.Track,
			})
			if !result.AllMembersReleaseReady || key.release != result.SelectedReleaseID || item.input.AssignmentScore.Confidence < minimumReleaseCandidateConfidence {
				continue
			}
			file := files[key.file]
			locations := make([]MatchingAssignmentLocation, 0, len(file.Locations))
			for _, location := range file.Locations {
				locations = append(locations, MatchingAssignmentLocation{RootID: location.RootID.String(), RelativeParent: path.Dir(location.RelativePath)})
			}
			candidateID := fmt.Sprintf("%s/%d/%d", key.release, item.input.Medium, item.input.Track)
			result.AssignmentCandidates = append(result.AssignmentCandidates, MatchingAssignmentCandidate{
				FileVariantID: key.file.String(), CandidateID: candidateID, PositionID: candidateID,
				RecordingMBID: item.input.RecordingID, Score: item.input.AssignmentScore, Locations: locations,
			})
		}
	}
	// byFileRelease is a map, so its iteration order is nondeterministic.
	// Canonicalize the locally constructed candidate slice before eligibility
	// checks and the solver consume it; the solver's exact optimum and the
	// frozen scoring/layout inputs are unaffected by this ordering.
	sort.Slice(result.AssignmentCandidates, func(i, j int) bool {
		if result.AssignmentCandidates[i].FileVariantID != result.AssignmentCandidates[j].FileVariantID {
			return result.AssignmentCandidates[i].FileVariantID < result.AssignmentCandidates[j].FileVariantID
		}
		return result.AssignmentCandidates[i].CandidateID < result.AssignmentCandidates[j].CandidateID
	})
	if result.AllMembersReleaseReady {
		eligible := make(map[uuid.UUID]bool)
		for _, candidate := range result.AssignmentCandidates {
			eligible[uuid.MustParse(candidate.FileVariantID)] = true
		}
		for _, member := range input.Members {
			if !eligible[member.FileMemberID] {
				result.AllMembersReleaseReady = false
				break
			}
		}
		if !result.AllMembersReleaseReady {
			result.Decision, result.Reason = MatchingDecisionReview, "selected release has a member without an eligible assignment edge"
			result.Outcome = MatchingDecisionOutcomeInfeasible
		}
	}
	if result.AllMembersReleaseReady {
		result.Assignment, err = SelectMatchingAssignments(ctx, result.AssignmentCandidates)
		if err != nil {
			return MatchingGroupEvaluationDecisionResult{}, err
		}
		if !result.Assignment.Feasible {
			result.Decision, result.Reason = MatchingDecisionReview, "selected release assignments are infeasible"
			result.Outcome = MatchingDecisionOutcomeInfeasible
		} else if !result.Assignment.Unique {
			result.Decision, result.Reason = MatchingDecisionReview, "selected release assignment is not uniquely optimal"
			result.Outcome = MatchingDecisionOutcomeTie
		}
	}
	if result.Decision == MatchingDecisionReview && result.Outcome == MatchingDecisionOutcomeUnique {
		result.Outcome = MatchingDecisionOutcomeReview
	}
	return result, nil
}

func validMatchingConfidence(confidence float64) bool {
	return !math.IsNaN(confidence) && !math.IsInf(confidence, 0) && confidence >= 0 && confidence <= 1
}

func matchingGroupTrackID(releases []catalogdb.MatchingRelease, releaseKey string, medium, position int) uuid.UUID {
	for _, release := range releases {
		if release.ProviderKey == releaseKey {
			for _, track := range release.Tracks {
				if track.Medium == medium && track.Position == position {
					return track.ID
				}
			}
		}
	}
	return uuid.Nil
}

// EvaluateMatchingSnapshot is pure: it consumes saved captures and a cached
// provider projection only. It never performs I/O, persists confidence as
// confirmation, or schedules follow-up work.
func EvaluateMatchingSnapshot(ctx context.Context, snapshot MatchingEvaluationSnapshot) ([]MatchingGroupEvaluationResult, error) {
	if snapshot.Grouping.Epoch < 0 || len(snapshot.Grouping.Groups) == 0 {
		return nil, fmt.Errorf("matching evaluation requires a current grouping snapshot")
	}
	var err error
	groupsForRevision := snapshot.Grouping.Groups
	if snapshot.TargetFenceVersion == 2 {
		groupsForRevision, err = requestedMatchingGroups(snapshot.Grouping.Groups, snapshot.RequestedGroupIDs)
		if err != nil {
			return nil, err
		}
	}
	groupsRevision, err := IncomingGroupsRevision(groupsForRevision)
	if err != nil {
		return nil, err
	}
	groups, err := requestedMatchingGroups(snapshot.Grouping.Groups, snapshot.RequestedGroupIDs)
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		if len(group.UnreadyMembers) != 0 {
			results := make([]MatchingGroupEvaluationResult, len(groups))
			for index, current := range groups {
				results[index] = MatchingGroupEvaluationResult{GroupID: current.ID, Decision: MatchingDecisionDeferred, Reason: "snapshot contains an unready group; no partial publication is allowed"}
			}
			return results, nil
		}
	}
	files := make(map[uuid.UUID]IncomingFile, len(snapshot.Grouping.Files))
	for _, file := range snapshot.Grouping.Files {
		files[file.VariantID] = file
	}
	capturesByFile := make(map[uuid.UUID][]persistence.IncomingGroupingCapture)
	for _, capture := range snapshot.Captures {
		capturesByFile[capture.VariantID] = append(capturesByFile[capture.VariantID], capture)
	}
	results := make([]MatchingGroupEvaluationResult, 0, len(groups))
	for _, group := range groups {
		result := MatchingGroupEvaluationResult{GroupID: group.ID}
		if len(group.UnreadyMembers) != 0 {
			result.Decision, result.Reason = MatchingDecisionDeferred, "group contains unready members"
			results = append(results, result)
			continue
		}
		groupResult, decision, reason, err := evaluateMatchingGroup(ctx, snapshot, groupsRevision, group, files, capturesByFile)
		if err != nil {
			return nil, err
		}
		result.Result, result.Decision, result.Reason = groupResult, decision, reason
		results = append(results, result)
	}
	for _, result := range results {
		if result.Decision == MatchingDecisionDeferred {
			for index := range results {
				results[index].Result = persistence.IncomingMatchEvaluation{}
				results[index].Decision = MatchingDecisionDeferred
				results[index].Reason = "snapshot contains an unready group; no partial publication is allowed"
			}
			break
		}
	}
	return results, nil
}

func requestedMatchingGroups(groups []IncomingGroup, ids []uuid.UUID) ([]IncomingGroup, error) {
	if len(ids) == 0 {
		return groups, nil
	}
	wanted := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if id == uuid.Nil || wanted[id] {
			return nil, fmt.Errorf("matching evaluation group scope has an invalid or duplicate ID")
		}
		wanted[id] = true
	}
	selected := make([]IncomingGroup, 0, len(ids))
	for _, group := range groups {
		if wanted[group.ID] {
			selected = append(selected, group)
			delete(wanted, group.ID)
		}
	}
	if len(wanted) != 0 {
		return nil, fmt.Errorf("matching evaluation group scope is stale")
	}
	return selected, nil
}

func evaluateMatchingGroup(
	ctx context.Context,
	snapshot MatchingEvaluationSnapshot,
	groupsRevision string,
	group IncomingGroup,
	files map[uuid.UUID]IncomingFile,
	capturesByFile map[uuid.UUID][]persistence.IncomingGroupingCapture,
) (persistence.IncomingMatchEvaluation, MatchingGroupDecision, string, error) {
	if group.ID == uuid.Nil || group.Revision == "" || len(group.Members) == 0 {
		return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("matching evaluation group identity or members are invalid")
	}
	memberSet := make(map[uuid.UUID]bool, len(group.Members))
	allCaptures := make([]persistence.IncomingGroupingCapture, 0)
	searchKeys := make(map[uuid.UUID]MatchingSearchKeys, len(group.Members))
	providerReleaseKeys := make(map[string]bool)
	cacheRevisions := make(map[string]*string)
	memberFences := make([]persistence.IncomingMatchMemberFence, 0, len(group.Members))
	for _, memberID := range group.Members {
		if memberSet[memberID] {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("matching evaluation group has duplicate members")
		}
		memberSet[memberID] = true
		file, ok := files[memberID]
		if !ok {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("matching evaluation member is absent from grouping snapshot")
		}
		captures := capturesByFile[memberID]
		if len(captures) == 0 {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("matching evaluation member has no saved capture")
		}
		for _, capture := range captures {
			if !capture.Ready || capture.WorkID == uuid.Nil || capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID != file.CaptureAnalysisID {
				return persistence.IncomingMatchEvaluation{}, MatchingDecisionDeferred, "member capture is not ready/current", nil
			}
		}
		keys, ok := snapshot.SearchKeysByFile[memberID]
		if !ok || !snapshot.allowMissingSearchKeys && (keys.Release == "" || keys.Recording == "") {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("matching evaluation requires exactly one release and recording search key per member")
		}
		searchKeys[memberID] = keys
		if keys.Release != "" {
			if _, ok := snapshot.Provider.Responses[keys.Release]; !ok {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("provider snapshot omitted the exact release search key")
			}
			cacheRevisions[keys.Release] = matchingCachedRevision(snapshot.Provider.Responses[keys.Release])
		}
		if keys.Recording != "" {
			if _, ok := snapshot.Provider.Responses[keys.Recording]; !ok {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("provider snapshot omitted the exact recording search key")
			}
			cacheRevisions[keys.Recording] = matchingCachedRevision(snapshot.Provider.Responses[keys.Recording])
		}
		keysForFile, ok := snapshot.ReleaseKeysByFile[memberID]
		if !ok || !canonicalMatchingReleaseKeys(keysForFile) {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("matching evaluation requires sorted, unique explicit release keys for every member")
		}
		for _, key := range keysForFile {
			providerReleaseKeys[key] = true
		}
		first := captures[0]
		fingerprintConflict := false
		for _, capture := range captures[1:] {
			if !equalOptionalUUID(capture.CaptureAnalysisID, first.CaptureAnalysisID) ||
				!equalOptionalUUID(capture.MetadataWinner, first.MetadataWinner) || !equalOptionalUUID(capture.ProbeWinner, first.ProbeWinner) ||
				!bytes.Equal(capture.ProbeResult, first.ProbeResult) {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("incoming member has conflicting saved matching captures")
			}
			if !persistence.SameAcoustIDFingerprintIdentity(first, capture) {
				fingerprintConflict = true
			}
		}
		if fingerprintConflict {
			if _, requested := snapshot.acoustIDKeysByFile[memberID]; !requested {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("incoming member has conflicting saved matching captures")
			}
			snapshot.acoustIDDiagnostics[memberID] = "shared source locations have conflicting selected fingerprint identities; group requires review"
		}
		memberFences = append(memberFences, persistence.IncomingMatchMemberFence{FileMemberID: memberID, WorkID: first.WorkID, SourceSHA256: append([]byte(nil), first.SourceSHA256...)})
		allCaptures = append(allCaptures, captures...)
	}

	providerKeys := sortedMatchingKeys(providerReleaseKeys)
	filtered := snapshot.Provider
	filtered.Releases = nil
	allowed := make(map[string]bool, len(providerKeys))
	for _, key := range providerKeys {
		allowed[key] = true
	}
	for _, release := range snapshot.Provider.Releases {
		if allowed[release.ProviderKey] {
			filtered.Releases = append(filtered.Releases, release)
		}
	}
	inputs := make([]MatchingInput, 0)
	if snapshot.layoutThreshold != nil {
		score := func() ([]MatchingInput, error) {
			var err error
			inputs, err = buildMatchingInputs(allCaptures, filtered, matchingScoringOptions{
				releaseReader: snapshot.releaseReader, searchKeys: searchKeys, acoustIDScores: snapshot.acoustIDScores, layoutPolicy: true,
			})
			return inputs, err
		}
		var stage MatchingLayoutStage
		var err error
		if snapshot.TargetFenceVersion == 2 {
			// Only the modern accepted-artist target carries the full capture
			// needed to authorize a leftover subset. Legacy and fallback flows
			// keep the unchanged all-members layout selector.
			stage, err = calculateIncomingMatchingLayoutStage(
				ctx, allCaptures, providerKeys, filtered.Releases, *snapshot.layoutThreshold, score,
			)
		} else {
			stage, err = calculateMatchingLayoutStage(
				ctx, allCaptures, providerKeys, filtered.Releases, *snapshot.layoutThreshold, score,
			)
		}
		if err != nil {
			return persistence.IncomingMatchEvaluation{}, "", "", err
		}
		return renderMatchingGroupResult(ctx, snapshot, groupsRevision, group, memberFences, inputs, providerKeys, cacheRevisions, &stage)
	}
	for _, memberID := range group.Members {
		memberKeys := make(map[string]bool)
		for _, key := range snapshot.ReleaseKeysByFile[memberID] {
			memberKeys[key] = true
		}
		perFileSnapshot := filtered
		perFileSnapshot.Releases = nil
		for _, release := range filtered.Releases {
			if memberKeys[release.ProviderKey] {
				perFileSnapshot.Releases = append(perFileSnapshot.Releases, release)
			}
		}
		perFileInputs, err := buildMatchingInputs(allCapturesForMember(allCaptures, memberID), perFileSnapshot, matchingScoringOptions{
			releaseReader: snapshot.releaseReader, searchKeys: map[uuid.UUID]MatchingSearchKeys{memberID: searchKeys[memberID]}, acoustIDScores: snapshot.acoustIDScores,
		})
		if err != nil {
			return persistence.IncomingMatchEvaluation{}, "", "", err
		}
		inputs = append(inputs, perFileInputs...)
	}
	return makeMatchingGroupResult(ctx, snapshot, groupsRevision, group, memberFences, inputs, providerKeys, cacheRevisions)
}

func makeMatchingGroupResult(
	ctx context.Context,
	snapshot MatchingEvaluationSnapshot,
	groupsRevision string,
	group IncomingGroup,
	members []persistence.IncomingMatchMemberFence,
	inputs []MatchingInput,
	releaseKeys []string,
	cacheRevisions map[string]*string,
) (persistence.IncomingMatchEvaluation, MatchingGroupDecision, string, error) {
	return renderMatchingGroupResult(ctx, snapshot, groupsRevision, group, members, inputs, releaseKeys, cacheRevisions, nil)
}

func renderMatchingGroupResult(
	ctx context.Context,
	snapshot MatchingEvaluationSnapshot,
	groupsRevision string,
	group IncomingGroup,
	members []persistence.IncomingMatchMemberFence,
	inputs []MatchingInput,
	releaseKeys []string,
	cacheRevisions map[string]*string,
	layout *MatchingLayoutStage,
) (persistence.IncomingMatchEvaluation, MatchingGroupDecision, string, error) {
	conflicts := make(map[uuid.UUID]bool)
	groupFiles := make([]IncomingFile, 0, len(members))
	for _, member := range members {
		conflicts[member.FileMemberID] = snapshot.acoustIDDiagnostics[member.FileMemberID] != ""
		file := findIncomingFile(snapshot.Grouping.Files, member.FileMemberID)
		if file.VariantID == uuid.Nil {
			// Preserve the legacy renderer's empty tags/locations when an older
			// caller supplied an incomplete grouping snapshot.
			file.VariantID = member.FileMemberID
		}
		groupFiles = append(groupFiles, file)
	}
	var core MatchingGroupEvaluationDecisionResult
	if layout == nil {
		var err error
		core, err = EvaluateMatchingGroupFromInputs(ctx, MatchingGroupEvaluationInput{
			Members: members, Inputs: inputs, Files: groupFiles,
			ReleaseLayouts: snapshot.Provider.Releases, ConflictingFingerprints: conflicts,
		})
		if err != nil {
			return persistence.IncomingMatchEvaluation{}, "", "", err
		}
	} else {
		core = matchingLayoutReviewCore(snapshot.Provider.Releases, inputs, *layout)
	}
	type edgeKey = matchingGroupEdgeKey
	byFileRelease := make(map[edgeKey][]struct{ input MatchingInput })
	for _, input := range inputs {
		key := edgeKey{input.FileID, input.ReleaseID}
		byFileRelease[key] = append(byFileRelease[key], struct{ input MatchingInput }{input})
	}
	releaseBest := make(map[edgeKey]float64)
	for _, candidate := range inputs {
		key := edgeKey{candidate.FileID, candidate.ReleaseID}
		if score, exists := releaseBest[key]; !exists || candidate.ReleaseScore.Confidence > score {
			releaseBest[key] = candidate.ReleaseScore.Confidence
		}
	}
	releaseSelection, selectedRelease := core.ReleaseSelection, core.SelectedReleaseID
	decision, reason, decisionOutcome := core.Decision, core.Reason, core.Outcome
	assignment := core.Assignment
	assignmentCandidates, positionsByEdge := core.AssignmentCandidates, core.PositionsByFileRelease
	var selectedReleaseIdentity *MatchingDecisionSelectedRelease
	if selectedRelease != "" {
		for _, release := range snapshot.Provider.Releases {
			if release.ProviderKey == selectedRelease {
				selectedReleaseIdentity = &MatchingDecisionSelectedRelease{ProviderReleaseID: release.ID, ProviderReleaseKey: release.ProviderKey}
				break
			}
		}
		if selectedReleaseIdentity == nil || selectedReleaseIdentity.ProviderReleaseID == uuid.Nil {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("selected provider release %q is absent from the provider snapshot", selectedRelease)
		}
	}
	decisionAssignments := make([]MatchingDecisionAssignment, 0)
	splitLeftovers := false
	if layout != nil && decisionOutcome == MatchingDecisionOutcomeUnique {
		decisionAssignments = matchingLayoutReviewAssignments(snapshot.Provider.Releases, *layout)
		if layout.SplitLeftovers {
			// The incoming full-edition pass proved exact track coverage by
			// selection. Keep the historical all-member fence for every other
			// result and re-prove the subset before persisting it.
			if len(decisionAssignments) >= len(members) {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("leftover layout split must assign a proper subset of the group")
			}
			if err := matchingLayoutAssignmentsCoverSelectedTracklist(snapshot.Provider.Releases, *layout, decisionAssignments); err != nil {
				return persistence.IncomingMatchEvaluation{}, "", "", err
			}
			splitLeftovers = true
		} else if len(decisionAssignments) != len(members) {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("layout assignment does not cover every group member")
		}
	} else if decisionOutcome == MatchingDecisionOutcomeUnique && assignment.Unique {
		if len(assignment.Choices) != len(members) {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("unique assignment does not cover every group member")
		}
		selectedByFile := make([]string, 0, len(assignment.Choices))
		for fileID := range assignment.Choices {
			selectedByFile = append(selectedByFile, fileID)
		}
		sort.Strings(selectedByFile)
		for _, fileID := range selectedByFile {
			candidateID := assignment.Choices[fileID]
			var selectedEdge *MatchingAssignmentCandidate
			for i := range assignmentCandidates {
				candidate := &assignmentCandidates[i]
				if candidate.FileVariantID == fileID && candidate.CandidateID == candidateID {
					selectedEdge = candidate
					break
				}
			}
			if selectedEdge == nil {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("selected assignment %q for file %q is absent from solver candidates", candidateID, fileID)
			}
			fileUUID, err := uuid.Parse(fileID)
			if err != nil {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("parse selected assignment file member: %w", err)
			}
			var trackID uuid.UUID
			for _, edge := range byFileRelease[edgeKey{fileUUID, selectedRelease}] {
				if fmt.Sprintf("%s/%d/%d", selectedRelease, edge.input.Medium, edge.input.Track) == selectedEdge.PositionID {
					trackID = matchingTrackID(snapshot.Provider, selectedRelease, edge.input.Medium, edge.input.Track)
					if trackID != uuid.Nil {
						// Matching inputs and solver positions are zero-based layout
						// indices; persisted decisions use one-based layout coordinates.
						decisionAssignments = append(decisionAssignments, MatchingDecisionAssignment{FileMemberID: fileUUID, ProviderTrackID: trackID, Medium: edge.input.Medium + 1, Position: edge.input.Track + 1})
					}
					break
				}
			}
			if trackID == uuid.Nil {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("selected provider track for file %q is absent from the provider snapshot", fileID)
			}
		}
		assignedMembers := make(map[uuid.UUID]struct{}, len(decisionAssignments))
		for _, selected := range decisionAssignments {
			assignedMembers[selected.FileMemberID] = struct{}{}
		}
		for _, member := range members {
			if _, exists := assignedMembers[member.FileMemberID]; !exists {
				return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("unique assignment omits group member %s", member.FileMemberID)
			}
		}
	}
	evaluationDecision := MatchingEvaluationDecision{
		Version: matchingDecisionVersion, GroupID: group.ID, PolicyVersion: matching.MatchingPolicyVersion,
		Outcome: decisionOutcome, SelectedRelease: selectedReleaseIdentity, Assignments: decisionAssignments,
		SplitLeftovers: splitLeftovers,
	}

	groupEval := persistence.IncomingMatchGroupEvaluation{GroupID: group.ID, GroupRevision: group.Revision, Members: members}
	fileEvidence := make([]map[string]any, 0, len(members))
	for _, member := range members {
		file := findIncomingFile(snapshot.Grouping.Files, member.FileMemberID)
		fields := matchingSourceFields(file.Tags)
		keys := snapshot.SearchKeysByFile[member.FileMemberID]
		fileEvidence = append(fileEvidence, map[string]any{
			"file_member_id":          member.FileMemberID,
			"release_query_key":       keys.Release,
			"recording_query_key":     keys.Recording,
			"raw_tags":                matchingRawTags(file),
			"mbid_diagnostics":        matchingMBIDDiagnostics(member.FileMemberID, fields),
			"acoustid_cache_evidence": matchingAcoustIDEvidence(snapshot, member.FileMemberID),
		})
	}
	evidence := map[string]any{
		"schema_version": 1, "group_decision": decision, "decision_reason": reason,
		"selected_release_key": selectedRelease, "files": fileEvidence,
		"evaluation_decision": evaluationDecision,
		"review_proposal":     makeMatchingReviewProposal(snapshot, group, members, releaseKeys, selectedRelease),
	}
	if layout != nil {
		threshold, err := persistence.CanonicalMatchingLayoutThreshold(layout.PairThreshold)
		if err != nil {
			return persistence.IncomingMatchEvaluation{}, "", "", err
		}
		evidence["layout_pair_threshold"] = threshold
	}
	groupEvidence, err := json.Marshal(evidence)
	if err != nil {
		return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("encode group matching evidence: %w", err)
	}
	groupEval.Evidence = groupEvidence
	for key, edges := range byFileRelease {
		best := releaseBest[key]
		evidenceEdges := make([]map[string]any, 0, len(edges))
		positions := positionsByEdge[key]
		for _, item := range edges {
			evidenceEdges = append(evidenceEdges, map[string]any{
				"schema_version": 1,
				"medium":         item.input.Medium, "position": item.input.Track,
				"release_profile": item.input.ReleaseScore, "release_profile_input": item.input.ReleaseScoreInput,
				"assignment_profile": item.input.AssignmentScore, "assignment_profile_input": item.input.AssignmentInput,
				"release_query_key":       snapshot.SearchKeysByFile[key.file].Release,
				"recording_query_key":     snapshot.SearchKeysByFile[key.file].Recording,
				"raw_tags":                matchingRawTags(findIncomingFile(snapshot.Grouping.Files, key.file)),
				"mbid_diagnostics":        item.input.Diagnostics,
				"acoustid_cache_evidence": matchingAcoustIDEvidence(snapshot, key.file),
			})
		}
		decisionEvidence := map[string]any{
			"schema_version": 1,
			"group_decision": decision, "selected_release_key": selectedRelease,
			"release_selection": releaseSelection, "edge_evidence": evidenceEdges,
		}
		evidence, err := json.Marshal(decisionEvidence)
		if err != nil {
			return persistence.IncomingMatchEvaluation{}, "", "", fmt.Errorf("encode matching evidence: %w", err)
		}
		var releaseID uuid.UUID
		for _, release := range snapshot.Provider.Releases {
			if release.ProviderKey == key.release {
				releaseID = release.ID
				break
			}
		}
		if releaseID == uuid.Nil {
			continue
		}
		groupEval.Candidates = append(groupEval.Candidates, persistence.IncomingMatchCandidate{FileMemberID: key.file, ProviderID: snapshot.Provider.Source.ProviderID, ProviderSourceID: snapshot.Provider.Source.ID, ReleaseID: releaseID, Score: best, Evidence: evidence, Positions: positions})
	}
	sort.Slice(groupEval.Candidates, func(i, j int) bool {
		if groupEval.Candidates[i].FileMemberID != groupEval.Candidates[j].FileMemberID {
			return groupEval.Candidates[i].FileMemberID.String() < groupEval.Candidates[j].FileMemberID.String()
		}
		return groupEval.Candidates[i].ReleaseID.String() < groupEval.Candidates[j].ReleaseID.String()
	})
	keys := make([]string, 0, len(cacheRevisions))
	for key := range cacheRevisions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	cacheKey := ""
	var cacheRevision *string
	if len(keys) > 0 {
		cacheKey = keys[0]
		cacheRevision = copyString(cacheRevisions[cacheKey])
	}
	acoustIDFences := make([]persistence.IncomingMatchAcoustIDFence, 0)
	acoustIDSources := make([]persistence.IncomingMatchAcoustIDSourceFence, 0)
	for _, member := range members {
		key := snapshot.acoustIDKeysByFile[member.FileMemberID]
		if key != "" {
			response := snapshot.acoustIDResponses[key]
			var expectedRevision *string
			if response != nil && response.Revision != nil {
				expectedRevision = copyString(response.Revision)
			}
			acoustIDSources = append(acoustIDSources, persistence.IncomingMatchAcoustIDSourceFence{
				FileMemberID: member.FileMemberID, CacheKey: key, ExpectedAcceptedRevision: expectedRevision,
				SourceInputs: snapshot.acoustIDSourceInputs[member.FileMemberID],
			})
		}
		response := snapshot.acoustIDResponses[key]
		if key == "" || response == nil || response.Revision == nil || snapshot.acoustIDDiagnostics[member.FileMemberID] != "" {
			continue
		}
		acoustIDFences = append(acoustIDFences, persistence.IncomingMatchAcoustIDFence{FileMemberID: member.FileMemberID, CacheKey: key, AcceptedRevision: *response.Revision, SourceInputs: snapshot.acoustIDSourceInputs[member.FileMemberID]})
	}
	providerFence := persistence.IncomingMatchProviderFence{ProviderID: snapshot.Provider.Source.ProviderID, ProviderSourceID: snapshot.Provider.Source.ID, Namespace: snapshot.Provider.Source.Namespace, Endpoint: snapshot.Provider.Source.Endpoint, ConfigurationIdentity: snapshot.Provider.Source.ConfigurationIdentity, CacheKey: cacheKey, CacheRevision: cacheRevision, CacheRevisions: cacheRevisions, AcceptedProjectionRevision: snapshot.Provider.AcceptedProjectionRevision, ReleaseKeys: releaseKeys, AcoustID: acoustIDFences, AcoustIDSources: acoustIDSources}
	evaluation := persistence.IncomingMatchEvaluation{ExpectedGroupsRevision: groupsRevision, ExpectedGroupingEpoch: snapshot.Grouping.Epoch, PolicyVersion: matching.MatchingPolicyVersion, Provider: providerFence, Groups: []persistence.IncomingMatchGroupEvaluation{groupEval}}
	return evaluation, decision, reason, nil
}

func matchingLayoutReviewCore(releases []catalogdb.MatchingRelease, inputs []MatchingInput, layout MatchingLayoutStage) MatchingGroupEvaluationDecisionResult {
	core := MatchingGroupEvaluationDecisionResult{
		Decision: MatchingDecisionReview, Reason: layout.Decision.Reason,
		Outcome: MatchingDecisionOutcomeInfeasible, PositionsByFileRelease: make(map[matchingGroupEdgeKey][]persistence.IncomingMatchPosition),
	}
	if layout.Decision.Status == MatchingLayoutSelectionSelected {
		core.Decision, core.Outcome = MatchingDecisionSelected, MatchingDecisionOutcomeUnique
		core.SelectedReleaseID = layout.Decision.ReleaseID
		core.Reason = "complete qualifying layout"
	}
	for _, edge := range inputs {
		key := matchingGroupEdgeKey{file: edge.FileID, release: edge.ReleaseID}
		core.PositionsByFileRelease[key] = append(core.PositionsByFileRelease[key], persistence.IncomingMatchPosition{
			TrackID: matchingGroupTrackID(releases, edge.ReleaseID, edge.Medium, edge.Track),
			Medium:  edge.Medium, Position: edge.Track,
		})
	}
	return core
}

func matchingLayoutReviewAssignments(releases []catalogdb.MatchingRelease, layout MatchingLayoutStage) []MatchingDecisionAssignment {
	positions := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack)
	for _, release := range releases {
		if release.ProviderKey == layout.Decision.ReleaseID {
			for _, track := range release.Tracks {
				positions[track.ID] = track
			}
			break
		}
	}
	assignments := make([]MatchingDecisionAssignment, 0, len(layout.Assignments))
	for _, pair := range layout.Assignments {
		position, ok := positions[pair.ProviderTrackID]
		if !ok {
			return nil
		}
		assignments = append(assignments, MatchingDecisionAssignment{
			FileMemberID: pair.FileMemberID, ProviderTrackID: pair.ProviderTrackID,
			Medium: position.Medium + 1, Position: position.Position + 1,
		})
	}
	return assignments
}

// matchingLayoutAssignmentsCoverSelectedTracklist re-proves a leftover subset at
// the renderer fence: the selected release must be present, non-empty, and every
// one of its positions must appear in the decision assignments exactly once.
func matchingLayoutAssignmentsCoverSelectedTracklist(
	releases []catalogdb.MatchingRelease, layout MatchingLayoutStage, assignments []MatchingDecisionAssignment,
) error {
	var selected *catalogdb.MatchingRelease
	for index := range releases {
		if releases[index].ProviderKey == layout.Decision.ReleaseID {
			selected = &releases[index]
			break
		}
	}
	if selected == nil || len(selected.Tracks) == 0 || len(assignments) != len(selected.Tracks) {
		return fmt.Errorf("leftover layout split does not name every selected provider track exactly once")
	}
	assigned := make(map[uuid.UUID]bool, len(assignments))
	for _, assignment := range assignments {
		if assignment.ProviderTrackID == uuid.Nil || assigned[assignment.ProviderTrackID] {
			return fmt.Errorf("leftover layout split assigns a provider track more than once")
		}
		assigned[assignment.ProviderTrackID] = true
	}
	for _, track := range selected.Tracks {
		if track.ID == uuid.Nil || !assigned[track.ID] {
			return fmt.Errorf("leftover layout split leaves a selected provider track unassigned")
		}
	}
	return nil
}

// makeMatchingReviewProposal snapshots every group-scoped release layout and saved
// source facts. It deliberately does not assign local files to provider tracks.
func makeMatchingReviewProposal(snapshot MatchingEvaluationSnapshot, group IncomingGroup, members []persistence.IncomingMatchMemberFence, releaseKeys []string, selectedKey string) map[string]any {
	releases := make([]map[string]any, 0, len(releaseKeys))
	var selected any
	allowed := make(map[string]bool, len(releaseKeys))
	for _, key := range releaseKeys {
		allowed[key] = true
	}
	providerReleases := append([]catalogdb.MatchingRelease(nil), snapshot.Provider.Releases...)
	sort.Slice(providerReleases, func(i, j int) bool { return providerReleases[i].ProviderKey < providerReleases[j].ProviderKey })
	for _, release := range providerReleases {
		if !allowed[release.ProviderKey] {
			continue
		}
		positions := make([]map[string]any, 0, len(release.Tracks))
		for _, track := range release.Tracks {
			title := track.TrackTitle
			if title == "" {
				title = track.RecordingTitle
			}
			positions = append(positions, map[string]any{
				"track_id": track.ID, "medium": track.Medium, "position": track.Position,
				"displayed_number": track.DisplayedNumber, "recording_id": track.RecordingProviderKey,
				"title": title,
			})
		}
		sort.Slice(positions, func(i, j int) bool {
			if positions[i]["medium"] != positions[j]["medium"] {
				return positions[i]["medium"].(int) < positions[j]["medium"].(int)
			}
			if positions[i]["position"] != positions[j]["position"] {
				return positions[i]["position"].(int) < positions[j]["position"].(int)
			}
			return positions[i]["track_id"].(uuid.UUID).String() < positions[j]["track_id"].(uuid.UUID).String()
		})
		layout := map[string]any{"provider_release_id": release.ID, "release_id": release.ProviderKey,
			"title": release.Name, "tracklist_complete": release.Complete, "positions": positions}
		releases = append(releases, layout)
		if release.ProviderKey == selectedKey {
			selected = layout
		}
	}
	files := make([]map[string]any, 0, len(members))
	for _, member := range members {
		file := findIncomingFile(snapshot.Grouping.Files, member.FileMemberID)
		files = append(files, map[string]any{"file_member_id": member.FileMemberID,
			"raw_tags": matchingRawTags(file), "diagnostics": memberDiagnostics(group, member.FileMemberID)})
	}
	return map[string]any{"version": 1, "group_id": group.ID, "selected_release": selected, "releases": releases, "files": files}
}

func memberDiagnostics(group IncomingGroup, memberID uuid.UUID) []IncomingGroupingDiagnostic {
	var out []IncomingGroupingDiagnostic
	for _, diagnostic := range group.Diagnostics {
		if diagnostic.VariantID == memberID {
			out = append(out, diagnostic)
		}
	}
	return out
}

func matchingAcoustIDEvidence(snapshot MatchingEvaluationSnapshot, fileID uuid.UUID) any {
	if diagnostic := snapshot.acoustIDDiagnostics[fileID]; diagnostic != "" {
		return map[string]any{"diagnostic": diagnostic}
	}
	key := snapshot.acoustIDKeysByFile[fileID]
	response := snapshot.acoustIDResponses[key]
	if key == "" || response == nil || response.Revision == nil {
		return nil
	}
	return map[string]any{
		"cache_key":         key,
		"accepted_revision": *response.Revision,
		"source_inputs":     snapshot.acoustIDSourceInputs[fileID],
		"diagnostic":        snapshot.acoustIDDiagnostics[fileID],
	}
}

func allCapturesForMember(captures []persistence.IncomingGroupingCapture, id uuid.UUID) []persistence.IncomingGroupingCapture {
	result := make([]persistence.IncomingGroupingCapture, 0)
	for _, capture := range captures {
		if capture.VariantID == id {
			result = append(result, capture)
		}
	}
	return result
}
func findIncomingFile(files []IncomingFile, id uuid.UUID) IncomingFile {
	for _, file := range files {
		if file.VariantID == id {
			return file
		}
	}
	return IncomingFile{}
}
func matchingRawTags(file IncomingFile) map[string][]string {
	result := make(map[string][]string, len(file.Tags))
	for k, v := range file.Tags {
		result[k] = append([]string(nil), v...)
	}
	return result
}
func matchingTrackID(snapshot persistence.ProviderMatchingSnapshot, releaseKey string, medium, position int) uuid.UUID {
	for _, release := range snapshot.Releases {
		if release.ProviderKey == releaseKey {
			for _, track := range release.Tracks {
				if track.Medium == medium && track.Position == position {
					return track.ID
				}
			}
		}
	}
	return uuid.Nil
}
func canonicalMatchingReleaseKeys(keys []string) bool {
	for i, key := range keys {
		if key == "" || i > 0 && keys[i-1] >= key {
			return false
		}
	}
	return true
}
func sortedMatchingKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
func matchingCachedRevision(value *persistence.ProviderCachedResponse) *string {
	if value == nil {
		return nil
	}
	return copyString(value.Revision)
}
func copyString(value *string) *string {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}
func equalOptionalUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
