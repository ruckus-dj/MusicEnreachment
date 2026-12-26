package persistence

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matchingfit"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
)

// MatchingMembersFromCaptures selects one ready observation per member, in
// member ID order. Callers validate the target and its duplicate observations
// before using this representative view. Tags and corrections stay separate.
func MatchingMembersFromCaptures(captures []IncomingGroupingCapture) []MatchingAcquisitionCapturedMember {
	seen := make(map[domain.MediaVariantID]bool)
	members := make([]MatchingAcquisitionCapturedMember, 0, len(captures))
	for _, capture := range captures {
		if capture.VariantID == nil || !capture.Ready || capture.CaptureAnalysisID == nil || seen[*capture.VariantID] {
			continue
		}
		seen[*capture.VariantID] = true
		members = append(members, MatchingAcquisitionCapturedMember{
			Identification: capture.Identification,
			MemberID:       *capture.VariantID, WorkID: capture.WorkID, CaptureAnalysisID: capture.CaptureAnalysisID,
			Tags: capture.Tags, TagEncoding: capture.TagEncoding,
		})
	}
	slices.SortFunc(members, func(a, b MatchingAcquisitionCapturedMember) int {
		return strings.Compare(a.MemberID.String(), b.MemberID.String())
	})
	return members
}

func matchingAdmissionMembers(target automaticArtistTargetCapture, ready []IncomingGroupingCapture) []MatchingAcquisitionCapturedMember {
	inputDigests := make(map[uuid.UUID]string)
	for _, member := range target.Members {
		for _, input := range member.AnalysisInputs {
			if input.Step == "metadata" && input.InputDigest != nil {
				inputDigests[input.WorkID] = *input.InputDigest
			}
		}
	}
	members := MatchingMembersFromCaptures(ready)
	for i := range members {
		members[i].AnalysisInputSHA256 = inputDigests[members[i].WorkID]
	}
	return members
}

func MatchingCapturedTagSets(members []MatchingAcquisitionCapturedMember) ([]map[string][]string, error) {
	tagSets := make([]map[string][]string, 0, len(members))
	for _, member := range members {
		tags, err := tagencoding.CatalogTags(member)
		if err != nil {
			return nil, err
		}
		tagSets = append(tagSets, tags)
	}
	return tagSets, nil
}

func MatchingCapturedArtistFit(members []MatchingAcquisitionCapturedMember, artist string) (float64, bool, error) {
	if strings.TrimSpace(artist) == "" {
		return 0, false, nil
	}
	seen := make(map[domain.MediaVariantID]bool, len(members))
	for _, member := range members {
		if seen[member.MemberID] {
			return 0, false, fmt.Errorf("matching artist fit capture contains duplicate member id %q", member.MemberID)
		}
		seen[member.MemberID] = true
	}
	tagSets, err := MatchingCapturedTagSets(members)
	if err != nil {
		return 0, false, err
	}
	return matchingfit.Fit(tagSets, artist)
}
