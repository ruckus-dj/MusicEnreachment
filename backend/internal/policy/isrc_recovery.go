package policy

import (
	"regexp"
	"sort"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

var recoveryISRC = regexp.MustCompile(`^([A-Z]{2}[A-Z0-9]{3}[0-9]{7}|[A-Z]{2}-[A-Z0-9]{3}-[0-9]{2}-[0-9]{5})$`)

const recoveryISRCQueryCodeLimit = 10

// ISRCPosition is a catalog track position. Within an edition, the medium and
// position identify the slot even when a recording appears more than once.
// A usable position has both IDs and nonnegative coordinates.
type ISRCPosition struct {
	ReleaseID, RecordingID string
	Medium, Position       int
	Codes                  []string
}

// ISRCRecoveryCandidate summarizes matching evidence for one edition. Files,
// Positions and Codes count distinct matches; Coverage counts the maximum
// number of file–position pairs that can coexist one-to-one.
type ISRCRecoveryCandidate struct {
	ReleaseID                         string
	Files, Positions, Codes, Coverage int
}

// ISRCRecoveryPlan reports missing local codes, all editions with evidence and
// an optional bounded recording search for the first missing codes.
type ISRCRecoveryPlan struct {
	MissingCodes    []string
	OmittedCodes    int
	Candidates      []ISRCRecoveryCandidate
	RecordingSearch *TypedFallbackQueryStage
}

// RecoveryISRCCodes returns distinct valid ISRC and TSRC values in first-seen
// order, normalized to uppercase without hyphens.
func RecoveryISRCCodes(tags map[string][]string) []string {
	values, _ := fallbackTagValues(tags, "ISRC", "TSRC")
	codes := make([]string, 0, len(values))
	for _, value := range values {
		if code := normalizeRecoveryISRC(value); code != "" {
			codes = append(codes, code)
		}
	}
	return textnorm.StableUniqueValues(codes)
}

type isrcSlot struct {
	medium, position int
}

type isrcEditionEvidence struct {
	files     map[int]map[isrcSlot]struct{}
	positions map[isrcSlot]struct{}
	codes     map[string]struct{}
}

// PlanISRCRecovery compares the tags of each input file with local catalog
// positions. It sorts missing codes lexically and candidates by decreasing
// coverage, then by release ID. It neither selects an edition nor assigns files.
func PlanISRCRecovery(tags []map[string][]string, positions []ISRCPosition) ISRCRecoveryPlan {
	filesByCode := make(map[string][]int)
	for file, fileTags := range tags {
		for _, code := range RecoveryISRCCodes(fileTags) {
			filesByCode[code] = append(filesByCode[code], file)
		}
	}

	found := make(map[string]bool)
	editions := make(map[string]*isrcEditionEvidence)
	for _, position := range positions {
		hasIdentity := strings.TrimSpace(position.ReleaseID) != "" && strings.TrimSpace(position.RecordingID) != ""
		if !hasIdentity || position.Medium < 0 || position.Position < 0 {
			continue
		}
		slot := isrcSlot{medium: position.Medium, position: position.Position}
		for _, value := range position.Codes {
			code := normalizeRecoveryISRC(value)
			files := filesByCode[code]
			if len(files) == 0 {
				continue
			}
			found[code] = true
			evidence := editions[position.ReleaseID]
			if evidence == nil {
				evidence = &isrcEditionEvidence{
					files:     make(map[int]map[isrcSlot]struct{}),
					positions: make(map[isrcSlot]struct{}),
					codes:     make(map[string]struct{}),
				}
				editions[position.ReleaseID] = evidence
			}
			evidence.positions[slot] = struct{}{}
			evidence.codes[code] = struct{}{}
			for _, file := range files {
				if evidence.files[file] == nil {
					evidence.files[file] = make(map[isrcSlot]struct{})
				}
				evidence.files[file][slot] = struct{}{}
			}
		}
	}

	plan := ISRCRecoveryPlan{
		MissingCodes: make([]string, 0),
		Candidates:   make([]ISRCRecoveryCandidate, 0, len(editions)),
	}
	for code := range filesByCode {
		if !found[code] {
			plan.MissingCodes = append(plan.MissingCodes, code)
		}
	}
	sort.Strings(plan.MissingCodes)
	if len(plan.MissingCodes) > 0 {
		codes := plan.MissingCodes[:min(len(plan.MissingCodes), recoveryISRCQueryCodeLimit)]
		plan.OmittedCodes = len(plan.MissingCodes) - len(codes)
		plan.RecordingSearch = &TypedFallbackQueryStage{
			Kind:  "track",
			Query: fallbackFieldQuery("isrc", codes),
			Limit: recoverySearchLimit,
		}
	}
	for releaseID, evidence := range editions {
		plan.Candidates = append(plan.Candidates, ISRCRecoveryCandidate{
			ReleaseID: releaseID,
			Files:     len(evidence.files),
			Positions: len(evidence.positions),
			Codes:     len(evidence.codes),
			Coverage:  isrcCoverage(evidence.files),
		})
	}
	sort.Slice(plan.Candidates, func(i, j int) bool {
		left, right := plan.Candidates[i], plan.Candidates[j]
		if left.Coverage != right.Coverage {
			return left.Coverage > right.Coverage
		}
		return left.ReleaseID < right.ReleaseID
	})
	return plan
}

func normalizeRecoveryISRC(value string) string {
	code := strings.ToUpper(strings.TrimSpace(value))
	if !recoveryISRC.MatchString(code) {
		return ""
	}
	return strings.ReplaceAll(code, "-", "")
}

func isrcCoverage(files map[int]map[isrcSlot]struct{}) int {
	matchedFiles := make(map[isrcSlot]int)
	var augment func(int, map[isrcSlot]bool) bool
	// Re-route existing matches when that lets another file use a slot.
	augment = func(file int, visited map[isrcSlot]bool) bool {
		for slot := range files[file] {
			if visited[slot] {
				continue
			}
			visited[slot] = true
			current, occupied := matchedFiles[slot]
			if !occupied || augment(current, visited) {
				matchedFiles[slot] = file
				return true
			}
		}
		return false
	}
	for file := range files {
		augment(file, make(map[isrcSlot]bool))
	}
	return len(matchedFiles)
}
