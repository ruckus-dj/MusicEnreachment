package service

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// IncomingAlbumSequenceOutcome describes the strength of the album sequence evidence.
type IncomingAlbumSequenceOutcome string

const (
	IncomingAlbumSequenceExcluded        IncomingAlbumSequenceOutcome = "excluded"
	IncomingAlbumSequenceReview          IncomingAlbumSequenceOutcome = "review"
	IncomingAlbumSequenceStrongCandidate IncomingAlbumSequenceOutcome = "strong_candidate"
)

// IncomingAlbumSequenceAssessment describes a disjoint set of files evaluated
// together, not a grouping decision. Album is the normalized common title, if
// any; Disc is zero when not known. ReleaseMBID is the sole known valid release
// ID, if any. Reason is a machine-readable explanation.
type IncomingAlbumSequenceAssessment struct {
	RootID      uuid.UUID                    `json:"root_id"`
	Folder      string                       `json:"folder"`
	Disc        int                          `json:"disc"`
	Album       string                       `json:"album,omitempty"`
	ReleaseMBID string                       `json:"release_mbid,omitempty"`
	Members     []domain.IncomingMemberID    `json:"members"`
	Outcome     IncomingAlbumSequenceOutcome `json:"outcome"`
	Reason      string                       `json:"reason"`
}

type incomingAlbumSequenceFile struct {
	id           domain.IncomingMemberID
	tags         map[string][]string
	relativePath string
}

// AssessIncomingAlbumSequences evaluates each canonical direct folder and disc
// as a whole. It uses captured Tags, not the presentation overlay.
// This calculation neither mutates files nor changes groups.
func AssessIncomingAlbumSequences(files []IncomingFile) ([]IncomingAlbumSequenceAssessment, error) {
	folders := make(map[incomingAnalysisFolder]map[int][]incomingAlbumSequenceFile)
	seen := make(map[domain.IncomingMemberID]struct{}, len(files))
	result := make([]IncomingAlbumSequenceAssessment, 0)
	for _, file := range files {
		if _, exists := seen[domain.MediaMember(file.VariantID)]; exists {
			return nil, fmt.Errorf("incoming file variant %s is duplicated", domain.MediaMember(file.VariantID))
		}
		folder, err := incomingAlbumSequenceFolder(file)
		if err != nil {
			return nil, err
		}
		seen[domain.MediaMember(file.VariantID)] = struct{}{}
		tags := incomingAlbumSequenceTags(file.Tags)
		disc, invalidDisc, conflictingDisc := compilation.Position(tags["disc_number"])
		evidence := incomingAlbumSequenceFile{
			id: domain.MediaMember(file.VariantID), tags: tags, relativePath: incomingAlbumSequencePath(folder, file.Locations),
		}
		var reason string
		switch {
		case folder.root == uuid.Nil:
			reason = "unknown_source"
		case conflictingDisc:
			reason = "conflicting_disc_numbers"
		case invalidDisc:
			reason = "invalid_disc_number"
		}
		if reason != "" {
			assessment := assessIncomingAlbumSequenceDisc(folder, disc, []incomingAlbumSequenceFile{evidence})
			assessment.Outcome, assessment.Reason = IncomingAlbumSequenceExcluded, reason
			result = append(result, assessment)
			continue
		}
		if folders[folder] == nil {
			folders[folder] = make(map[int][]incomingAlbumSequenceFile)
		}
		folders[folder][disc] = append(folders[folder][disc], evidence)
	}
	for folder, discs := range folders {
		for disc, members := range discs {
			result = append(result, assessIncomingAlbumSequenceDisc(folder, disc, members))
		}
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := result[i], result[j]
		if a.RootID != b.RootID {
			return a.RootID.String() < b.RootID.String()
		}
		if a.Folder != b.Folder {
			return a.Folder < b.Folder
		}
		if a.Disc != b.Disc {
			return a.Disc < b.Disc
		}
		if a.Album != b.Album {
			return a.Album < b.Album
		}
		return a.Members[0].String() < b.Members[0].String()
	})
	return result, nil
}

func incomingAlbumSequenceFolder(file IncomingFile) (incomingAnalysisFolder, error) {
	switch {
	case file.CaptureAnalysisID == uuid.Nil:
		return incomingAnalysisFolder{}, fmt.Errorf("incoming file capture analysis ID is required")
	case len(file.Locations) == 0:
		return incomingAnalysisFolder{}, fmt.Errorf("incoming file %s has no current location", domain.MediaMember(file.VariantID))
	}
	folder := incomingDirectFolder(file.Locations[0].RootID, file.Locations[0].RelativePath)
	for _, location := range file.Locations {
		if err := validateIncomingLocation(location); err != nil {
			return incomingAnalysisFolder{}, fmt.Errorf("incoming file %s location: %w", domain.MediaMember(file.VariantID), err)
		}
		if candidate := incomingDirectFolder(location.RootID, location.RelativePath); candidate.less(folder) {
			folder = candidate
		}
	}
	return folder, nil
}

func incomingAlbumSequencePath(folder incomingAnalysisFolder, locations []IncomingLocation) string {
	var relativePath string
	for _, location := range locations {
		if incomingDirectFolder(location.RootID, location.RelativePath) != folder {
			continue
		}
		if relativePath != "" && location.RelativePath != relativePath {
			return ""
		}
		relativePath = location.RelativePath
	}
	return relativePath
}

func incomingAlbumSequenceTags(tags map[string][]string) map[string][]string {
	fields := make(map[string][]string)
	for name, values := range tags {
		name = strings.ToUpper(strings.TrimSpace(name))
		field := incomingTagAliases[name]
		switch name {
		case "DISC", "DISCNUMBER", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER":
			field = "disc_number"
		case "TRACK", "TRACKNUMBER", "TRACK NUMBER", "TRACK_NUMBER":
			field = "track_number"
		}
		switch field {
		case "album", "release_mbid", "disc_number", "track_number":
			fields[field] = append(fields[field], values...)
		}
	}
	for field, values := range fields {
		fields[field] = compilation.Credits(values)
	}
	return fields
}

func assessIncomingAlbumSequenceDisc(
	folder incomingAnalysisFolder, disc int, files []incomingAlbumSequenceFile,
) IncomingAlbumSequenceAssessment {
	result := IncomingAlbumSequenceAssessment{
		RootID: folder.root, Folder: folder.dir, Disc: disc,
		Members: make([]domain.IncomingMemberID, 0, len(files)),
	}
	var missingAlbum, ambiguousAlbum, conflictingMBID, multipleMBIDs bool
	var album, releaseMBID string
	for _, file := range files {
		result.Members = append(result.Members, file.id)
		albums := file.tags["album"]
		switch {
		case len(albums) == 0:
			missingAlbum = true
		case len(albums) > 1:
			ambiguousAlbum = true
		case album == "":
			album = albums[0]
		case album != albums[0]:
			ambiguousAlbum = true
		}
		// Malformed values are reported by ordinary MBID diagnostics, not used as release evidence.
		valid, _ := incomingMBIDs(file.tags["release_mbid"])
		valid = slices.DeleteFunc(valid, func(id string) bool { return id == uuid.Nil.String() })
		multipleMBIDs = multipleMBIDs || len(valid) > 1
		for _, mbid := range valid {
			if releaseMBID == "" {
				releaseMBID = mbid
			} else if releaseMBID != mbid {
				conflictingMBID = true
			}
		}
	}
	sort.Slice(result.Members, func(i, j int) bool { return result.Members[i].String() < result.Members[j].String() })
	if !missingAlbum && !ambiguousAlbum {
		result.Album = album
	}
	if !conflictingMBID {
		result.ReleaseMBID = releaseMBID
	}

	result.Outcome = IncomingAlbumSequenceExcluded
	switch {
	case multipleMBIDs:
		result.Reason = "multiple_release_mbids"
	case conflictingMBID:
		result.Reason = "conflicting_release_mbid"
	case missingAlbum:
		result.Reason = "missing_album"
	case ambiguousAlbum:
		result.Reason = "ambiguous_album"
	case len(files) < 2:
		result.Reason = "no_other_album_members"
	default:
		result.Outcome, result.Reason = assessIncomingTrackNumbers(files)
	}
	return result
}

func assessIncomingTrackNumbers(files []incomingAlbumSequenceFile) (IncomingAlbumSequenceOutcome, string) {
	if !slices.ContainsFunc(files, func(f incomingAlbumSequenceFile) bool { return len(f.tags["track_number"]) != 0 }) {
		paths := make([]string, len(files))
		for i, file := range files {
			paths[i] = file.relativePath
		}
		if compilation.FilenameSequence(paths) == nil {
			return IncomingAlbumSequenceReview, "incomplete_track_sequence"
		}
		return IncomingAlbumSequenceStrongCandidate, "continuous_track_sequence"
	}
	seen := make(map[int]bool, len(files))
	complete := true
	var duplicate bool
	for _, file := range files {
		position, invalid, conflicting := compilation.Position(file.tags["track_number"])
		if conflicting {
			return IncomingAlbumSequenceExcluded, "conflicting_track_numbers"
		}
		if position == 0 {
			complete = false
			continue
		}
		duplicate = duplicate || seen[position]
		seen[position] = true
		complete = complete && !invalid && position <= len(files)
	}
	switch {
	case duplicate:
		return IncomingAlbumSequenceExcluded, "duplicate_track_number"
	case !complete:
		return IncomingAlbumSequenceReview, "incomplete_track_sequence"
	default:
		return IncomingAlbumSequenceStrongCandidate, "continuous_track_sequence"
	}
}
