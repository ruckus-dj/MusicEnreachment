package main

import (
	"errors"
	"maps"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Keep file and recording identities in memory only. The report contains
// counts over a closed vocabulary, never metadata or provider identifiers.
type editionAudit struct {
	recordings map[domain.MediaVariantID]string
	counts     map[string]int
}

func auditEdition(input persistence.RecoveryDiagnosticInput, release catalogdb.MatchingRelease, assignments []service.MatchingLayoutAssignment, edges []service.MatchingInput) (editionAudit, error) {
	a := editionAudit{make(map[domain.MediaVariantID]string), make(map[string]int)}
	header, err := mbcatalog.RecoveryLocalHeader(release.ProviderKey, release.Fields)
	if err != nil {
		return editionAudit{}, err
	}
	tags := make(map[domain.MediaVariantID]map[string][]string)
	for i, member := range input.Intent.CapturedMembers {
		tags[member.MemberID] = input.Tags[i]
	}
	tracks := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack)
	for _, track := range release.Tracks {
		tracks[track.ID] = track
	}
	selected := make(map[domain.MediaVariantID]catalogdb.MatchingReleaseTrack)
	for _, pair := range assignments {
		if track, ok := tracks[pair.ProviderTrackID]; ok {
			selected[pair.FileMemberID] = track
		}
	}
	for _, edge := range edges {
		track, ok := selected[edge.FileID]
		if !ok || edge.ReleaseID != release.ProviderKey || track.Medium != edge.Medium || track.Position != edge.Track {
			continue
		}
		delete(selected, edge.FileID)
		a.recordings[edge.FileID] = edge.RecordingID
		in := edge.AssignmentInput
		for _, factor := range edge.AssignmentScore.Factors {
			if factor.Component != matching.MatchingRecordingTitle && factor.Component != matching.MatchingReleaseTitle {
				continue
			}
			if factor.State != matching.MatchingFactorAvailable {
				continue
			}
			key := string(factor.Component)
			if factor.SourceNormalized != factor.CandidateNormalized {
				a.counts[key+"_"+differenceKind(factor.SourceNormalized, factor.CandidateNormalized)]++
			}
			switch {
			case factor.SourceNormalized == factor.CandidateNormalized:
				a.counts[key+"_normalized"]++
			case factor.TransliteratedSourceNormalized != "" && factor.TransliteratedSourceNormalized == factor.TransliteratedCandidateNormalized:
				a.counts[key+"_transliterated"]++
			case factor.Value < 0.5:
				a.counts[key+"_below_half"]++
			default:
				a.counts[key+"_similar"]++
			}
		}
		dates, catalog := policy.ReleaseRankHints(tags[edge.FileID])
		a.counts["date_"+dateDifference(dates, header.Date)]++
		a.counts["catalog_"+textDifference(matching.MatchingTextPair{Source: catalog, Candidate: header.CatalogNumbers})]++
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

// Classification only: never strip version or contributor terms when scoring.
func differenceKind(source, candidate string) string {
	remixes := func(value string) string {
		return strings.ReplaceAll(" "+value+" ", " remixes ", " remix ")
	}
	if remixes(source) == remixes(candidate) {
		return "remix_plural"
	}
	sourceTokens, candidateTokens := strings.Fields(source), strings.Fields(candidate)
	if len(sourceTokens) == len(candidateTokens) {
		remaining := make(map[string]int)
		for i, word := range sourceTokens {
			remaining[word]++
			remaining[candidateTokens[i]]--
		}
		same := true
		for _, n := range remaining {
			same = same && n == 0
		}
		if same {
			return "word_order"
		}
	}
	for _, marker := range []string{"remix", "mix", "live", "remastered", "remaster", "edit", "version", "instrumental", "acoustic", "feat", "featuring", "ft"} {
		has := func(s string) bool { return strings.Contains(" "+s+" ", " "+marker+" ") }
		if has(source) != has(candidate) {
			if has(source) {
				return "source_marker_" + marker
			}
			return "provider_marker_" + marker
		}
	}
	if strings.ReplaceAll(source, " ", "") == strings.ReplaceAll(candidate, " ", "") {
		return "word_boundaries"
	}
	if strings.Contains(source, candidate) || strings.Contains(candidate, source) {
		return "extra_text"
	}
	if strings.ContainsFunc(source, unicode.IsLetter) && strings.ContainsFunc(candidate, unicode.IsLetter) {
		for _, script := range []*unicode.RangeTable{unicode.Latin, unicode.Cyrillic, unicode.Han, unicode.Hangul, unicode.Katakana, unicode.Hiragana} {
			has := func(r rune) bool { return unicode.Is(script, r) }
			if strings.ContainsFunc(source, has) != strings.ContainsFunc(candidate, has) {
				return "different_scripts"
			}
		}
	}
	return "other_text"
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
func textDifference(pair matching.MatchingTextPair) string {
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
