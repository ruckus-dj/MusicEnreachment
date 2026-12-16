package service

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// IncomingCompilationOutcome describes the strength of the compilation evidence.
type IncomingCompilationOutcome string

const (
	IncomingCompilationExcluded        IncomingCompilationOutcome = "excluded"
	IncomingCompilationReview          IncomingCompilationOutcome = "review"
	IncomingCompilationStrongCandidate IncomingCompilationOutcome = "strong_candidate"
)

// IncomingCompilationAssessment describes a disjoint set of files evaluated
// together, not a grouping decision. Album is the normalized common title, if
// any; Disc is zero when not known. ReleaseMBID is set only for a shared release
// ID. Reason is a machine-readable explanation.
type IncomingCompilationAssessment struct {
	RootID      uuid.UUID                  `json:"root_id"`
	Folder      string                     `json:"folder"`
	Disc        int                        `json:"disc"`
	Album       string                     `json:"album,omitempty"`
	ReleaseMBID string                     `json:"release_mbid,omitempty"`
	Members     []uuid.UUID                `json:"members"`
	Outcome     IncomingCompilationOutcome `json:"outcome"`
	Reason      string                     `json:"reason"`
}

type incomingCompilationFile struct {
	id   uuid.UUID
	tags map[string][]string
	mbid string
}

// AssessIncomingCompilations evaluates ready captures before edition grouping.
// Each variant occurs once, in its canonical source folder, as in
// GroupIncomingFiles. It uses captured Tags, not the presentation overlay.
// This calculation neither mutates files nor changes groups.
func AssessIncomingCompilations(files []IncomingFile) ([]IncomingCompilationAssessment, error) {
	folders := make(map[incomingAnalysisFolder]map[int][]incomingCompilationFile)
	seen := make(map[uuid.UUID]struct{}, len(files))
	result := make([]IncomingCompilationAssessment, 0)
	for _, file := range files {
		if _, exists := seen[file.VariantID]; exists {
			return nil, fmt.Errorf("incoming file variant %s is duplicated", file.VariantID)
		}
		folder, err := incomingCompilationFolder(file)
		if err != nil {
			return nil, err
		}
		seen[file.VariantID] = struct{}{}
		tags := incomingCompilationTags(file.Tags)
		disc, invalidDisc, conflictingDisc := incomingCompilationPosition(tags["disc_number"])
		evidence := incomingCompilationFile{id: file.VariantID, tags: tags}
		switch {
		case folder.root == uuid.Nil:
			result = append(result, excludedIncomingCompilation(folder, disc, evidence, "unknown_source"))
		case conflictingDisc:
			result = append(result, excludedIncomingCompilation(folder, disc, evidence, "conflicting_disc_numbers"))
		case invalidDisc:
			result = append(result, excludedIncomingCompilation(folder, disc, evidence, "invalid_disc_number"))
		default:
			if folders[folder] == nil {
				folders[folder] = make(map[int][]incomingCompilationFile)
			}
			folders[folder][disc] = append(folders[folder][disc], evidence)
		}
	}
	for folder, discs := range folders {
		for disc, members := range discs {
			unknownInMixedDiscs := disc == 0 && len(discs) > 1
			result = append(result, assessIncomingCompilationDisc(folder, disc, members, unknownInMixedDiscs)...)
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

func incomingCompilationFolder(file IncomingFile) (incomingAnalysisFolder, error) {
	switch {
	case file.VariantID == uuid.Nil:
		return incomingAnalysisFolder{}, fmt.Errorf("incoming file variant ID is required")
	case file.CaptureAnalysisID == uuid.Nil:
		return incomingAnalysisFolder{}, fmt.Errorf("incoming file capture analysis ID is required")
	case len(file.Locations) == 0:
		return incomingAnalysisFolder{}, fmt.Errorf("incoming file %s has no current location", file.VariantID)
	}
	folder := incomingDirectFolder(file.Locations[0].RootID, file.Locations[0].RelativePath)
	for _, location := range file.Locations {
		if err := validateIncomingLocation(location); err != nil {
			return incomingAnalysisFolder{}, fmt.Errorf("incoming file %s location: %w", file.VariantID, err)
		}
		if candidate := incomingDirectFolder(location.RootID, location.RelativePath); candidate.less(folder) {
			folder = candidate
		}
	}
	return folder, nil
}

func incomingCompilationTags(tags map[string][]string) map[string][]string {
	fields := make(map[string][]string)
	for name, values := range tags {
		name = strings.ToUpper(strings.TrimSpace(name))
		field := incomingTagAliases[name]
		switch name {
		case "DISC", "DISCNUMBER", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER":
			field = "disc_number"
		case "TRACK", "TRACKNUMBER", "TRACK NUMBER", "TRACK_NUMBER":
			field = "track_number"
		case "COMPILATION", "TCMP":
			field = "compilation"
		}
		if field == "" {
			continue
		}
		for _, raw := range values {
			if value := normalizeIncomingTag(raw); value != "" {
				fields[field] = append(fields[field], value)
			}
		}
	}
	for field, values := range fields {
		slices.Sort(values)
		fields[field] = slices.Compact(values)
	}
	return fields
}

func assessIncomingCompilationDisc(
	folder incomingAnalysisFolder, disc int, files []incomingCompilationFile, unknownInMixedDiscs bool,
) []IncomingCompilationAssessment {
	result := make([]IncomingCompilationAssessment, 0)
	byMBID := make(map[string][]incomingCompilationFile)
	blockedAlbums := make(map[string]string)
	for _, file := range files {
		valid, invalid := incomingMBIDs(file.tags["release_mbid"])
		var reason string
		switch {
		case len(invalid) > 0 || slices.Contains(valid, uuid.Nil.String()):
			reason = "invalid_release_mbid"
		case len(valid) > 1:
			reason = "multiple_release_mbids"
		}
		if reason != "" {
			result = append(result, excludedIncomingCompilation(folder, disc, file, reason))
			for _, album := range file.tags["album"] {
				if blockedAlbums[album] == "" || reason < blockedAlbums[album] {
					blockedAlbums[album] = reason
				}
			}
			continue
		}
		if len(valid) == 1 {
			file.mbid = valid[0]
		}
		byMBID[file.mbid] = append(byMBID[file.mbid], file)
	}

	// Shared release IDs take precedence over title and edition heuristics.
	// A file without that ID cannot join an authoritative set by title alone.
	byAlbum := make(map[string][]incomingCompilationFile)
	anchoredAlbums := make(map[string]bool)
	for mbid, members := range byMBID {
		if mbid != "" && len(members) > 1 {
			assessment := assessIncomingCompilationSet(folder, disc, members, mbid, unknownInMixedDiscs)
			if reason := incomingCompilationBlockedReason(members, blockedAlbums); reason != "" {
				assessment.Outcome, assessment.Reason = IncomingCompilationExcluded, reason
			}
			result = append(result, assessment)
			for _, member := range members {
				for _, album := range member.tags["album"] {
					anchoredAlbums[album] = true
				}
			}
			continue
		}
		for _, file := range members {
			albums := file.tags["album"]
			if file.mbid != "" {
				for _, album := range albums {
					anchoredAlbums[album] = true
				}
			}
			switch len(albums) {
			case 0:
				result = append(result, excludedIncomingCompilation(folder, disc, file, "missing_album"))
			case 1:
				byAlbum[albums[0]] = append(byAlbum[albums[0]], file)
			default:
				result = append(result, excludedIncomingCompilation(folder, disc, file, "ambiguous_album"))
			}
		}
	}
	for album, members := range byAlbum {
		reason := blockedAlbums[album]
		mbids := make(map[string]bool)
		for _, file := range members {
			if file.mbid != "" {
				mbids[file.mbid] = true
			}
		}
		groups := [][]incomingCompilationFile{members}
		if len(mbids) > 1 {
			// Distinct valid releases are independent positions, not conflicts.
			groups = nil
			byEdition := make(map[string][]incomingCompilationFile)
			for _, file := range members {
				byEdition[file.mbid] = append(byEdition[file.mbid], file)
			}
			for _, group := range byEdition {
				groups = append(groups, group)
			}
		}
		for _, group := range groups {
			assessment := assessIncomingCompilationSet(folder, disc, group, "", unknownInMixedDiscs)
			if reason != "" {
				assessment.Outcome, assessment.Reason = IncomingCompilationExcluded, reason
			} else if anchoredAlbums[album] && assessment.Outcome != IncomingCompilationExcluded {
				assessment.Outcome, assessment.Reason = IncomingCompilationReview, "unresolved_release_mbid_membership"
			}
			result = append(result, assessment)
		}
	}
	return result
}

func incomingCompilationBlockedReason(files []incomingCompilationFile, blockedAlbums map[string]string) string {
	reason := ""
	for _, file := range files {
		for _, album := range file.tags["album"] {
			if candidate := blockedAlbums[album]; candidate != "" && (reason == "" || candidate < reason) {
				reason = candidate
			}
		}
	}
	return reason
}

func excludedIncomingCompilation(
	folder incomingAnalysisFolder, disc int, file incomingCompilationFile, reason string,
) IncomingCompilationAssessment {
	result := newIncomingCompilationAssessment(folder, disc, []incomingCompilationFile{file}, "")
	result.Outcome, result.Reason = IncomingCompilationExcluded, reason
	return result
}

func newIncomingCompilationAssessment(
	folder incomingAnalysisFolder, disc int, files []incomingCompilationFile, mbid string,
) IncomingCompilationAssessment {
	result := IncomingCompilationAssessment{RootID: folder.root, Folder: folder.dir, Disc: disc, ReleaseMBID: mbid}
	result.Members = make([]uuid.UUID, 0, len(files))
	albums := commonIncomingCompilationCredit(files, "album")
	if len(albums) == 1 {
		result.Album = albums[0]
	}
	for _, file := range files {
		result.Members = append(result.Members, file.id)
	}
	sort.Slice(result.Members, func(i, j int) bool { return result.Members[i].String() < result.Members[j].String() })
	return result
}

func assessIncomingCompilationSet(
	folder incomingAnalysisFolder, disc int, files []incomingCompilationFile, mbid string, unknownInMixedDiscs bool,
) IncomingCompilationAssessment {
	result := newIncomingCompilationAssessment(folder, disc, files, mbid)
	result.Outcome, result.Reason = incomingCompilationDecision(files, mbid, unknownInMixedDiscs)
	return result
}

func incomingCompilationDecision(
	files []incomingCompilationFile, mbid string, unknownInMixedDiscs bool,
) (IncomingCompilationOutcome, string) {
	if len(files) < 2 {
		return IncomingCompilationExcluded, "no_other_album_members"
	}
	if reason := incomingCompilationEditionConflict(files); reason != "" {
		return IncomingCompilationExcluded, reason
	}
	sequence, positionConflict := incomingCompilationSequence(files)
	if positionConflict != "" {
		return IncomingCompilationExcluded, positionConflict
	}
	var artist []string
	var differentArtists, missingArtist bool
	for _, file := range files {
		credit := file.tags["artist"]
		switch {
		case len(credit) == 0:
			missingArtist = true
		case artist == nil:
			artist = credit
		case !slices.Equal(artist, credit):
			differentArtists = true
		}
	}
	if !differentArtists {
		if missingArtist {
			return IncomingCompilationReview, "missing_track_artist"
		}
		return IncomingCompilationExcluded, "same_track_artist"
	}
	if unknownInMixedDiscs {
		return IncomingCompilationReview, "missing_disc_number"
	}
	return incomingCompilationHeuristic(files, sequence, missingArtist, mbid != "")
}

func incomingCompilationEditionConflict(files []incomingCompilationFile) string {
	for _, field := range []string{"release_mbid", "catalog", "country", "date"} {
		var known string
		for _, file := range files {
			values := file.tags[field]
			if field == "release_mbid" {
				if file.mbid == "" {
					continue
				}
				values = []string{file.mbid}
			}
			for _, value := range values {
				switch {
				case known == "", known == value:
					known = value
				case field == "date" && incomingCompilationDatePrefix(known, value):
					known = value
				case field == "date" && incomingCompilationDatePrefix(value, known):
					// Keep the most specific known date for subsequent comparisons.
				default:
					return "conflicting_" + field
				}
			}
		}
	}
	return ""
}

func incomingCompilationDatePrefix(shorter, longer string) bool {
	return strings.HasPrefix(longer, shorter+"-") &&
		librarymetadata.ValidPartialDate(shorter) && librarymetadata.ValidPartialDate(longer)
}

func incomingCompilationPosition(values []string) (position int, invalid, conflicting bool) {
	// Number and number/total tags carry the same position; the total is not
	// used to infer missing tracks or to decide edition identity.
	for _, value := range values {
		head, total, hasTotal := strings.Cut(value, "/")
		number, err := strconv.Atoi(strings.TrimSpace(head))
		if err != nil || number < 1 {
			invalid = true
			continue
		}
		if hasTotal {
			count, err := strconv.Atoi(strings.TrimSpace(total))
			invalid = invalid || err != nil || count < number
		}
		if position != 0 && position != number {
			return 0, invalid, true
		}
		position = number
	}
	return position, invalid, false
}

func incomingCompilationSequence(files []incomingCompilationFile) (bool, string) {
	seen := make(map[int]bool, len(files))
	complete := true
	var duplicate bool
	for _, file := range files {
		position, invalid, conflicting := incomingCompilationPosition(file.tags["track_number"])
		if conflicting {
			return false, "conflicting_track_numbers"
		}
		if position == 0 {
			complete = false
			continue
		}
		duplicate = duplicate || seen[position]
		seen[position] = true
		complete = complete && !invalid && position <= len(files)
	}
	if duplicate {
		return false, "duplicate_track_number"
	}
	return complete, ""
}

func incomingCompilationHeuristic(
	files []incomingCompilationFile, sequence, missingArtist, sharedMBID bool,
) (IncomingCompilationOutcome, string) {
	var marked, unmarked, invalidFlag, invalidDate bool
	for _, file := range files {
		for _, flag := range file.tags["compilation"] {
			switch flag {
			case "1", "true", "yes":
				marked = true
			case "0", "false", "no":
				unmarked = true
			default:
				invalidFlag = true
			}
		}
		for _, date := range file.tags["date"] {
			invalidDate = invalidDate || !librarymetadata.ValidPartialDate(date)
		}
	}
	switch {
	case marked && unmarked:
		return IncomingCompilationExcluded, "conflicting_compilation_flags"
	case unmarked:
		return IncomingCompilationExcluded, "explicitly_not_compilation"
	case invalidFlag:
		return IncomingCompilationReview, "invalid_compilation_flag"
	case invalidDate:
		return IncomingCompilationReview, "invalid_release_date"
	case missingArtist:
		return IncomingCompilationReview, "missing_track_artist"
	}
	albums := commonIncomingCompilationCredit(files, "album")
	if len(albums) != 1 {
		if len(albums) == 0 && albums != nil {
			return IncomingCompilationReview, "missing_album"
		}
		return IncomingCompilationReview, "ambiguous_album"
	}
	if marked {
		if sharedMBID {
			return IncomingCompilationStrongCandidate, "shared_release_mbid"
		}
		return IncomingCompilationStrongCandidate, "explicit_compilation"
	}
	albumArtist := commonIncomingCompilationCredit(files, "album_artist")
	if albumArtist == nil {
		repeated := false
		for _, file := range files {
			repeated = repeated || slices.Equal(file.tags["album_artist"], file.tags["artist"])
		}
		if repeated {
			return IncomingCompilationReview, "album_artist_repeats_track_artist"
		}
	}
	if incomingCompilationHasSharedPerformer(files, albumArtist) {
		return IncomingCompilationExcluded, "shared_track_performer"
	}
	if albumArtist == nil {
		return IncomingCompilationReview, "inconsistent_album_artist"
	}
	if !sequence {
		return IncomingCompilationReview, "incomplete_track_sequence"
	}
	return IncomingCompilationStrongCandidate, "continuous_track_sequence"
}

func commonIncomingCompilationCredit(files []incomingCompilationFile, field string) []string {
	credit := files[0].tags[field]
	for _, file := range files[1:] {
		if !slices.Equal(file.tags[field], credit) {
			return nil
		}
	}
	// An absent credit on every file is an exact agreement, not a conflict.
	if credit == nil {
		return []string{}
	}
	return credit
}

func incomingCompilationHasSharedPerformer(files []incomingCompilationFile, albumArtist []string) bool {
	albumPerformers := incomingCompilationPerformers(albumArtist)
	shared := incomingCompilationPerformers(files[0].tags["artist"])
	allTracksCreditAlbumPerformer := true
	for _, file := range files {
		performers := incomingCompilationPerformers(file.tags["artist"])
		for name := range shared {
			if !performers[name] {
				delete(shared, name)
			}
		}
		hasAlbumPerformer := false
		for name := range performers {
			hasAlbumPerformer = hasAlbumPerformer || albumPerformers[name]
		}
		allTracksCreditAlbumPerformer = allTracksCreditAlbumPerformer && hasAlbumPerformer
	}
	return len(shared) > 0 || allTracksCreditAlbumPerformer
}

// Joined credits are only used as a collaboration guard. Never turn these
// guessed components into artist tags or identities.
var incomingCompilationCreditJoiners = strings.NewReplacer(
	" feat. ", "\x00", " feat ", "\x00", " ft. ", "\x00", " ft ", "\x00", " featuring ", "\x00",
	" & ", "\x00", " and ", "\x00", " with ", "\x00", " x ", "\x00", " + ", "\x00", " / ", "\x00", ", ", "\x00",
)

func incomingCompilationPerformers(credits []string) map[string]bool {
	result := make(map[string]bool, len(credits))
	for _, credit := range credits {
		result[credit] = true
		for _, name := range strings.Split(incomingCompilationCreditJoiners.Replace(credit), "\x00") {
			if name = strings.TrimSpace(name); name != "" {
				result[name] = true
			}
		}
	}
	return result
}
