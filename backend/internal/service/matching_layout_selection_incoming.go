package service

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// MatchingLayoutSelectionOptions carries the caller's edition policy for the
// incoming two-pass selector. SplitEligible keys are provider keys. An absent or
// false entry means the edition may not leave source files unassigned; the
// caller derives this from edition type and identity evidence. The selector
// still refuses to split a one-position or provider-explicit Single edition.
type MatchingLayoutSelectionOptions struct {
	SplitEligible map[string]bool
}

type matchingFullEditionCandidate struct {
	releaseID string
	positions int
	score     *big.Rat
	choices   map[string]string
}

// SelectIncomingMatchingLayout chooses at most one release for the whole source
// group using the approved two-pass policy.
//
// The first pass accepts an edition only when every known position is covered by
// a distinct source file, every selected pair has track evidence and reaches the
// threshold. Among those editions the largest position count wins; equal counts
// compare the exact pair sum (the same ordering as the exact mean), then the
// stable provider key ascending. An edition that leaves source files unassigned
// is eligible only when the caller marks it split-eligible and it is not a
// one-position or provider-explicit Single edition. A fully used source group
// is eligible for every release type.
//
// The second pass runs only when the first pass has no viable edition, never
// when it is indeterminate. It keeps the existing all-members-qualified
// behavior for partially covered editions: every source member is assigned,
// positions may be left unused, and folder constraints still permit disjoint
// folders to reuse one release position. Its exact sum (the common member count
// is the denominator) and stable release key ordering are unchanged.
//
// Conflicting fingerprints and malformed inputs remain fail-closed. The result
// is a pure calculation and performs no persistence or source work.
func SelectIncomingMatchingLayout(
	ctx context.Context,
	input MatchingGroupEvaluationInput,
	threshold float64,
	options MatchingLayoutSelectionOptions,
) (MatchingLayoutSelection, error) {
	return selectIncomingMatchingLayout(ctx, input, threshold, options, true)
}

func selectIncomingMatchingLayout(
	ctx context.Context,
	input MatchingGroupEvaluationInput,
	threshold float64,
	options MatchingLayoutSelectionOptions,
	allowPartial bool,
) (MatchingLayoutSelection, error) {
	if err := ctx.Err(); err != nil {
		return MatchingLayoutSelection{}, err
	}
	if !validMatchingConfidence(threshold) {
		return MatchingLayoutSelection{}, fmt.Errorf("matching layout selection threshold must be between 0 and 1")
	}
	if len(input.ReleaseLayouts) > MatchingReleaseShortlistLimit {
		return MatchingLayoutSelection{}, fmt.Errorf("matching layout selection requires at most ten shortlisted editions")
	}
	for _, member := range input.Members {
		if input.ConflictingFingerprints[member.FileMemberID] {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionNone,
				Reason: "a member has conflicting saved fingerprint identities",
			}, nil
		}
	}
	for _, layout := range input.ReleaseLayouts {
		if !layout.Complete {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionIndeterminate,
				Reason: "a shortlisted edition has no complete tracklist",
			}, nil
		}
	}

	full, err := selectIncomingFullEditionLayout(ctx, input, threshold, options)
	if err != nil {
		return MatchingLayoutSelection{}, err
	}
	if full.Status != MatchingLayoutSelectionNone || !allowPartial {
		return full, nil
	}

	// The first pass proved that no edition can be fully covered. The existing
	// all-members layout remains the second pass and keeps its exact arithmetic,
	// folder constraints, and deterministic release-ID tie-break.
	return SelectMatchingLayout(ctx, input, threshold)
}

func selectIncomingFullEditionLayout(
	ctx context.Context,
	input MatchingGroupEvaluationInput,
	threshold float64,
	options MatchingLayoutSelectionOptions,
) (MatchingLayoutSelection, error) {
	edges := make([]MatchingInput, 0, len(input.Inputs))
	for _, edge := range input.Inputs {
		if !validMatchingConfidence(edge.AssignmentScore.Confidence) ||
			!validMatchingConfidence(edge.ReleaseScore.Confidence) {
			return MatchingLayoutSelection{}, fmt.Errorf("matching layout selection edge has invalid confidence")
		}
		if matchingLayoutHasTrackEvidence(edge.AssignmentScore) {
			edges = append(edges, edge)
		}
	}
	input.Inputs = edges
	scales := matchingLayoutSelectionScales(input, threshold)
	shifts := make(map[string]int, len(scales))
	for releaseID, scale := range scales {
		if scale.overflow {
			// The layout is reported indeterminate below. Building it at scale
			// zero validates inputs without constructing overflowing scores.
			shifts[releaseID] = 0
			continue
		}
		shifts[releaseID] = scale.shift
	}
	layouts, _, err := matchingBuildLayouts(input, threshold, shifts)
	if err != nil {
		return MatchingLayoutSelection{}, err
	}
	for _, layout := range layouts {
		if scales[layout.releaseID].overflow {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionIndeterminate,
				Reason: fmt.Sprintf("layout %q dynamic score range exceeds the exact solver", layout.releaseID),
			}, nil
		}
	}

	releases := make(map[string]persistence.MatchingRelease, len(input.ReleaseLayouts))
	for _, release := range input.ReleaseLayouts {
		releases[release.ProviderKey] = release
	}

	var best *matchingFullEditionCandidate
	for _, layout := range layouts {
		positions := len(layout.positions)
		if positions == 0 {
			continue
		}
		leftover := len(layout.rows) - positions
		if leftover < 0 {
			continue
		}
		if leftover > 0 {
			if positions == 1 || matchingLayoutExplicitSingle(releases[layout.releaseID]) {
				continue
			}
			if !options.SplitEligible[layout.releaseID] {
				continue
			}
		}

		outcome, err := layout.selectFullEditionLayout(ctx)
		if err != nil {
			return MatchingLayoutSelection{}, err
		}
		if outcome.indeterminate {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionIndeterminate,
				Reason: outcome.reason,
			}, nil
		}
		if !outcome.usable {
			continue
		}
		scale := scales[layout.releaseID]
		score := new(big.Rat).SetFrac(
			new(big.Int).SetUint64(outcome.score),
			new(big.Int).Lsh(big.NewInt(1), uint(scale.shift)),
		)
		candidate := &matchingFullEditionCandidate{
			releaseID: layout.releaseID,
			positions: positions,
			score:     score,
			choices:   outcome.choices,
		}
		if best == nil || matchingFullEditionCandidateBetter(candidate, best) {
			best = candidate
		}
	}
	if best == nil {
		return MatchingLayoutSelection{
			Status: MatchingLayoutSelectionNone,
			Reason: "no edition is fully covered by the source files",
		}, nil
	}
	score, _ := best.score.Float64()
	return MatchingLayoutSelection{
		Status:      MatchingLayoutSelectionSelected,
		ReleaseID:   best.releaseID,
		Choices:     best.choices,
		Score:       score,
		FullEdition: true,
		exactScore:  new(big.Rat).Set(best.score),
	}, nil
}

// selectFullEditionLayout transposes the release into positions-as-rows and
// files-as-columns, then solves the exact maximum-weight distinct-file
// assignment with the shared Hungarian implementation. Unlike the all-members
// pass, every position must be matched; extra files are left over.
func (layout *matchingExperimentLayout) selectFullEditionLayout(ctx context.Context) (matchingLayoutSelectionOutcome, error) {
	positions := len(layout.positions)
	files := len(layout.rows)
	if positions == 0 || files < positions {
		return matchingLayoutSelectionOutcome{}, nil
	}
	rows := make([]*matchingLayoutRow, positions)
	for index, position := range layout.positions {
		rows[index] = &matchingLayoutRow{
			id:             matchingLayoutChoiceID(layout.releaseID, position.medium, position.position),
			edgeByPosition: make(map[int]matchingLayoutEdge, files),
		}
	}
	for fileIndex, file := range layout.rows {
		for _, edge := range file.edges {
			if edge.position < 0 || edge.position >= positions {
				return matchingLayoutSelectionOutcome{}, fmt.Errorf("matching full-edition layout edge has an invalid position")
			}
			transposed := matchingLayoutEdge{
				position:          fileIndex,
				candidateID:       file.id,
				score:             edge.score,
				qualifying:        edge.qualifying,
				releaseConfidence: edge.releaseConfidence,
			}
			rows[edge.position].edges = append(rows[edge.position].edges, transposed)
			rows[edge.position].edgeByPosition[fileIndex] = transposed
		}
	}
	assignment, score, full := matchingLayoutHungarianAssignment(ctx, rows, files, true, -1, -1)
	if err := ctx.Err(); err != nil {
		return matchingLayoutSelectionOutcome{}, err
	}
	if !full {
		return matchingLayoutSelectionOutcome{}, nil
	}
	if len(assignment) != positions {
		return matchingLayoutSelectionOutcome{
			indeterminate: true,
			reason:        "full-edition assignment witness is incomplete",
		}, nil
	}
	choices := make(map[string]string, positions)
	for positionIndex, fileIndex := range assignment {
		if fileIndex < 0 || fileIndex >= files {
			return matchingLayoutSelectionOutcome{
				indeterminate: true,
				reason:        "full-edition assignment witness is invalid",
			}, nil
		}
		file := layout.rows[fileIndex]
		edge, exists := file.edgeByPosition[positionIndex]
		if !exists || !edge.qualifying {
			return matchingLayoutSelectionOutcome{
				indeterminate: true,
				reason:        "full-edition assignment witness is ineligible",
			}, nil
		}
		choices[file.id] = edge.candidateID
	}
	return matchingLayoutSelectionOutcome{usable: true, score: score, choices: choices}, nil
}

// matchingFullEditionCandidateBetter applies the owner's first-pass order:
// position count descending, exact mean descending (the exact sum is the same
// comparison at equal cardinality), then the stable provider key ascending.
func matchingFullEditionCandidateBetter(candidate, best *matchingFullEditionCandidate) bool {
	if candidate.positions != best.positions {
		return candidate.positions > best.positions
	}
	if comparison := candidate.score.Cmp(best.score); comparison != 0 {
		return comparison > 0
	}
	return candidate.releaseID < best.releaseID
}

// matchingLayoutSplitEligible derives the caller's conservative SplitEligible
// policy from the accepted release projection and the scored layout inputs. An
// edition is eligible only when its release group is an Album and at least one
// eligible pair proves exact normalized album title and artist identity. A
// missing, malformed, or unknown provider type fails closed, and an explicit
// Single is never eligible even when the caller's evidence looks exact.
func matchingLayoutSplitEligible(
	releases []persistence.MatchingRelease, inputs []MatchingInput,
) map[string]bool {
	evidence := make(map[string]bool, len(releases))
	for _, input := range inputs {
		if evidence[input.ReleaseID] {
			continue
		}
		if matchingLayoutExactReleaseIdentity(input.ReleaseScore) ||
			matchingLayoutExactReleaseIdentity(input.AssignmentScore) {
			evidence[input.ReleaseID] = true
		}
	}
	eligible := make(map[string]bool, len(releases))
	for _, release := range releases {
		if !strings.EqualFold(matchingLayoutPrimaryType(release), "Album") {
			continue
		}
		if evidence[release.ProviderKey] {
			eligible[release.ProviderKey] = true
		}
	}
	return eligible
}

// matchingLayoutExactReleaseIdentity requires both album-level text factors to
// be available, positive, and identical under the existing normalization. The
// comparison mirrors the scored evidence rather than re-reading raw tags, so a
// missing or weak comparison never authorizes a split.
func matchingLayoutExactReleaseIdentity(score MatchingScore) bool {
	var artist, title bool
	for _, factor := range score.Factors {
		switch factor.Component {
		case MatchingReleaseArtist:
			artist = artist || matchingLayoutExactTextFactor(factor)
		case MatchingReleaseTitle:
			title = title || matchingLayoutExactTextFactor(factor)
		}
	}
	return artist && title
}

func matchingLayoutExactTextFactor(factor MatchingFactor) bool {
	if factor.State != MatchingFactorAvailable || factor.Value <= 0 {
		return false
	}
	if factor.SourceNormalized != "" && factor.SourceNormalized == factor.CandidateNormalized {
		return true
	}
	return factor.TransliteratedSourceNormalized != "" &&
		factor.TransliteratedSourceNormalized == factor.TransliteratedCandidateNormalized
}

// matchingLayoutExplicitSingle recognizes a provider release-group primary type
// of Single. The caller's SplitEligible map remains the general policy input;
// this check only prevents splitting an explicitly single edition. The field is
// read from the accepted release projection, so a missing evidence entry is not
// treated as permission to split a release whose own metadata says Single.
func matchingLayoutExplicitSingle(release persistence.MatchingRelease) bool {
	return strings.EqualFold(matchingLayoutPrimaryType(release), "Single")
}

// matchingLayoutPrimaryType returns the provider release-group primary type, or
// the empty string when the accepted projection has no usable value.
func matchingLayoutPrimaryType(release persistence.MatchingRelease) string {
	if len(release.Fields) == 0 {
		return ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(release.Fields, &fields) != nil {
		return ""
	}
	group, exists := fields["release-group"]
	if !exists || len(group) == 0 || string(group) == "null" {
		return ""
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(group, &values) != nil {
		return ""
	}
	primaryType, exists := values["primary-type"]
	if !exists || len(primaryType) == 0 || string(primaryType) == "null" {
		return ""
	}
	var value string
	if json.Unmarshal(primaryType, &value) != nil {
		return ""
	}
	return strings.TrimSpace(value)
}
