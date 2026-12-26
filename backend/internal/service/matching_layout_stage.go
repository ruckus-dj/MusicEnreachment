package service

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// MatchingLayoutStage is the result of one shortlist stage. A selected stage
// carries the exact saved provider positions, not instructions to rescore.
// It is a calculation result, not an apply authorization or a freshness fence.
type MatchingLayoutStage struct {
	PairThreshold     float64                    `json:"pair_threshold"`
	Decision          MatchingLayoutSelection    `json:"decision"`
	ProviderReleaseID *uuid.UUID                 `json:"provider_release_id,omitempty"`
	Assignments       []MatchingLayoutAssignment `json:"assignments,omitempty"`
	ScoredPairs       int                        `json:"-"`
}

type MatchingLayoutAssignment = persistence.MatchingLayoutDecisionAssignment

// Recovery requires an unambiguous winner before the stable ID tie-break.
func (stage *MatchingLayoutStage) requireRecoveryWinner() {
	if stage.Decision.tied {
		stage.Decision = MatchingLayoutSelection{Status: MatchingLayoutSelectionNone, tied: true, Reason: "recovery has no unambiguous edition winner"}
		stage.ProviderReleaseID, stage.Assignments = nil, nil
	}
}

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
	candidates catalog.Candidates,
	acoustIDScores map[MatchingAcoustIDKey]float64,
	threshold float64,
) (MatchingLayoutStage, error) {
	stage, _, err := calculateMatchingLayout(ctx, captures, candidates, matchingScoringOptions{acoustIDScores: acoustIDScores, threshold: threshold}, false)
	return stage, err
}

func calculateMatchingLayout(ctx context.Context, captures []persistence.IncomingGroupingCapture, candidates catalog.Candidates, options matchingScoringOptions, review bool) (MatchingLayoutStage, []MatchingInput, error) {
	if err := ctx.Err(); err != nil {
		return MatchingLayoutStage{}, nil, err
	}
	view, conflicts, err := matchingLayoutStageFiles(captures)
	if err != nil {
		return MatchingLayoutStage{}, nil, err
	}
	stage, err := validateMatchingLayout(conflicts, candidates.Shortlist, candidates.Layouts, options.threshold)
	if err != nil || stage.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return stage, nil, err
	}
	best, tied, edges, err := scoreMatchingGraph(ctx, view.Files, captures, candidates, options, review)
	if err != nil {
		return stage, nil, err
	}
	for _, release := range candidates.Layouts {
		stage.ScoredPairs += len(view.Files) * len(release.Tracks)
	}
	if best == nil {
		stage.Decision = MatchingLayoutSelection{Status: MatchingLayoutSelectionNone, Reason: "no qualifying edition"}
		return stage, edges, nil
	}
	stage.Decision = MatchingLayoutSelection{Status: MatchingLayoutSelectionSelected, ReleaseID: best.ID, Score: best.Score.Value,
		Choices: make(map[string]string), exactScore: new(big.Rat), tied: tied}
	tracks := make(map[string]uuid.UUID)
	ids := make(map[uuid.UUID]bool)
	for _, release := range candidates.Layouts {
		if release.ProviderKey != best.ID {
			continue
		}
		stage.ProviderReleaseID = &release.ID
		for _, track := range release.Tracks {
			if track.ID == uuid.Nil || ids[track.ID] {
				return stage, nil, fmt.Errorf("missing or duplicate provider position identity")
			}
			ids[track.ID] = true
			tracks[matchingLayoutChoiceID(best.ID, track.Medium, track.Position)] = track.ID
		}
	}
	for _, file := range view.Files {
		id := file.VariantID.String()
		position, ok := best.Selected[id]
		if !ok {
			continue
		}
		choice := matchingLayoutChoiceID(best.ID, position.Medium, position.Ordinal)
		if tracks[choice] == uuid.Nil {
			return stage, nil, fmt.Errorf("missing selected provider position")
		}
		stage.Decision.Choices[id] = choice
		stage.Decision.exactScore.Add(stage.Decision.exactScore, new(big.Rat).SetFloat64(best.PairScores[id]))
		stage.Assignments = append(stage.Assignments, MatchingLayoutAssignment{FileMemberID: file.VariantID, ProviderTrackID: tracks[choice]})
	}
	return stage, edges, nil
}

func validateMatchingLayout(conflicts map[domain.MediaVariantID]bool, releaseKeys []string, releases []catalogdb.MatchingRelease, threshold float64) (MatchingLayoutStage, error) {
	if !validMatchingConfidence(threshold) {
		return MatchingLayoutStage{}, fmt.Errorf("invalid matching layout stage threshold")
	}
	result := MatchingLayoutStage{PairThreshold: threshold}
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
	for _, conflict := range conflicts {
		if conflict {
			result.Decision = MatchingLayoutSelection{Status: MatchingLayoutSelectionIndeterminate, Reason: "conflicting fingerprint identities"}
			break
		}
	}
	return result, nil
}

func matchingLayoutStageFiles(captures []persistence.IncomingGroupingCapture) (incomingCaptureView, map[domain.MediaVariantID]bool, error) {
	if !matchingGroupAudioReady(captures) {
		return incomingCaptureView{}, nil, fmt.Errorf("matching layout stage requires completed audio analysis")
	}
	byMember := make(map[domain.MediaVariantID]persistence.IncomingGroupingCapture)
	conflicts := make(map[domain.MediaVariantID]bool)
	locations := make(map[uuid.UUID]bool)
	for _, capture := range captures {
		if !capture.Ready || capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID == uuid.Nil ||
			capture.VariantID == nil || capture.RootID == uuid.Nil || capture.WorkID == uuid.Nil ||
			capture.LocationID == uuid.Nil || capture.RelativePath == "" || locations[capture.LocationID] {
			return incomingCaptureView{}, nil, fmt.Errorf("matching layout stage requires distinct, ready saved captures")
		}
		locations[capture.LocationID] = true
		if prior, ok := byMember[*capture.VariantID]; ok {
			if !bytes.Equal(capture.TagEncoding, prior.TagEncoding) {
				return incomingCaptureView{}, nil, fmt.Errorf("matching layout stage found conflicting saved tag corrections")
			}
			bothAbsent := missingMatchingFingerprint(prior) && missingMatchingFingerprint(capture)
			conflicts[*capture.VariantID] = conflicts[*capture.VariantID] ||
				!bothAbsent && !persistence.SameAcoustIDFingerprintIdentity(prior, capture)
		} else {
			byMember[*capture.VariantID] = capture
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
