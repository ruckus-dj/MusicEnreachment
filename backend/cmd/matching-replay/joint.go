package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type searchStep struct {
	kind string
	ids  []string
}

// Discovery runs serially. Hydration is shared across the final shortlist,
// not charged to whichever branch happened to mention an edition first.
type searchCost struct {
	Requests  int64 `json:"requests"`
	ElapsedUS int64 `json:"elapsed_us"`
}

func (c *searchCost) measure(p *liveProbe, start time.Time, before int64) {
	c.Requests += p.requests.Load() - before
	c.ElapsedUS += time.Since(start).Microseconds()
}

type stepReport struct {
	delta
	AfterTieCheck delta `json:"after_tie_check"`
	Tied          int   `json:"tied_groups"`
	TiedFiles     int   `json:"tied_files"`
}

type delta struct {
	Added      int `json:"added_groups"`
	AddedFiles int `json:"added_files"`
	Changed    int `json:"changed_groups"`
	Lost       int `json:"lost_groups"`
	Unknown    int `json:"not_comparable"`
}

func (d *delta) compare(prev, current service.MatchingLayoutSelection) {
	switch {
	case prev.Status == service.MatchingLayoutSelectionIndeterminate || current.Status == service.MatchingLayoutSelectionIndeterminate:
		d.Unknown++
	case prev.Status == service.MatchingLayoutSelectionNone && current.Status == service.MatchingLayoutSelectionSelected:
		d.Added++
		d.AddedFiles += len(current.Choices)
	case prev.Status == service.MatchingLayoutSelectionSelected && current.Status == service.MatchingLayoutSelectionNone:
		d.Lost++
	case current.ReleaseID != prev.ReleaseID || !maps.Equal(current.Choices, prev.Choices):
		d.Changed++
	}
}

// Re-rank each prefix but never hydrate beyond the final group budget. If an
// earlier shortlist contained an unobserved edition, both adjacent deltas are
// unknown, not gains or losses.
func (p *liveProbe) compareSteps(input persistence.RecoveryDiagnosticInput, steps []searchStep, snapshots []persistence.ProviderMatchingSnapshot, final service.MatchingLayoutStage) error {
	stats := &p.stats.Combined
	if stats.Steps == nil {
		stats.Steps = make(map[string]*stepReport)
	}
	last := steps[len(steps)-1].ids
	available := make(map[string]persistence.ProviderMatchingSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		available[snapshot.Releases[0].ProviderKey] = snapshot
	}
	prev := service.MatchingLayoutSelection{Status: service.MatchingLayoutSelectionNone}
	previousEligible := prev
	for _, step := range steps {
		if stats.Steps[step.kind] == nil {
			stats.Steps[step.kind] = new(stepReport)
		}
		report := stats.Steps[step.kind]
		current := service.MatchingLayoutSelection{Status: service.MatchingLayoutSelectionNone}
		if slices.Equal(last, step.ids) {
			current = final.Decision
		} else if len(step.ids) > 0 {
			var subset []persistence.ProviderMatchingSnapshot
			for _, id := range step.ids {
				if snapshot, ok := available[id]; ok {
					subset = append(subset, snapshot)
				}
			}
			if len(subset) != len(step.ids) {
				current.Status = service.MatchingLayoutSelectionIndeterminate
			} else {
				stage, _, err := service.SelectRecoveryLayout(p.ctx, input, step.ids, subset)
				if err != nil {
					return err
				}
				current = stage.Decision
			}
		}
		report.compare(prev, current)
		eligible := current
		// Match CalculateArtistDeliveryResult: rerun the selector without
		// the winner, rather than comparing independent per-edition scores.
		if current.Status == service.MatchingLayoutSelectionSelected && len(step.ids) > 1 {
			var otherIDs []string
			var others []persistence.ProviderMatchingSnapshot
			for _, id := range step.ids {
				if id != current.ReleaseID {
					otherIDs = append(otherIDs, id)
					others = append(others, available[id])
				}
			}
			alt, _, err := service.SelectRecoveryLayout(p.ctx, input, otherIDs, others)
			if err != nil {
				return err
			}
			if service.RecoveryLayoutsTied(alt.Decision, current) {
				report.Tied++
				report.TiedFiles += len(current.Choices)
				eligible = service.MatchingLayoutSelection{Status: service.MatchingLayoutSelectionNone}
			} else if alt.Decision.Status == service.MatchingLayoutSelectionIndeterminate {
				eligible = alt.Decision
			}
		}
		report.AfterTieCheck.compare(previousEligible, eligible)
		previousEligible = eligible
		prev = current
	}
	return nil
}

type jointReport struct {
	Unavailable   int `json:"groups_missing_snapshots"`
	Groups        int `json:"selected_groups"`
	Files         int `json:"assigned_files"`
	Partial       int `json:"partial"`
	Incomplete    int `json:"selected_despite_incomplete_search"`
	Indeterminate int `json:"indeterminate"`
	Competing     int `json:"selected_with_competitors"`
	EqualScore    int `json:"same_pass_equal_score"`
}

// Measure the unchanged production selector, including choices that a recovery
// policy might withhold. Never turn these observations into accepted decisions.
func (r *combinedReport) recordJoint(
	input persistence.RecoveryDiagnosticInput,
	snapshots []persistence.ProviderMatchingSnapshot,
	stage service.MatchingLayoutStage,
	edges []service.MatchingInput,
	passed []service.MatchingLayoutSelection,
	incomplete, multiPassed bool,
) error {
	selected := stage.Decision
	switch selected.Status {
	case service.MatchingLayoutSelectionIndeterminate:
		r.Joint.Indeterminate++
		return nil
	case service.MatchingLayoutSelectionNone:
		if len(passed) != 0 {
			return errors.New("joint recovery lost a qualifying layout")
		}
		return nil
	case service.MatchingLayoutSelectionSelected:
	default:
		return errors.New("invalid joint recovery status")
	}
	found, tied := false, false
	for _, alt := range passed {
		if alt.ReleaseID == selected.ReleaseID {
			found = maps.Equal(selected.Choices, alt.Choices)
		} else if service.RecoveryLayoutsTied(alt, selected) {
			tied = true
		}
	}
	if !found {
		return errors.New("joint recovery changed the assignment within an edition")
	}
	r.Joint.Groups++
	r.Joint.Files += len(stage.Assignments)
	if tied {
		r.Joint.EqualScore++
	}
	category := "joint_single"
	switch {
	case incomplete:
		r.Joint.Incomplete++
		category = "joint_incomplete"
	case len(passed) > 1:
		r.Joint.Competing++
		category = "joint_competing"
	case multiPassed:
		category = "joint_multiple_isrc"
	}
	for _, snapshot := range snapshots {
		if snapshot.Releases[0].ProviderKey != selected.ReleaseID {
			continue
		}
		if len(stage.Assignments) != len(input.Tags) || !coversEdition(stage, snapshot) {
			r.Joint.Partial++
		}
		audit, err := auditEdition(input, snapshot.Releases[0], stage.Assignments, edges)
		if err != nil {
			return err
		}
		audit.recordingReleases(input, snapshot, edges)
		r.auditGroup(category, []editionAudit{audit})
		return nil
	}
	return errors.New("joint recovery selected an unknown release")
}

// A recording lookup may list other editions that the retrieval stages missed.
// Count only positive evidence: the embedded release list need not be exhaustive.
func (a editionAudit) recordingReleases(input persistence.RecoveryDiagnosticInput, snapshot persistence.ProviderMatchingSnapshot, edges []service.MatchingInput) {
	type edition struct {
		ID, Title, Disambiguation, Date string
	}
	byRecording := make(map[string][]edition)
	codes := make(map[string][]string)
	tags := make(map[domain.MediaVariantID]map[string][]string)
	for i, member := range input.Intent.CapturedMembers {
		tags[member.MemberID] = input.Tags[i]
	}
	for _, entity := range snapshot.ProjectionEntities {
		var direct struct {
			ID       string
			Releases []edition
			ISRCs    []string
		}
		if entity.Kind == "recording" && json.Unmarshal(entity.RawSource, &direct) == nil && direct.ID == entity.ProviderKey {
			byRecording[entity.ProviderKey] = direct.Releases
			codes[entity.ProviderKey] = policy.RecoveryISRCCodes(map[string][]string{"ISRC": direct.ISRCs})
		}
	}
	releaseID := snapshot.Releases[0].ProviderKey
	common := make(map[string]int)
	commonYear := make(map[string]int)
	seen := make(map[domain.MediaVariantID]bool)
	for _, edge := range edges {
		if edge.ReleaseID != releaseID || a.recordings[edge.FileID] != edge.RecordingID || seen[edge.FileID] {
			continue
		}
		seen[edge.FileID] = true
		fileTags := tags[edge.FileID]
		dates, _ := policy.ReleaseRankHints(fileTags)
		fileCodes := policy.RecoveryISRCCodes(fileTags)
		if len(fileCodes) > 0 {
			state := "isrc_conflict"
			if len(codes[edge.RecordingID]) == 0 {
				state = "isrc_unavailable"
			}
			for _, code := range fileCodes {
				for _, providerCode := range codes[edge.RecordingID] {
					if code == providerCode {
						state = "isrc_equal"
					}
				}
			}
			a.counts[state]++
		}
		album := compilation.Normalize(strings.Join(edge.AssignmentInput.ReleaseTitle.Source, " "))
		distinct := make(map[string]bool)
		for _, other := range byRecording[edge.RecordingID] {
			if other.ID == "" || distinct[other.ID] {
				continue
			}
			distinct[other.ID] = true
			if other.ID == releaseID {
				a.counts["selected_release_listed"]++
			} else {
				if album != "" && compilation.Normalize(domain.ReleaseTitle(other.Title, other.Disambiguation)) == album {
					common[other.ID]++
				}
				switch dateDifference(dates, other.Date) {
				case "equal", "different_precision", "same_year":
					commonYear[other.ID]++
				}
			}
		}
	}
	for _, n := range commonYear {
		if n == len(a.recordings) {
			a.counts["groups_with_another_matching_year"]++
			break
		}
	}
	for _, n := range common {
		if n == len(a.recordings) {
			a.counts["groups_with_another_exact_album"]++
			break
		}
	}
}

func coversEdition(stage service.MatchingLayoutStage, snapshot persistence.ProviderMatchingSnapshot) bool {
	seen := make(map[string]bool)
	for _, id := range stage.Decision.Choices {
		seen[id] = true
	}
	return len(seen) == len(snapshot.Releases[0].Tracks)
}
