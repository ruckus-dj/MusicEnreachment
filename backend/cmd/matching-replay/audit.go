package main

import (
	"errors"
	"maps"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Keep file and recording identities in memory only. The report contains
// counts over a closed vocabulary, never metadata or provider identifiers.
type editionAudit struct {
	recordings map[uuid.UUID]string
	counts     map[string]int
}

func auditEdition(input persistence.RecoveryDiagnosticInput, release persistence.MatchingRelease, assignments []service.MatchingLayoutAssignment, edges []service.MatchingInput) (editionAudit, error) {
	a := editionAudit{make(map[uuid.UUID]string), make(map[string]int)}
	header, err := service.RecoveryLocalHeader(release.ProviderKey, release.Fields)
	if err != nil {
		return editionAudit{}, err
	}
	tags := make(map[uuid.UUID]map[string][]string)
	for i, member := range input.Intent.CapturedMembers {
		tags[member.MemberID] = input.Tags[i]
	}
	tracks := make(map[uuid.UUID]persistence.MatchingReleaseTrack)
	for _, track := range release.Tracks {
		tracks[track.ID] = track
	}
	selected := make(map[uuid.UUID]persistence.MatchingReleaseTrack)
	for _, pair := range assignments {
		if track, ok := tracks[pair.ProviderTrackID]; ok {
			selected[pair.FileMemberID] = track
		}
	}
	for _, edge := range edges {
		track, ok := selected[edge.FileID]
		if !ok || track.Medium != edge.Medium || track.Position != edge.Track {
			continue
		}
		delete(selected, edge.FileID)
		a.recordings[edge.FileID] = edge.RecordingID
		in := edge.AssignmentInput
		dates, catalog := policy.ReleaseRankHints(tags[edge.FileID])
		a.counts["date_"+dateDifference(dates, header.Date)]++
		a.counts["catalog_"+textDifference(service.MatchingTextPair{Source: catalog, Candidate: header.CatalogNumbers})]++
		a.counts["album_"+textDifference(in.ReleaseTitle)]++
		a.counts["title_"+textDifference(in.RecordingTitle)]++
		a.counts["artist_"+textDifference(in.RecordingArtist)]++
		a.counts["release_id_"+idDifference(edge.SourceReleaseMBIDs, edge.ReleaseID)]++
		a.counts["recording_id_"+idDifference(edge.SourceRecordingMBIDs, edge.RecordingID)]++
		if mismatch(in.TrackTotal, in.CandidateTrackTotal) || mismatch(in.DiscTotal, in.CandidateDiscTotal) {
			a.counts["total_conflict"]++
		}
		expected, actual := in.RecordingExpectedDurationSeconds, in.RecordingActualDurationSeconds
		switch {
		case expected == nil || actual == nil:
			a.counts["duration_missing"]++
		case math.Abs(*expected-*actual) <= 2:
			a.counts["duration_within_2s"]++
		default:
			a.counts["duration_over_2s"]++
		}
	}
	if len(a.recordings) != len(assignments) {
		return editionAudit{}, errors.New("missing selected recovery edge")
	}
	return a, nil
}

func dateDifference(dates []string, candidate string) string {
	if len(dates) != 1 {
		return "unavailable"
	}
	source := strings.TrimSpace(dates[0])
	if !validDate(source) || !validDate(candidate) {
		return "unavailable"
	}
	if source == candidate {
		return "equal"
	}
	if source[:4] != candidate[:4] {
		return "different_year"
	}
	if strings.HasPrefix(source, candidate+"-") || strings.HasPrefix(candidate, source+"-") {
		return "different_precision"
	}
	return "same_year"
}

func validDate(value string) bool {
	for _, layout := range []string{"2006", "2006-01", "2006-01-02"} {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func mismatch(a, b *int) bool {
	return a != nil && b != nil && *a != *b
}

func idDifference(ids []string, selected string) string {
	switch {
	case len(ids) == 0:
		return "missing"
	case len(ids) == 1 && ids[0] == selected:
		return "equal"
	default:
		return "conflict"
	}
}

// These labels describe differences, not extra equivalences for matching.
func textDifference(pair service.MatchingTextPair) string {
	left := compilation.Normalize(strings.Join(pair.Source, " "))
	right := compilation.Normalize(strings.Join(pair.Candidate, " "))
	if left == "" || right == "" {
		return "missing"
	}
	if left == right {
		return "equal"
	}
	compact := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsPunct(r) || unicode.IsSpace(r) {
				return -1
			}
			return r
		}, s)
	}
	if compact(left) == compact(right) {
		return "spacing_or_punctuation"
	}
	if strings.Contains(left, right) || strings.Contains(right, left) {
		return "one_contains_other"
	}
	if strings.ContainsFunc(left, cyrillic) != strings.ContainsFunc(right, cyrillic) {
		return "cyrillic_only_on_one_side"
	}
	return "different"
}

func cyrillic(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }

func (r *combinedReport) auditGroup(category string, editions []editionAudit) {
	if r.Audit == nil {
		r.Audit = make(map[string]map[string]int)
	}
	counts := r.Audit[category]
	if counts == nil {
		counts = make(map[string]int)
		r.Audit[category] = counts
	}
	same := true
	for _, edition := range editions {
		for key, n := range edition.counts {
			counts[key] += n
		}
		same = same && maps.Equal(editions[0].recordings, edition.recordings)
	}
	if len(editions) > 1 {
		if same {
			counts["groups_identical_recordings"]++
		} else {
			counts["groups_different_assignments"]++
		}
	}
}
