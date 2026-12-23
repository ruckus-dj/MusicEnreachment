package service

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// MatchingLayoutPolicyVersion identifies the two-stage selection rule, distinct
// from the underlying text scorer version.
const MatchingLayoutPolicyVersion = persistence.MatchingLayoutPolicyVersion

// MatchingLayoutStage is the result of one shortlist stage. A selected stage
// carries the exact saved provider positions, not instructions to rescore.
// It is a calculation result, not an apply authorization or a freshness fence.
type MatchingLayoutStage struct {
	PolicyVersion     string                     `json:"policy_version"`
	PairThreshold     float64                    `json:"pair_threshold"`
	Decision          MatchingLayoutSelection    `json:"decision"`
	ProviderReleaseID *uuid.UUID                 `json:"provider_release_id,omitempty"`
	Assignments       []MatchingLayoutAssignment `json:"assignments,omitempty"`
	// SplitLeftovers reports that the selected full edition names every one of
	// its positions exactly once while the group holds further source files that
	// remain unassigned. Only the incoming two-pass selector can produce it.
	SplitLeftovers bool `json:"split_leftovers,omitempty"`
	ScoredPairs    int  `json:"-"`
}

type MatchingLayoutAssignment = persistence.MatchingLayoutDecisionAssignment

// DurableDecision projects the calculation into the write-once result consumed
// by continuation and apply. Diagnostic scores and coordinate strings are not
// part of that result. Its caller binds the independently authorized evidence.
func (stage MatchingLayoutStage) DurableDecision() (persistence.MatchingLayoutDecision, error) {
	threshold, err := persistence.CanonicalMatchingLayoutThreshold(stage.PairThreshold)
	if err != nil {
		return persistence.MatchingLayoutDecision{}, err
	}
	return persistence.MatchingLayoutDecision{
		SchemaVersion:     persistence.MatchingLayoutDecisionSchemaVersion,
		PolicyVersion:     stage.PolicyVersion,
		PairThreshold:     threshold,
		Status:            persistence.MatchingLayoutDecisionStatus(stage.Decision.Status),
		ProviderReleaseID: cloneUUID(stage.ProviderReleaseID),
		Assignments:       append([]MatchingLayoutAssignment(nil), stage.Assignments...),
		Reason:            stage.Decision.Reason,
	}, nil
}

// MatchingLayoutRetrievalMembers selects the raw tags and saved corrections
// for each member. Consumers project corrections when comparing the tags.
func MatchingLayoutRetrievalMembers(captures []persistence.IncomingGroupingCapture) ([]persistence.MatchingAcquisitionCapturedMember, error) {
	if _, _, err := matchingLayoutStageFiles(captures); err != nil {
		return nil, err
	}
	members := persistence.MatchingMembersFromCaptures(captures)
	for _, member := range members {
		if _, err := matchingCaptureForFile(captures, member.MemberID); err != nil {
			return nil, err
		}
	}
	return members, nil
}

// CalculateMatchingLayoutStage evaluates only the supplied shortlist, over the
// complete ready group. Missing hydration is distinct from a proved no-match.
// The snapshot must belong to a single provider scope, frozen by the caller.
func CalculateMatchingLayoutStage(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	shortlist []string,
	snapshot persistence.ProviderMatchingSnapshot,
	searchKeys map[uuid.UUID]MatchingSearchKeys,
	acoustIDScores map[MatchingAcoustIDKey]float64,
	threshold float64,
) (MatchingLayoutStage, error) {
	return calculateMatchingLayoutStage(ctx, captures, shortlist, snapshot.Releases, threshold, func() ([]MatchingInput, error) {
		return BuildLayoutMatchingInputs(captures, snapshot, searchKeys, acoustIDScores)
	})
}

func calculateMatchingLayoutStage(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	shortlist []string,
	releases []catalogdb.MatchingRelease,
	threshold float64,
	score func() ([]MatchingInput, error),
) (MatchingLayoutStage, error) {
	return calculateMatchingLayoutStageWithSelection(ctx, captures, shortlist, releases, threshold, score,
		func(ctx context.Context, input MatchingGroupEvaluationInput) (MatchingLayoutSelection, error) {
			return SelectMatchingLayout(ctx, input, threshold)
		})
}

// calculateIncomingMatchingLayoutStage applies the incoming two-pass selector
// and derives its conservative split policy from the accepted provider
// evidence. The stage shape is shared with the recheck and Local selector.
func calculateIncomingMatchingLayoutStage(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	shortlist []string,
	releases []catalogdb.MatchingRelease,
	threshold float64,
	score func() ([]MatchingInput, error),
) (MatchingLayoutStage, error) {
	return calculateMatchingLayoutStageWithSelection(ctx, captures, shortlist, releases, threshold, score,
		func(ctx context.Context, input MatchingGroupEvaluationInput) (MatchingLayoutSelection, error) {
			return SelectIncomingMatchingLayout(ctx, input, threshold, MatchingLayoutSelectionOptions{
				SplitEligible: matchingLayoutSplitEligible(input.ReleaseLayouts, input.Inputs),
			})
		})
}

func calculateMatchingLayoutStageWithSelection(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	shortlist []string,
	releases []catalogdb.MatchingRelease,
	threshold float64,
	score func() ([]MatchingInput, error),
	selectLayout func(context.Context, MatchingGroupEvaluationInput) (MatchingLayoutSelection, error),
) (MatchingLayoutStage, error) {
	if len(shortlist) > MatchingReleaseShortlistLimit {
		return MatchingLayoutStage{}, fmt.Errorf("invalid matching layout stage shortlist size")
	}
	return calculateMatchingLayoutUniverse(ctx, captures, shortlist, releases, threshold, score, selectLayout)
}

// calculateMatchingLayoutUniverse validates and projects a selection over the
// caller's exact hydrated universe. Shortlist callers enforce their cap above.
func calculateMatchingLayoutUniverse(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	releaseKeys []string,
	releases []catalogdb.MatchingRelease,
	threshold float64,
	score func() ([]MatchingInput, error),
	selectLayout func(context.Context, MatchingGroupEvaluationInput) (MatchingLayoutSelection, error),
) (MatchingLayoutStage, error) {
	if err := ctx.Err(); err != nil {
		return MatchingLayoutStage{}, err
	}
	if !validMatchingConfidence(threshold) {
		return MatchingLayoutStage{}, fmt.Errorf("invalid matching layout stage threshold")
	}
	view, conflicts, err := matchingLayoutStageFiles(captures)
	if err != nil {
		return MatchingLayoutStage{}, err
	}
	result := MatchingLayoutStage{PolicyVersion: MatchingLayoutPolicyVersion, PairThreshold: threshold}
	expected := make(map[string]bool, len(releaseKeys))
	for _, key := range releaseKeys {
		if strings.TrimSpace(key) == "" || expected[key] {
			return MatchingLayoutStage{}, fmt.Errorf("missing or duplicate matching shortlist edition identity")
		}
		expected[key] = true
	}
	byKey := make(map[string]catalogdb.MatchingRelease, len(releaseKeys))
	releaseIDs := make(map[uuid.UUID]bool, len(releaseKeys))
	incomplete := false
	for _, release := range releases {
		if !expected[release.ProviderKey] || byKey[release.ProviderKey].ID != uuid.Nil ||
			release.ID == uuid.Nil || releaseIDs[release.ID] {
			return MatchingLayoutStage{}, fmt.Errorf("unexpected or duplicate hydrated matching edition %q", release.ProviderKey)
		}
		byKey[release.ProviderKey] = release
		releaseIDs[release.ID] = true
		incomplete = incomplete || !release.Complete
	}
	if len(byKey) != len(expected) || incomplete {
		result.Decision = MatchingLayoutSelection{
			Status: MatchingLayoutSelectionIndeterminate,
			Reason: "a shortlisted edition has no complete hydrated tracklist",
		}
		return result, nil
	}
	members := make([]persistence.IncomingMatchMemberFence, 0, len(view.Files))
	for _, file := range view.Files {
		members = append(members, persistence.IncomingMatchMemberFence{FileMemberID: file.VariantID})
	}
	edges, err := score()
	if err != nil {
		return MatchingLayoutStage{}, err
	}
	result.ScoredPairs = len(edges)
	result.Decision, err = selectLayout(ctx, MatchingGroupEvaluationInput{
		Members: members, Files: view.Files, Inputs: edges, ReleaseLayouts: releases,
		ConflictingFingerprints: conflicts,
	})
	if err != nil {
		return MatchingLayoutStage{}, err
	}
	if result.Decision.Status != MatchingLayoutSelectionSelected {
		return result, nil
	}
	release := byKey[result.Decision.ReleaseID]
	tracks := make(map[string]uuid.UUID, len(release.Tracks))
	trackIDs := make(map[uuid.UUID]bool, len(release.Tracks))
	for _, track := range release.Tracks {
		if track.ID == uuid.Nil || trackIDs[track.ID] {
			return MatchingLayoutStage{}, fmt.Errorf("selected matching layout has a missing or duplicate provider position identity")
		}
		tracks[matchingLayoutChoiceID(release.ProviderKey, track.Medium, track.Position)] = track.ID
		trackIDs[track.ID] = true
	}
	result.ProviderReleaseID = &release.ID
	result.Assignments = make([]MatchingLayoutAssignment, 0, len(members))
	assigned := make(map[uuid.UUID]bool, len(release.Tracks))
	duplicatePosition := false
	leftover := false
	for _, member := range members {
		choice, chosen := result.Decision.Choices[member.FileMemberID.String()]
		if !chosen {
			// Only the incoming selector's full-edition pass may omit a source
			// file. Every other result must assign the complete ready group.
			if !result.Decision.FullEdition {
				return MatchingLayoutStage{}, fmt.Errorf("selected matching layout has no provider position for file %s", member.FileMemberID)
			}
			leftover = true
			continue
		}
		trackID := tracks[choice]
		if trackID == uuid.Nil {
			return MatchingLayoutStage{}, fmt.Errorf("selected matching layout has no provider position for file %s", member.FileMemberID)
		}
		duplicatePosition = duplicatePosition || assigned[trackID]
		assigned[trackID] = true
		result.Assignments = append(result.Assignments, MatchingLayoutAssignment{
			FileMemberID: member.FileMemberID, ProviderTrackID: trackID,
		})
	}
	if leftover {
		// A proper subset is authorized only when the selection proved exact
		// coverage: every position of the selected edition appears once.
		if len(result.Assignments) != len(release.Tracks) || duplicatePosition || len(assigned) != len(release.Tracks) {
			return MatchingLayoutStage{}, fmt.Errorf("selected matching layout does not cover every provider position exactly once")
		}
		result.SplitLeftovers = true
	}
	return result, nil
}

func matchingLayoutStageFiles(captures []persistence.IncomingGroupingCapture) (incomingCaptureView, map[uuid.UUID]bool, error) {
	byMember := make(map[uuid.UUID]persistence.IncomingGroupingCapture)
	conflicts := make(map[uuid.UUID]bool)
	locations := make(map[uuid.UUID]bool)
	for _, capture := range captures {
		if !capture.Ready || capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID == uuid.Nil ||
			capture.VariantID == uuid.Nil || capture.RootID == uuid.Nil || capture.WorkID == uuid.Nil ||
			capture.LocationID == uuid.Nil || capture.RelativePath == "" || locations[capture.LocationID] {
			return incomingCaptureView{}, nil, fmt.Errorf("matching layout stage requires distinct, ready saved captures")
		}
		locations[capture.LocationID] = true
		if prior, ok := byMember[capture.VariantID]; ok {
			if !bytes.Equal(capture.TagEncoding, prior.TagEncoding) {
				return incomingCaptureView{}, nil, fmt.Errorf("matching layout stage found conflicting saved tag corrections")
			}
			bothAbsent := missingMatchingFingerprint(prior) && missingMatchingFingerprint(capture)
			conflicts[capture.VariantID] = conflicts[capture.VariantID] ||
				!bothAbsent && !persistence.SameAcoustIDFingerprintIdentity(prior, capture)
		} else {
			byMember[capture.VariantID] = capture
		}
	}
	view, err := incomingFilesFromCaptures(captures)
	if err != nil {
		return incomingCaptureView{}, nil, err
	}
	if len(view.Files) == 0 {
		return incomingCaptureView{}, nil, fmt.Errorf("matching layout stage requires saved group members")
	}
	return view, conflicts, nil
}

func missingMatchingFingerprint(capture persistence.IncomingGroupingCapture) bool {
	return capture.FingerprintResultID == nil && capture.FingerprintWinner == nil && capture.Fingerprint == nil
}

func matchingLayoutChoiceID(releaseKey string, medium, position int) string {
	return fmt.Sprintf("%s/%d/%d", releaseKey, medium, position)
}
