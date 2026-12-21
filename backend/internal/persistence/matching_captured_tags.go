package persistence

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/matchingfit"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
)

// MatchingMembersFromCaptures selects one ready observation per member, in
// member ID order. Callers validate the target and its duplicate observations
// before using this representative view. Tags and corrections stay separate.
func MatchingMembersFromCaptures(captures []IncomingGroupingCapture) []MatchingAcquisitionCapturedMember {
	seen := make(map[uuid.UUID]bool)
	members := make([]MatchingAcquisitionCapturedMember, 0, len(captures))
	for _, capture := range captures {
		if !capture.Ready || capture.CaptureAnalysisID == nil || seen[capture.VariantID] {
			continue
		}
		seen[capture.VariantID] = true
		members = append(members, MatchingAcquisitionCapturedMember{
			MemberID: capture.VariantID, WorkID: capture.WorkID, CaptureAnalysisID: capture.CaptureAnalysisID,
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

// EffectiveTags projects the saved report onto the raw observation.
func (member MatchingAcquisitionCapturedMember) EffectiveTags() (map[string][]string, error) {
	var tags map[string][]string
	if err := json.Unmarshal(member.Tags, &tags); err != nil {
		return nil, fmt.Errorf("decode captured matching tags: %w", err)
	}
	effective, _, err := tagencoding.ProjectSaved(tags, member.TagEncoding)
	return effective, err
}

func MatchingCapturedTagSets(members []MatchingAcquisitionCapturedMember) ([]map[string][]string, error) {
	tagSets := make([]map[string][]string, 0, len(members))
	for _, member := range members {
		tags, err := member.EffectiveTags()
		if err != nil {
			return nil, err
		}
		tagSets = append(tagSets, tags)
	}
	return tagSets, nil
}

// MatchingQueryTagSets is only for routing the initial artist/album search.
// The temporary number hints never enter captured tags, scoring or publication.
func MatchingQueryTagSets(members []MatchingAcquisitionCapturedMember, captures []IncomingGroupingCapture) ([]map[string][]string, error) {
	sets, err := MatchingCapturedTagSets(members)
	if err != nil || len(sets) < 2 || len(captures) != len(sets) {
		return sets, err
	}
	byMember := make(map[uuid.UUID]string, len(captures))
	for _, capture := range captures {
		if capture.RootID != captures[0].RootID || path.Dir(capture.RelativePath) != path.Dir(captures[0].RelativePath) {
			return sets, nil
		}
		byMember[capture.VariantID] = capture.RelativePath
	}
	paths := make([]string, len(sets))
	for i, tags := range sets {
		if tags == nil {
			return sets, nil
		}
		for name, values := range tags {
			switch strings.ToUpper(strings.TrimSpace(name)) {
			case "TRACK", "TRACKNUMBER", "TRACK NUMBER", "TRACK_NUMBER":
				if slices.ContainsFunc(values, func(v string) bool { return strings.TrimSpace(v) != "" }) {
					return sets, nil
				}
			}
		}
		paths[i] = byMember[members[i].MemberID]
	}
	for i, number := range compilation.FilenameSequence(paths) {
		sets[i]["TRACKNUMBER"] = []string{number}
	}
	return sets, nil
}

func MatchingCapturedArtistFit(members []MatchingAcquisitionCapturedMember, artist string) (float64, bool, error) {
	if strings.TrimSpace(artist) == "" {
		return 0, false, nil
	}
	seen := make(map[uuid.UUID]bool, len(members))
	for _, member := range members {
		if member.MemberID == uuid.Nil {
			continue
		}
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
