package policy

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
)

// RecoveryOutcome describes the original artist search, not its transport alone.
type RecoveryOutcome string

const (
	RecoveryEmpty         RecoveryOutcome = "empty" // Successful response with no results.
	RecoverySuccess       RecoveryOutcome = "success"
	RecoveryUnsuitable    RecoveryOutcome = "unsuitable"
	RecoveryDeliveryError RecoveryOutcome = "delivery_error"

	recoveryPlanVersion = 1
	recoverySearchLimit = 10
)

// RecoveryStage is one logical search. Inputs are unescaped search values.
type RecoveryStage struct {
	Kind   string
	Limit  int
	Key    string
	Inputs []string
}

var (
	recoveryISRC      = regexp.MustCompile(`^([A-Z]{2}[A-Z0-9]{3}[0-9]{7}|[A-Z]{2}-[A-Z0-9]{3}-[0-9]{2}-[0-9]{5})$`)
	recoveryFeaturing = regexp.MustCompile(`(?i)[[:space:]]+(feat\.?|ft\.?|featuring)[[:space:]]+`)
)

// PlanRecoverySearch uses effective tags only after a successful, empty artist
// search. It neither performs searches nor changes the original search plan.
func PlanRecoverySearch(outcome RecoveryOutcome, tags []map[string][]string, compilation bool) []RecoveryStage {
	if outcome != RecoveryEmpty {
		return nil
	}

	var codes, albums []string
	for _, file := range tags {
		values, _ := fallbackTagValues(file, "ISRC", "TSRC")
		for _, value := range values {
			code := strings.ToUpper(strings.TrimSpace(value))
			if recoveryISRC.MatchString(code) {
				codes = append(codes, strings.ReplaceAll(code, "-", ""))
			}
		}
		values, _ = fallbackTagValues(file, "ALBUM", "ALBUMTITLE", "ALBUM TITLE")
		albums = append(albums, values...)
	}

	var stages []RecoveryStage
	add := func(kind string, inputs []string) {
		if len(inputs) == 0 {
			return
		}
		digest := sha256.Sum256([]byte(fmt.Sprintf("%q", inputs)))
		key := fmt.Sprintf("recovery:v%d:%s:%x", recoveryPlanVersion, kind, digest)
		stages = append(stages, RecoveryStage{Kind: kind, Limit: recoverySearchLimit, Key: key, Inputs: inputs})
	}
	add("isrc", fallbackUnique(codes))
	if !compilation {
		add("participants", recoveryParticipants(tags))
	}
	add("album", recoveryTextValues(albums))
	return stages
}

func recoveryParticipants(tags []map[string][]string) []string {
	original := make(map[string]bool)
	var candidates, jointCredits []string
	for _, file := range tags {
		credits := queryArtistValues(file)
		for _, value := range appendFallbackQueryTerms(nil, credits) {
			original[fallbackCanonicalText(value)] = true
		}
		artists, _ := fallbackTagValues(file, "ARTIST")
		candidates = append(candidates, artists...)
		jointCredits = append(jointCredits, credits...)
		jointCredits = append(jointCredits, artists...)
	}
	// Prefer structured tags. Only explicit featuring words introduce text
	// hypotheses; a slash, semicolon, comma or ampersand can be part of a name.
	for _, credit := range jointCredits {
		parts := recoveryFeaturing.Split(credit, -1)
		if len(parts) > 1 {
			candidates = append(candidates, parts...)
		}
	}
	var alternatives []string
	for _, value := range recoveryTextValues(candidates) {
		if !original[fallbackCanonicalText(value)] {
			alternatives = append(alternatives, value)
		}
	}
	return alternatives
}

func recoveryTextValues(values []string) []string {
	seen := make(map[string]bool)
	var inputs []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := compilation.Normalize(value)
		if fallbackHasText(value) && !seen[key] {
			seen[key] = true
			inputs = append(inputs, value)
		}
	}
	return inputs
}

// RecoveryStageResult separates the stage's response from the distinct edition
// IDs judged to pass the common layout check by the callback.
type RecoveryStageResult[T any] struct {
	Response        T
	PassingEditions []string
}

// RecoverySearchResult keeps each successful response under its stage key and
// all distinct passing editions in first-seen order.
type RecoverySearchResult[T any] struct {
	ByKey           map[string]RecoveryStageResult[T]
	PassingEditions []string
}

// ExecuteRecoverySearch calls run once per key in plan order. A unique passing
// edition stops the search. Prior ambiguity cannot be overridden by a later
// stage. On error, only previously successful stages are returned.
func ExecuteRecoverySearch[T any](
	stages []RecoveryStage,
	run func(RecoveryStage) (RecoveryStageResult[T], error),
) (RecoverySearchResult[T], error) {
	result := RecoverySearchResult[T]{ByKey: make(map[string]RecoveryStageResult[T], len(stages))}
	seen := make(map[string]bool)
	for _, stage := range stages {
		if _, done := result.ByKey[stage.Key]; done {
			continue
		}
		if run == nil {
			return result, fmt.Errorf("recovery search callback is required")
		}
		response, err := run(stage)
		if err != nil {
			return result, fmt.Errorf("recovery %s search: %w", stage.Kind, err)
		}
		result.ByKey[stage.Key] = response
		for _, id := range response.PassingEditions {
			if id != "" && !seen[id] {
				seen[id] = true
				result.PassingEditions = append(result.PassingEditions, id)
			}
		}
		if len(result.PassingEditions) == 1 {
			break
		}
	}
	return result, nil
}
