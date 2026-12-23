package service

import (
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

// matchingRetrievalCandidate is the neutral catalog material used before full
// release hydration. It deliberately carries no recording or duration evidence.
type MatchingRetrievalCandidate struct {
	ID             string
	Title          string
	Disambiguation string
	Date           string
	ArtistCredit   string
	ArtistCredits  []string
	CatalogNumbers []string
}

type matchingRetrievalRank struct {
	ReleaseID    string
	Score        *big.Rat
	ExactMatches int
}

type matchingRetrievalSourceFile struct {
	id     uuid.UUID
	fields map[string][]string
}

// MatchingArtistFit averages one full-value comparison per captured file.
// Missing artist fields are excluded, and all source values are concatenated
// before comparison (never individually maximized).
func MatchingArtistFit(captured []persistence.MatchingAcquisitionCapturedMember, artistCredit string) (float64, bool, error) {
	return persistence.MatchingCapturedArtistFit(captured, artistCredit)
}

// matchingRetrievalSourceFiles decodes the frozen capture once so every
// candidate is compared against identical source evidence.
func matchingRetrievalSourceFiles(captured []persistence.MatchingAcquisitionCapturedMember) ([]matchingRetrievalSourceFile, error) {
	files := make([]matchingRetrievalSourceFile, 0, len(captured))
	seenFiles := make(map[uuid.UUID]struct{}, len(captured))
	for _, member := range captured {
		if member.MemberID == uuid.Nil || len(member.Tags) == 0 {
			return nil, fmt.Errorf("matching retrieval capture is incomplete")
		}
		if _, exists := seenFiles[member.MemberID]; exists {
			return nil, fmt.Errorf("matching retrieval capture contains duplicate member id %q", member.MemberID)
		}
		seenFiles[member.MemberID] = struct{}{}
		tags, err := member.EffectiveTags()
		if err != nil {
			return nil, fmt.Errorf("decode captured metadata for matching retrieval: %w", err)
		}
		fields := matchingSourceFields(tags)
		fields["date"], fields["catalog_number"] = policy.ReleaseRankHints(tags)
		files = append(files, matchingRetrievalSourceFile{id: member.MemberID, fields: fields})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].id.String() < files[j].id.String() })
	return files, nil
}

// matchingRetrievalRankFor evaluates one candidate against the complete group
// evidence. It is shared by the runtime shortlist and the pure experiment.
func matchingRetrievalRankFor(files []matchingRetrievalSourceFile, candidate MatchingRetrievalCandidate) (matchingRetrievalRank, error) {
	id, err := canonicalMBID(candidate.ID)
	if err != nil {
		return matchingRetrievalRank{}, fmt.Errorf("matching retrieval candidate id is invalid")
	}
	rank := matchingRetrievalRank{
		ReleaseID: id, Score: new(big.Rat),
	}
	artistValues := candidate.ArtistCredits
	if len(artistValues) == 0 && strings.TrimSpace(candidate.ArtistCredit) != "" {
		artistValues = []string{candidate.ArtistCredit}
	}
	for _, file := range files {
		var textTotal big.Rat
		textCount := 0
		artistFactor, err := matching.TextFactor(matching.MatchingReleaseArtist, matching.MatchingTextPair{Source: file.fields["album_artist"], Candidate: artistValues})
		if err != nil {
			return matchingRetrievalRank{}, err
		}
		if artistFactor.State == matching.MatchingFactorAvailable {
			textTotal.Add(&textTotal, new(big.Rat).SetFloat64(artistFactor.Value))
			textCount++
		}
		albumFactor, err := matching.TextFactor(matching.MatchingReleaseTitle, matching.MatchingTextPair{Source: file.fields["album"], Candidate: []string{candidate.Title}})
		if err != nil {
			return matchingRetrievalRank{}, err
		}
		if strings.TrimSpace(candidate.Disambiguation) != "" {
			qualifiedFactor, factorErr := matching.TextFactor(matching.MatchingReleaseTitle, matching.MatchingTextPair{
				Source: file.fields["album"], Candidate: []string{candidate.Title + " " + candidate.Disambiguation},
			})
			if factorErr != nil {
				return matchingRetrievalRank{}, factorErr
			}
			if qualifiedFactor.State == matching.MatchingFactorAvailable && (albumFactor.State != matching.MatchingFactorAvailable || qualifiedFactor.Value > albumFactor.Value) {
				albumFactor = qualifiedFactor
			}
		}
		if albumFactor.State == matching.MatchingFactorAvailable {
			textTotal.Add(&textTotal, new(big.Rat).SetFloat64(albumFactor.Value))
			textCount++
		}
		if textCount > 0 {
			rank.Score.Add(rank.Score, new(big.Rat).Quo(&textTotal, big.NewRat(int64(textCount), 1)))
		}
		// Date comparison is deliberately exact against the complete saved
		// string: a year is not inferred from a full release date.
		for _, date := range file.fields["date"] {
			if date != "" && candidate.Date != "" {
				if date == candidate.Date {
					rank.ExactMatches++
					break
				}
			}
		}
		// A catalog match is one point per file, independent of how many
		// identifiers that file happens to contain.
		for _, catalogNumber := range file.fields["catalog_number"] {
			if catalogNumber != "" && containsExactString(candidate.CatalogNumbers, catalogNumber) {
				rank.ExactMatches++
				break
			}
		}
	}
	return rank, nil
}

// compareMatchingRetrievalTextEvidence orders by full-release text score and
// then by exact DATE/catalog evidence. Both are descending.
func compareMatchingRetrievalTextEvidence(left, right matchingRetrievalRank) int {
	if comparison := left.Score.Cmp(right.Score); comparison != 0 {
		return -comparison
	}
	switch {
	case left.ExactMatches > right.ExactMatches:
		return -1
	case left.ExactMatches < right.ExactMatches:
		return 1
	default:
		return 0
	}
}

func containsExactString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
