package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingFallbackSealReader interface {
	GetMatchingFallbackAuthoritySeal(context.Context, uuid.UUID, int64) (persistence.MatchingFallbackSealAuthority, bool, error)
}

// FrozenFallbackEvaluationAuthority identifies the exact persisted seal used to
// calculate the result. It is intentionally not an application UUID and cannot
// be passed to the legacy evaluation publisher.
type FrozenFallbackEvaluationAuthority struct {
	RunID                 uuid.UUID
	WaitRevision          int64
	Digest                string
	Disposition           string
	TargetFenceVersion    int
	TargetCaptureDigest   string
	TargetCapture         json.RawMessage
	Intent                persistence.MatchingAcquisitionIntent
	SourceID              uuid.UUID
	ProviderID            uuid.UUID
	Endpoint              string
	SourceConfiguration   string
	RunProviderConfig     string
	GroupAuthority        persistence.IncomingGroupMatchingAuthority
	FullEvaluationContext json.RawMessage
	RunSourceID           uuid.UUID
	RunProviderID         uuid.UUID
	RunEndpoint           string
	RunConfiguration      string
	CalculationStageIndex int
	CanonicalDependencies *persistence.MatchingCanonicalDependencies
}

// MatchingFrozenGroupInventory is the complete frozen grouping inventory used by
// the shared matching decision kernel. It carries the typed group, files and
// member fences so a caller can reuse the exact frozen inputs without regrouping
// or rereading current source state.
type MatchingFrozenGroupInventory struct {
	Group            IncomingGroup
	Files            []IncomingFile
	MemberFences     []persistence.IncomingMatchMemberFence
	CapturedMetadata []persistence.MatchingAcquisitionCapturedMember
	Captures         []persistence.IncomingGroupingCapture
}

type PreparedFrozenFallbackEvaluation struct {
	Authority       FrozenFallbackEvaluationAuthority
	Calculation     *persistence.MatchingFallbackSealCalculationReference
	LayoutDecision  *persistence.MatchingLayoutDecision
	Releases        []persistence.MatchingRelease
	FrozenInventory MatchingFrozenGroupInventory
}

// PrepareFrozenFallbackEvaluation evaluates only the full context embedded in
// the persisted authority seal. It does not consult current provider/cache/source
// state and does not publish, enqueue, or mutate anything.
func PrepareFrozenFallbackEvaluation(
	ctx context.Context,
	reader matchingFallbackSealReader,
	runID uuid.UUID,
	waitRevision int64,
) (PreparedFrozenFallbackEvaluation, bool, error) {
	if reader == nil || runID == uuid.Nil || waitRevision < 1 {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: seal reader and identity are required")
	}
	seal, exists, err := reader.GetMatchingFallbackAuthoritySeal(ctx, runID, waitRevision)
	if err != nil || !exists {
		return PreparedFrozenFallbackEvaluation{}, exists, err
	}
	if seal.SchemaVersion != persistence.MatchingFrozenAuthorityVersion || seal.RunID != runID || seal.WaitRevision != waitRevision || !isFallbackSHA256(seal.Digest) {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: sealed calculation context is unavailable")
	}
	sealDigest := seal.Digest
	seal.Digest = ""
	sealBytes, err := json.Marshal(seal)
	canonicalSeal, canonicalErr := canonicalFallbackJSON(sealBytes)
	actualSealDigest := sha256.Sum256(canonicalSeal)
	if err != nil || canonicalErr != nil || hex.EncodeToString(actualSealDigest[:]) != sealDigest {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: seal digest is invalid")
	}
	seal.Digest = sealDigest
	prepared, err := prepareSealedReviewOnly(ctx, seal)
	if err != nil {
		return PreparedFrozenFallbackEvaluation{}, false, err
	}
	prepared.Authority = frozenFallbackAuthorityView(seal)
	if seal.SelectedCalculation == nil {
		if seal.Disposition != "no_query" || seal.LayoutDecision != nil || len(seal.FullEvaluationContext) != 0 {
			return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: no-query seal contains a decision")
		}
		return prepared, true, nil
	}
	ref := seal.SelectedCalculation
	if ref.AcquisitionRevision < 1 || ref.StageIndex < 0 {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: selected calculation identity is invalid")
	}
	var snapshot persistence.MatchingFallbackCalculationContext
	if err := decodeFallbackStrict(seal.FullEvaluationContext, &snapshot); err != nil {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: decode sealed context: %w", err)
	}
	if snapshot.RunID != runID || snapshot.AcquisitionRevision != ref.AcquisitionRevision || snapshot.StageIndex != ref.StageIndex {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: selected context identity does not match seal")
	}
	var digest string
	if ref.SchemaVersion != 1 {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: unsupported selected calculation schema version")
	}
	digest, err = persistence.MatchingFallbackCalculationInputDigest(snapshot)
	if err != nil || digest != ref.InputDigest {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: selected context digest is invalid")
	}
	if seal.LayoutDecision == nil {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: seal has no layout decision")
	}
	decisionDigest, err := seal.LayoutDecision.Digest()
	if err != nil || decisionDigest != ref.DecisionDigest {
		return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: sealed decision digest is invalid")
	}
	evidence, err := persistence.DecodeFallbackLayoutStageEvidence(snapshot, snapshot.AcceptedShortlist)
	if err != nil {
		return PreparedFrozenFallbackEvaluation{}, false, err
	}
	if err := evidence.ValidateDecision(*seal.LayoutDecision); err != nil {
		return PreparedFrozenFallbackEvaluation{}, false, err
	}
	prepared.Calculation, prepared.LayoutDecision, prepared.Releases = ref, seal.LayoutDecision, evidence.Releases
	if snapshot.CanonicalUniverse != nil {
		prepared.Releases, err = frozenCanonicalFallbackInventory(snapshot)
		if err != nil {
			return PreparedFrozenFallbackEvaluation{}, false, err
		}
	}
	if len(seal.ReviewLookupReceipts) != 0 {
		scope := persistence.MatchingFallbackProviderSource{
			ID: snapshot.RunSourceID, ProviderID: snapshot.RunProviderID, Endpoint: snapshot.RunEndpoint, ConfigurationIdentity: snapshot.RunConfiguration,
		}
		if seal.Disposition != "review_exhausted" || len(seal.ReviewLookups) != len(seal.ReviewLookupReceipts) {
			return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: review-only lookup scope is invalid")
		}
		for i, receipt := range seal.ReviewLookupReceipts {
			lookup := seal.ReviewLookups[i]
			if receipt.RequestID != lookup.RequestID {
				return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: review-only lookup was substituted")
			}
			release, _, err := persistence.DecodeFallbackLayoutLookup(receipt, scope, lookup.ReleaseID)
			if err != nil {
				return PreparedFrozenFallbackEvaluation{}, false, err
			}
			if snapshot.CanonicalUniverse != nil {
				for _, existing := range prepared.Releases {
					if existing.ProviderKey == release.ProviderKey || existing.ID == release.ID {
						return PreparedFrozenFallbackEvaluation{}, false, fmt.Errorf("frozen fallback evaluation: duplicate canonical review release")
					}
				}
			}
			prepared.Releases = append(prepared.Releases, release)
		}
	}
	return prepared, true, nil
}

// frozenCanonicalFallbackInventory uses the terminal stage's owned projections,
// including releases outside the scored shortlist. It never consults live data.
func frozenCanonicalFallbackInventory(snapshot persistence.MatchingFallbackCalculationContext) ([]persistence.MatchingRelease, error) {
	if snapshot.CanonicalUniverse == nil || snapshot.CanonicalData == nil ||
		len(snapshot.Lookups) != len(snapshot.CanonicalUniverse.ReleaseIDs) ||
		len(snapshot.LookupReceipts) != len(snapshot.CanonicalUniverse.ReleaseIDs) {
		return nil, fmt.Errorf("frozen fallback evaluation: canonical lookup inventory is incomplete")
	}
	scope := persistence.MatchingFallbackProviderSource{
		ID: snapshot.RunSourceID, ProviderID: snapshot.RunProviderID,
		Endpoint: snapshot.RunEndpoint, ConfigurationIdentity: snapshot.RunConfiguration,
	}
	requests := make(map[uuid.UUID]persistence.MatchingFallbackCalculationLookupAuthority, len(snapshot.Lookups))
	releases := make(map[string]bool, len(snapshot.Lookups))
	for _, id := range snapshot.CanonicalUniverse.ReleaseIDs {
		if releases[id] {
			return nil, fmt.Errorf("frozen fallback evaluation: canonical universe repeats a release")
		}
		releases[id] = true
	}
	for _, lookup := range snapshot.Lookups {
		if !releases[lookup.ReleaseID] || lookup.RequestID == uuid.Nil || requests[lookup.RequestID].RequestID != uuid.Nil ||
			lookup.StageIndex != snapshot.StageIndex || lookup.Kind != "provider_release_lookup" ||
			lookup.ProviderSourceID != scope.ID || lookup.ProviderID != scope.ProviderID ||
			lookup.Endpoint != scope.Endpoint || lookup.Configuration != scope.ConfigurationIdentity ||
			lookup.CacheKey != "release-lookup:"+lookup.ReleaseID {
			return nil, fmt.Errorf("frozen fallback evaluation: canonical lookup scope is invalid")
		}
		delete(releases, lookup.ReleaseID)
		requests[lookup.RequestID] = lookup
	}
	if len(releases) != 0 {
		return nil, fmt.Errorf("frozen fallback evaluation: canonical lookup universe is incomplete")
	}
	inventory := make([]persistence.MatchingRelease, 0, len(snapshot.LookupReceipts))
	releaseIDs := make(map[uuid.UUID]bool, len(snapshot.LookupReceipts))
	for _, receipt := range snapshot.LookupReceipts {
		lookup, ok := requests[receipt.RequestID]
		if !ok || receipt.RunID != snapshot.RunID || receipt.StageIndex != snapshot.StageIndex || receipt.CacheKey != lookup.CacheKey {
			return nil, fmt.Errorf("frozen fallback evaluation: canonical lookup receipt is outside the stage")
		}
		request, requestErr := canonicalFallbackJSON(lookup.Input)
		accepted, acceptedErr := canonicalFallbackJSON(receipt.RequestInput)
		if requestErr != nil || acceptedErr != nil || !bytes.Equal(request, accepted) {
			return nil, fmt.Errorf("frozen fallback evaluation: canonical lookup request differs from receipt")
		}
		release, _, err := persistence.DecodeFallbackLayoutLookup(receipt, scope, lookup.ReleaseID)
		if err != nil {
			return nil, fmt.Errorf("frozen fallback evaluation: decode canonical lookup: %w", err)
		}
		if releaseIDs[release.ID] {
			return nil, fmt.Errorf("frozen fallback evaluation: canonical release identity is repeated")
		}
		releaseIDs[release.ID] = true
		inventory = append(inventory, release)
		delete(requests, receipt.RequestID)
	}
	if len(requests) != 0 {
		return nil, fmt.Errorf("frozen fallback evaluation: canonical lookup receipt is missing")
	}
	return inventory, nil
}

func frozenFallbackAuthorityView(seal persistence.MatchingFallbackSealAuthority) FrozenFallbackEvaluationAuthority {
	authority := FrozenFallbackEvaluationAuthority{
		RunID: seal.RunID, WaitRevision: seal.WaitRevision, Digest: seal.Digest, Disposition: seal.Disposition,
		TargetFenceVersion:  seal.Target.Version,
		TargetCaptureDigest: seal.Target.CaptureDigest, TargetCapture: append(json.RawMessage(nil), seal.Target.Capture...),
		Intent: seal.Intent, SourceID: seal.SourceID, ProviderID: seal.ProviderID, Endpoint: seal.Endpoint,
		SourceConfiguration: seal.SourceConfiguration, RunProviderConfig: seal.RunProviderConfiguration,
		RunSourceID: seal.SourceID, RunProviderID: seal.ProviderID, RunEndpoint: seal.Endpoint,
		RunConfiguration:      seal.RunProviderConfiguration,
		GroupAuthority:        seal.GroupAuthority,
		FullEvaluationContext: append(json.RawMessage(nil), seal.FullEvaluationContext...),
		CanonicalDependencies: copyFallbackCanonicalDependencies(seal.CanonicalDependencies),
	}
	if len(seal.FullEvaluationContext) != 0 {
		var context persistence.MatchingFallbackCalculationContext
		if decodeFallbackStrict(seal.FullEvaluationContext, &context) == nil {
			authority.RunSourceID = context.RunSourceID
			authority.RunProviderID = context.RunProviderID
			authority.RunEndpoint = context.RunEndpoint
			authority.RunConfiguration = context.RunConfiguration
			authority.CalculationStageIndex = context.StageIndex
		}
	}
	return authority
}

func copyFallbackCanonicalDependencies(dependencies *persistence.MatchingCanonicalDependencies) *persistence.MatchingCanonicalDependencies {
	if dependencies == nil {
		return nil
	}
	copy := *dependencies
	if dependencies.Entities != nil {
		copy.Entities = append([]persistence.MatchingCanonicalEntityRef{}, dependencies.Entities...)
	}
	if dependencies.Discographies != nil {
		copy.Discographies = append([]persistence.MatchingCanonicalDiscographyRef{}, dependencies.Discographies...)
	}
	return &copy
}

func prepareSealedReviewOnly(ctx context.Context, seal persistence.MatchingFallbackSealAuthority) (PreparedFrozenFallbackEvaluation, error) {
	if err := ctx.Err(); err != nil {
		return PreparedFrozenFallbackEvaluation{}, err
	}
	var frozen fallbackCapture
	if len(seal.Target.Capture) == 0 || decodeFallbackStrict(seal.Target.Capture, &frozen) != nil || frozen.SchemaVersion != 2 ||
		frozen.GroupID != seal.Target.GroupID || frozen.GroupRevision != seal.Target.GroupRevision {
		return PreparedFrozenFallbackEvaluation{}, fmt.Errorf("frozen fallback evaluation: sealed target capture is invalid")
	}
	canonical, err := canonicalFallbackJSON(seal.Target.Capture)
	if err != nil {
		return PreparedFrozenFallbackEvaluation{}, fmt.Errorf("frozen fallback evaluation: sealed target capture is invalid")
	}
	digest := sha256.Sum256(canonical)
	if hex.EncodeToString(digest[:]) != seal.Target.CaptureDigest || len(frozen.Members) == 0 {
		return PreparedFrozenFallbackEvaluation{}, fmt.Errorf("frozen fallback evaluation: sealed target digest or inventory is invalid")
	}
	inventory, err := frozenReviewInventory(frozen, seal.CapturedMetadata)
	if err != nil {
		return PreparedFrozenFallbackEvaluation{}, err
	}
	return PreparedFrozenFallbackEvaluation{FrozenInventory: inventory}, nil
}

func frozenReviewInventory(frozen fallbackCapture, captured []persistence.MatchingAcquisitionCapturedMember) (MatchingFrozenGroupInventory, error) {
	capturedByID := make(map[uuid.UUID]persistence.MatchingAcquisitionCapturedMember, len(captured))
	for _, member := range captured {
		if member.MemberID == uuid.Nil || capturedByID[member.MemberID].MemberID != uuid.Nil {
			return MatchingFrozenGroupInventory{}, fmt.Errorf("frozen fallback evaluation: captured member identity is invalid")
		}
		capturedByID[member.MemberID] = member
	}
	inventory := MatchingFrozenGroupInventory{
		Group:            IncomingGroup{ID: frozen.GroupID, Revision: frozen.GroupRevision, Members: make([]uuid.UUID, 0, len(frozen.Members))},
		Files:            make([]IncomingFile, 0, len(frozen.Members)),
		MemberFences:     make([]persistence.IncomingMatchMemberFence, 0, len(frozen.Members)),
		CapturedMetadata: append([]persistence.MatchingAcquisitionCapturedMember(nil), captured...),
		Captures:         make([]persistence.IncomingGroupingCapture, 0),
	}
	for _, member := range frozen.Members {
		metadata, ok := capturedByID[member.VariantID]
		if !ok || !member.Ready || len(member.Captures) == 0 {
			return MatchingFrozenGroupInventory{}, fmt.Errorf("frozen fallback evaluation: target member metadata is incomplete")
		}
		var tags map[string][]string
		if err := json.Unmarshal(metadata.Tags, &tags); err != nil {
			return MatchingFrozenGroupInventory{}, fmt.Errorf("frozen fallback evaluation: decode captured tags: %w", err)
		}
		first := member.Captures[0]
		if first.CaptureAnalysisID == nil {
			return MatchingFrozenGroupInventory{}, fmt.Errorf("frozen fallback evaluation: capture identity is missing")
		}
		captureIdentity, err := incomingCaptureIdentity(first)
		if err != nil {
			return MatchingFrozenGroupInventory{}, err
		}
		file := IncomingFile{VariantID: member.VariantID, CaptureAnalysisID: *first.CaptureAnalysisID, CaptureIdentity: captureIdentity, Tags: tags}
		for _, location := range member.Locations {
			file.Locations = append(file.Locations, IncomingLocation{RootID: location.RootID, WorkID: location.WorkID, LocationID: location.LocationID, ConfiguredPath: location.ConfiguredPath, InventoryPath: location.InventoryPath, RelativePath: location.RelativePath, SizeBytes: location.SizeBytes, Mtime: location.Mtime.Format(time.RFC3339Nano)})
		}
		inventory.Group.Members = append(inventory.Group.Members, member.VariantID)
		inventory.Files = append(inventory.Files, file)
		inventory.MemberFences = append(inventory.MemberFences, persistence.IncomingMatchMemberFence{FileMemberID: member.VariantID, WorkID: metadata.WorkID, SourceSHA256: append([]byte(nil), first.SourceSHA256...)})
		inventory.Captures = append(inventory.Captures, member.Captures...)
	}
	if len(inventory.Files) != len(capturedByID) {
		return MatchingFrozenGroupInventory{}, fmt.Errorf("frozen fallback evaluation: captured metadata does not exactly cover target")
	}
	return inventory, nil
}
