package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// RecoveryReceipt identifies an observed page, not a mutable cache entry.
type RecoveryReceipt struct {
	MissingISRC []string `json:"missing_isrc,omitempty"`
	Count       int      `json:"count"`
	Stage       string   `json:"stage"`
	Key         string   `json:"key"`
	Digest      string   `json:"digest"`
}

func (r RecoveryReceipt) Valid(initial bool) bool {
	digest, err := hex.DecodeString(r.Digest)
	if err != nil || len(digest) != sha256.Size || r.Count < 0 {
		return false
	}
	if initial {
		return r.Stage == "initial" && r.Count == 0 && strings.HasPrefix(r.Key, "artist-search:0:")
	}
	stage := strings.Split(r.Stage, ":")
	if len(stage) != 4 || stage[0] != "recovery" || stage[1] != fmt.Sprintf("v%d", RecoveryPlanVersion) {
		return false
	}
	if hash, err := hex.DecodeString(stage[3]); err != nil || len(hash) != sha256.Size {
		return false
	}
	if stage[2] == "isrc" && r.Key == "local-isrc:"+r.Stage {
		return true
	}
	var kind string
	switch stage[2] {
	case "isrc":
		kind = "recording"
	case "participants":
		kind = "artist"
	case "album":
		kind = "release"
	default:
		return false
	}
	query, ok := strings.CutPrefix(r.Key, fmt.Sprintf("%s-search:0:%d:", kind, recoverySearchLimit))
	return ok && strings.TrimSpace(query) != "" && r.Count <= recoverySearchLimit
}

// MatchRecoveryReceipts checks the exact request sequence after the initial
// empty page. Never re-run local ISRC discovery against a newer cache.
func MatchRecoveryReceipts(stages []RecoveryStage, receipts []RecoveryReceipt) bool {
	for _, stage := range stages {
		take := func(key string) bool {
			if len(receipts) == 0 || receipts[0].Stage != stage.Key || receipts[0].Key != key {
				return false
			}
			receipts = receipts[1:]
			return true
		}
		page := func(kind, query string) bool {
			return query != "" && take(fmt.Sprintf("%s-search:0:%d:%s", kind, stage.Limit, query))
		}
		switch stage.Kind {
		case "isrc":
			if len(receipts) == 0 {
				return false
			}
			local := receipts[0]
			if !take("local-isrc:" + stage.Key) {
				return false
			}
			codes := local.MissingISRC
			if len(codes) > recoveryISRCQueryCodeLimit || local.Count == 0 && len(codes) != min(len(stage.Inputs), recoveryISRCQueryCodeLimit) {
				return false
			}
			for i, code := range codes {
				if !slices.Contains(stage.Inputs, code) || i > 0 && codes[i-1] >= code {
					return false
				}
			}
			if len(codes) != 0 && !page("recording", fallbackFieldQuery("isrc", codes)) {
				return false
			}
		case "participants":
			if !page("artist", RecoveryParticipantQuery(stage.Inputs)) {
				return false
			}
		case "album":
			query := RecoveryAlbumQuery(stage.Inputs, "")
			if query == "" {
				continue
			}
			empty := len(receipts) > 0 && receipts[0].Count == 0
			if !page("release", query) {
				return false
			}
			if retry := RecoveryAlbumQuery(stage.Inputs, RecoveryEmpty); empty && retry != "" && !page("release", retry) {
				return false
			}
		default:
			return false
		}
	}
	return len(receipts) == 0
}

// RecoveryOutcome describes the original artist search, not its transport alone.
type RecoveryOutcome string

const (
	RecoveryEmpty         RecoveryOutcome = "empty" // Successful response with no results.
	RecoverySuccess       RecoveryOutcome = "success"
	RecoveryUnsuitable    RecoveryOutcome = "unsuitable"
	RecoveryDeliveryError RecoveryOutcome = "delivery_error"

	RecoveryPlanVersion      = 4
	recoverySearchLimit      = 10
	recoveryParticipantLimit = 10
)

// EmptyInitialArtistPage requires an explicit empty first page, not just
// an absent artist, an out-of-range page, or a malformed response.
func EmptyInitialArtistPage(payload json.RawMessage) bool {
	var page struct {
		Artists []json.RawMessage `json:"artists"`
		Count   *int              `json:"count"`
		Offset  *int              `json:"offset"`
	}
	return json.Unmarshal(payload, &page) == nil && page.Artists != nil && len(page.Artists) == 0 &&
		page.Count != nil && *page.Count == 0 && page.Offset != nil && *page.Offset == 0
}

// RecoveryStage is one logical search. Inputs are unescaped search values.
type RecoveryStage struct {
	Kind   string
	Limit  int
	Key    string
	Inputs []string
}

var recoveryFeaturing = regexp.MustCompile(`(?i)[[:space:]]+(feat\.?|ft\.?|featuring)[[:space:]]+`)

// PlanRecoverySearch uses effective tags only after a successful, empty artist
// search. It neither performs searches nor changes the original search plan.
func PlanRecoverySearch(outcome RecoveryOutcome, tags []map[string][]string) []RecoveryStage {
	if outcome != RecoveryEmpty {
		return nil
	}

	var codes, albums []string
	for _, file := range tags {
		codes = append(codes, RecoveryISRCCodes(file)...)
		values, _ := fallbackTagValues(file, "ALBUM", "ALBUMTITLE", "ALBUM TITLE")
		albums = append(albums, values...)
	}

	var stages []RecoveryStage
	add := func(kind string, inputs []string) {
		if len(inputs) == 0 {
			return
		}
		digest := sha256.Sum256([]byte(fmt.Sprintf("%q", inputs)))
		key := fmt.Sprintf("recovery:v%d:%s:%x", RecoveryPlanVersion, kind, digest)
		stages = append(stages, RecoveryStage{Kind: kind, Limit: recoverySearchLimit, Key: key, Inputs: inputs})
	}
	add("isrc", textnorm.StableUniqueValues(codes))
	add("participants", recoveryParticipants(tags))
	add("album", recoveryTextValues(albums))
	return stages
}

func recoveryParticipants(tags []map[string][]string) []string {
	seen := make(map[string]bool)
	for _, term := range artistQueryTerms(tags) {
		seen[compilation.Normalize(term)] = true
	}
	var albumParticipants, trackParticipants, trackCredits, jointCredits []string
	for _, file := range tags {
		credits := ReleaseArtistValues(file)
		albumArtists, _ := fallbackTagValues(file, "ALBUMARTISTS")
		trackArtists, _ := fallbackTagValues(file, "ARTISTS")
		artists, _ := fallbackTagValues(file, "ARTIST")
		albumParticipants = append(albumParticipants, albumArtists...)
		trackParticipants = append(trackParticipants, trackArtists...)
		trackCredits = append(trackCredits, artists...)
		jointCredits = append(jointCredits, credits...)
		jointCredits = append(jointCredits, artists...)
	}
	// Prefer structured tags. Only explicit featuring words introduce text
	// hypotheses; a slash, semicolon, comma or ampersand can be part of a name.
	candidates := append(albumParticipants, trackParticipants...)
	candidates = append(candidates, trackCredits...)
	for _, credit := range jointCredits {
		parts := recoveryFeaturing.Split(credit, -1)
		if len(parts) > 1 {
			candidates = append(candidates, parts...)
		}
	}
	return boundedRecoveryParticipants(candidates, seen)
}

// RecoveryParticipantQuery builds one artist search from a participant stage's
// unescaped inputs. It returns an empty string when there are no usable terms.
func RecoveryParticipantQuery(inputs []string) string {
	values := boundedRecoveryParticipants(inputs, make(map[string]bool))
	if len(values) == 0 {
		return ""
	}
	return fallbackFieldQuery("artist", values)
}

func boundedRecoveryParticipants(values []string, seen map[string]bool) []string {
	inputs := make([]string, 0, min(len(values), recoveryParticipantLimit))
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := compilation.Normalize(value)
		if !textnorm.HasNonWhitespaceRune(value) || textnorm.IsVariousArtists(value) || seen[key] {
			continue
		}
		seen[key] = true
		inputs = append(inputs, value)
		if len(inputs) == recoveryParticipantLimit {
			break
		}
	}
	return inputs
}

func recoveryTextValues(values []string) []string {
	seen := make(map[string]bool)
	var inputs []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := compilation.Normalize(value)
		if textnorm.HasNonWhitespaceRune(value) && !seen[key] {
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
