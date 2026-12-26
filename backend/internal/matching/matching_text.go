package matching

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/anyascii/go"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/textsimilarity"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

func TextFactor(component MatchingComponent, pair MatchingTextPair) (MatchingFactor, error) {
	if component == MatchingReleaseArtist || component == MatchingRecordingArtist {
		pair.Source = textnorm.ArtistValues(pair.Source, nil)
		pair.Candidate = textnorm.ArtistValues(pair.Candidate, nil)
	}
	return textFactor(component, pair)
}

func textFactor(component MatchingComponent, pair MatchingTextPair) (MatchingFactor, error) {
	factor := MatchingFactor{
		Component: component, Provenance: pair.Provenance,
		SourceRaw:    append([]string(nil), pair.Source...),
		CandidateRaw: append([]string(nil), pair.Candidate...),
	}
	sourceValues, err := ComparisonValues(pair.Source)
	if err != nil {
		return MatchingFactor{}, fmt.Errorf("normalize source matching text: %w", err)
	}
	candidateValues, err := ComparisonValues(pair.Candidate)
	if err != nil {
		return MatchingFactor{}, fmt.Errorf("normalize candidate matching text: %w", err)
	}
	if len(sourceValues) == 0 || len(candidateValues) == 0 {
		factor.State = MatchingFactorMissing
		return factor, nil
	}
	left := strings.Join(sourceValues, "; ")
	right := strings.Join(candidateValues, "; ")
	factor.State = MatchingFactorAvailable
	factor.SourceNormalized = textnorm.CanonicalText(left)
	factor.CandidateNormalized = textnorm.CanonicalText(right)
	factor.TransliteratedSourceNormalized = textnorm.CanonicalText(anyascii.Transliterate(left))
	factor.TransliteratedCandidateNormalized = textnorm.CanonicalText(anyascii.Transliterate(right))
	factor.Value, err = TextSimilarityProcessed(
		factor.SourceNormalized,
		factor.CandidateNormalized,
		factor.TransliteratedSourceNormalized,
		factor.TransliteratedCandidateNormalized,
	)
	if err != nil {
		return MatchingFactor{}, fmt.Errorf("compare matching text: %w", err)
	}
	return factor, nil
}

func ComparisonValues(values []string) ([]string, error) {
	unique := textnorm.StableUniqueValues(values)
	comparison := make([]string, 0, len(unique))
	for _, value := range unique {
		if !utf8.ValidString(value) {
			return nil, fmt.Errorf("text is not valid UTF-8")
		}
		if textnorm.HasNonWhitespaceRune(value) {
			comparison = append(comparison, value)
		}
	}
	return comparison, nil
}

func TextSimilarityProcessed(left, right, transliteratedLeft, transliteratedRight string) (float64, error) {
	normalized, err := softTokenSimilarity(left, right)
	if err != nil {
		return 0, err
	}
	transliterated, err := softTokenSimilarity(transliteratedLeft, transliteratedRight)
	if err != nil {
		return 0, err
	}
	return max(normalized, transliterated), nil
}

func softTokenSimilarity(left, right string) (float64, error) {
	leftTokens := strings.Fields(left)
	rightTokens := strings.Fields(right)
	if len(leftTokens) == 0 || len(rightTokens) == 0 {
		return 0, nil
	}
	joinedLeft := strings.Join(leftTokens, " ")
	joinedRight := strings.Join(rightTokens, " ")
	tokenCoverage := float64(min(len(leftTokens), len(rightTokens))) / float64(max(len(leftTokens), len(rightTokens)))
	leftCharacters := utf8.RuneCountInString(joinedLeft)
	rightCharacters := utf8.RuneCountInString(joinedRight)
	characterCoverage := float64(min(leftCharacters, rightCharacters)) / float64(max(leftCharacters, rightCharacters))
	coveragePenalty := 0.6 + 0.4*((tokenCoverage+characterCoverage)/2)
	ratio, err := textsimilarity.TokenSetSimilarity([]rune(joinedLeft), []rune(joinedRight))
	if err != nil {
		return 0, fmt.Errorf("compare tokens with RapidFuzz: %w", err)
	}
	return ratio * coveragePenalty, nil
}
