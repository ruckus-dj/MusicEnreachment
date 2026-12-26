package matching

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type MatchingProfile string

const (
	ReleaseMatchingProfile MatchingProfile = "release"
	// The review wire format retains the historical profile name.
	RecordingReleaseMatchingProfile MatchingProfile = "recording_release"
)

type MatchingComponent string

const (
	MatchingReleaseArtist     MatchingComponent = "release_artist"
	MatchingRecordingArtist   MatchingComponent = "recording_artist"
	MatchingReleaseTitle      MatchingComponent = "release_title"
	MatchingRecordingTitle    MatchingComponent = "recording_title"
	MatchingReleaseDuration   MatchingComponent = "release_duration"
	MatchingRecordingDuration MatchingComponent = "recording_duration"
	MatchingAcoustID          MatchingComponent = "acoustid"
	MatchingTrackNumber       MatchingComponent = "track_number"
	MatchingDiscNumber        MatchingComponent = "disc_number"
	MatchingTrackTotal        MatchingComponent = "track_total"
	MatchingDiscTotal         MatchingComponent = "disc_total"
)

type MatchingFactorState string

const (
	MatchingFactorAvailable     MatchingFactorState = "available"
	MatchingFactorMissing       MatchingFactorState = "missing"
	MatchingFactorNotApplicable MatchingFactorState = "not_applicable"
)

// MatchingFactor retains the evidence used by a score. Value is a normalized
// match value except for duration, whose legacy formula can be negative.
// Contribution is Value times Weight.
type MatchingFactor struct {
	Component                         MatchingComponent
	State                             MatchingFactorState
	Provenance                        string
	SourceRaw                         []string
	CandidateRaw                      []string
	SourceNormalized                  string
	CandidateNormalized               string
	TransliteratedSourceNormalized    string
	TransliteratedCandidateNormalized string
	Value                             float64
	Weight                            int
	Contribution                      float64
}

// MatchingTextPair is adapter-neutral text evidence. Values retain their
// observed order; duplicate values are removed stably before comparison.
type MatchingTextPair struct {
	Source     []string
	Candidate  []string
	Provenance string
}

// MatchingScoreInput contains the evidence needed for any explicit scoring
// profile. Provider-specific result translation and I/O stay outside matching.
type MatchingScoreInput struct {
	Profile MatchingProfile

	ReleaseArtist   MatchingTextPair
	ReleaseTitle    MatchingTextPair
	RecordingArtist MatchingTextPair
	RecordingTitle  MatchingTextPair

	ReleaseExpectedDurationSeconds   *float64
	ReleaseActualDurationSeconds     *float64
	RecordingExpectedDurationSeconds *float64
	RecordingActualDurationSeconds   *float64

	ReleaseMusicBrainzScore   *float64 // provider's 0..100 search score
	RecordingMusicBrainzScore *float64 // provider's 0..100 search score
	AcoustIDScore             *float64 // provider's normalized 0..1 score

	TrackNumber         *int
	CandidateTrack      *int
	TrackTotal          *int
	CandidateTrackTotal *int
	DiscNumber          *int
	CandidateDisc       *int
	DiscTotal           *int
	CandidateDiscTotal  *int

	Evidence MatchingEvidence
}

// MatchingEvidence carries IDs for lookup/audit only. IDs never contribute a
// numerical factor or force confidence to one.
type MatchingEvidence struct {
	ReleaseMBID   string
	RecordingMBID string
	TrackMBID     string
}

type MatchingScore struct {
	Profile     MatchingProfile
	Confidence  float64
	TotalWeight int
	Factors     []MatchingFactor
	Evidence    MatchingEvidence
}

// DurationSimilarity implements the approved legacy duration function. Inputs
// are explicit adapter-neutral seconds; absent, non-positive, NaN, or infinite
// durations are unavailable rather than synthesized as matches.
func DurationSimilarity(expectedSeconds, actualSeconds *float64) (float64, bool) {
	if expectedSeconds == nil || actualSeconds == nil ||
		!finitePositive(*expectedSeconds) || !finitePositive(*actualSeconds) {
		return 0, false
	}
	difference := math.Abs(*expectedSeconds - *actualSeconds)
	localSimilarity := math.Pow(math.Max(0, 1-difference/20), 2.2)
	logRatio := math.Log2(math.Max(*expectedSeconds, *actualSeconds)) - math.Log2(math.Min(*expectedSeconds, *actualSeconds))
	return localSimilarity - logRatio, true
}

// LegacyDurationSeconds mirrors Python round(value) (ties to even) at the
// provider/source adapter boundary, without imposing an integer-unit schema.
func LegacyDurationSeconds(value *float64) (float64, bool) {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return 0, false
	}
	return math.RoundToEven(*value), true
}

func matchingDurationFactor(component MatchingComponent, expected, actual *float64) MatchingFactor {
	left, leftOK := LegacyDurationSeconds(expected)
	right, rightOK := LegacyDurationSeconds(actual)
	factor := MatchingFactor{Component: component, Provenance: "duration in seconds"}
	if expected != nil {
		factor.SourceRaw = []string{formatMatchingNumber(*expected)}
	}
	if actual != nil {
		factor.CandidateRaw = []string{formatMatchingNumber(*actual)}
	}
	if !leftOK || !rightOK || left <= 0 || right <= 0 {
		factor.State = MatchingFactorMissing
		return factor
	}
	factor.State = MatchingFactorAvailable
	factor.SourceNormalized = formatMatchingNumber(left)
	factor.CandidateNormalized = formatMatchingNumber(right)
	value, available := DurationSimilarity(&left, &right)
	if !available {
		factor.State = MatchingFactorNotApplicable
		return factor
	}
	factor.Value = value
	return factor
}

func matchingProviderFactor(component MatchingComponent, value *float64, scale float64, provenance string) (MatchingFactor, error) {
	factor := MatchingFactor{Component: component, Provenance: provenance}
	if value == nil {
		factor.State = MatchingFactorMissing
		return factor, nil
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) || *value < 0 || *value > scale {
		return MatchingFactor{}, fmt.Errorf("provider factor %q is outside [0, %v]", component, scale)
	}
	factor.State = MatchingFactorAvailable
	factor.SourceRaw = []string{formatMatchingNumber(*value)}
	factor.SourceNormalized = formatMatchingNumber(*value / scale)
	factor.Value = *value / scale
	return factor, nil
}

func matchingPositionFactor(component MatchingComponent, source, candidate *int, provenance string) MatchingFactor {
	factor := MatchingFactor{Component: component, Provenance: provenance}
	if source != nil {
		factor.SourceRaw = []string{fmt.Sprint(*source)}
	}
	if candidate != nil {
		factor.CandidateRaw = []string{fmt.Sprint(*candidate)}
	}
	if source == nil || candidate == nil {
		factor.State = MatchingFactorMissing
		return factor
	}
	if *source <= 0 || *candidate <= 0 {
		factor.State = MatchingFactorNotApplicable
		return factor
	}
	factor.State = MatchingFactorAvailable
	factor.SourceNormalized = fmt.Sprint(*source)
	factor.CandidateNormalized = fmt.Sprint(*candidate)
	if *source == *candidate {
		factor.Value = 1
	}
	return factor
}

func formatMatchingNumber(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func finitePositive(value float64) bool {
	return value > 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

// PositionAndTotal reads track or disc tags. A dedicated total takes precedence over the optional denominator in N/T.
// Only use a compound tag when both parts form a valid position.
func PositionAndTotal(values, totals []string) (*int, *int) {
	total := parseMatchingPosition(totals)
	for _, value := range values {
		head, tail, compound := strings.Cut(value, "/")
		number, err := strconv.Atoi(strings.TrimSpace(head))
		if err != nil || number < 1 {
			continue
		}
		if compound {
			count, err := strconv.Atoi(strings.TrimSpace(tail))
			if err != nil || count < number {
				continue
			}
			if total == nil {
				total = &count
			}
		}
		return &number, total
	}
	return nil, total
}

func parseMatchingPosition(values []string) *int {
	for _, value := range values {
		number, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil && number > 0 {
			return &number
		}
	}
	return nil
}
