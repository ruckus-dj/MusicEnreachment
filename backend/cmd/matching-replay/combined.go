package main

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type combinedReport struct {
	Steps             map[string]*stepReport    `json:"cumulative_steps"`
	Discovery         map[string]*searchCost    `json:"discovery"`
	Hydration         searchCost                `json:"shared_hydration"`
	Joint             jointReport               `json:"joint"`
	Audit             map[string]map[string]int `json:"assignment_audit"`
	Distinct          int                       `json:"distinct_editions"`
	Shortlisted       int                       `json:"shortlisted"`
	Checked           int                       `json:"checked"`
	Fetched           int                       `json:"fresh_editions"`
	Passing           int                       `json:"passing_editions"`
	Empty             int                       `json:"groups_without_candidates"`
	NoLayout          int                       `json:"groups_without_layout"`
	Incomplete        int                       `json:"groups_incomplete"`
	Ambiguous         int                       `json:"groups_ambiguous"`
	Single            int                       `json:"groups_one_passing"`
	SingleFiles       int                       `json:"files_one_passing"`
	PositionRisk      int                       `json:"single_groups_position_conflict"`
	Partial           int                       `json:"single_groups_partial_layout"`
	FullISRC          int                       `json:"local_multi_code_full_coverage"`
	FullISRCInTop     int                       `json:"local_multi_code_shortlisted"`
	FullISRCPassing   int                       `json:"local_multi_code_passing"`
	FullISRCAssigned  int                       `json:"local_multi_code_aligned"`
	FullISRCExact     int                       `json:"local_multi_code_exact_text"`
	FullISRCCompeting int                       `json:"local_multi_code_competing"`
	Truncated         int                       `json:"groups_truncated_page"`
	Outside           int                       `json:"single_groups_outside_shortlist"`
	TextRisk          int                       `json:"single_groups_title_or_album_not_exact"`
	FirstSource       map[string]int            `json:"single_groups_first_source"`
	StrictSource      map[string]int            `json:"full_exact_untrimmed_by_first_source"`
	VerifiedCodes     int                       `json:"full_exact_multi_code_assignments"`
}

func (p *liveProbe) compare(
	input persistence.RecoveryDiagnosticInput,
	stages []policy.RecoveryStage,
	plan policy.ISRCRecoveryPlan,
) error {
	if input.ConfigurationIdentity != p.identity {
		return settings.ErrSettingsConflict
	}
	p.truncated = false
	// Discovery stages do not return passing editions. Even a single hit
	// may have competitors in later stages. Rank once over the entire union.
	type headers = []service.MatchingReleaseHeader
	if p.stats.Combined.Discovery == nil {
		p.stats.Combined.Discovery = make(map[string]*searchCost)
	}
	results, err := policy.ExecuteRecoverySearch(stages, func(stage policy.RecoveryStage) (policy.RecoveryStageResult[headers], error) {
		cost := p.stats.Combined.Discovery[stage.Kind]
		if cost == nil {
			cost = new(searchCost)
			p.stats.Combined.Discovery[stage.Kind] = cost
		}
		defer cost.measure(p, time.Now(), p.requests.Load())
		var response headers
		var err error
		switch stage.Kind {
		case "isrc":
			response, err = p.recordingHeaders(input, plan)
		case "participants":
			response, err = p.participants(input, stage)
		case "album":
			response, err = p.albums(stage)
		default:
			err = errors.New("unknown recovery stage")
		}
		return policy.RecoveryStageResult[headers]{Response: response}, err
	})
	if err != nil {
		return err
	}
	var sources []headers
	distinct := make(map[string]string)
	var steps []searchStep
	for _, stage := range stages {
		items := results.ByKey[stage.Key].Response
		for _, item := range items {
			if distinct[item.ID] == "" {
				distinct[item.ID] = stage.Kind
			}
		}
		sources = append(sources, items)
		ids, err := mbcatalog.RankRecoveryCandidates(input.Intent.CapturedMembers, sources...)
		if err != nil {
			return err
		}
		steps = append(steps, searchStep{kind: stage.Kind, ids: ids})
	}
	p.stats.Combined.Distinct += len(distinct)
	return p.checkShortlist(input, plan, steps, distinct)
}

func (p *liveProbe) recordingHeaders(
	input persistence.RecoveryDiagnosticInput, plan policy.ISRCRecoveryPlan,
) ([]service.MatchingReleaseHeader, error) {
	var headers []service.MatchingReleaseHeader
	for _, candidate := range plan.Candidates {
		header, err := mbcatalog.RecoveryLocalHeader(candidate.ReleaseID, input.ReleaseFields[candidate.ReleaseID])
		if err != nil {
			return nil, err
		}
		headers = append(headers, header)
	}
	if search := plan.RecordingSearch; p.full && search != nil {
		p.stats.RecordingSearches++
		page, err := p.provider.SearchRecordings(p.ctx, search.Query, search.Offset, search.Limit)
		if err != nil {
			return nil, err
		}
		if page.Offset != search.Offset || page.Count < len(page.Items) || len(page.Items) > search.Limit ||
			len(page.Items) == 0 && page.Count != 0 {
			return nil, musicbrainz.ErrInvalidResponse
		}
		p.truncated = page.Count > len(page.Items)
		found, err := mbcatalog.RecoveryRecordingHeaders(page)
		if err != nil {
			return nil, err
		}
		headers = append(headers, found...)
	}
	return headers, nil
}

func (p *liveProbe) checkShortlist(
	input persistence.RecoveryDiagnosticInput, plan policy.ISRCRecoveryPlan, steps []searchStep, sources map[string]string,
) error {
	stats := &p.stats.Combined
	var ids []string
	if len(steps) != 0 {
		ids = steps[len(steps)-1].ids
	}
	stats.Shortlisted += len(ids)
	fullCodes := make(map[string]bool)
	for _, candidate := range plan.Candidates {
		if candidate.Codes > 1 && candidate.Coverage == len(input.Tags) {
			stats.FullISRC++
			if slices.Contains(ids, candidate.ReleaseID) {
				stats.FullISRCInTop++
				fullCodes[candidate.ReleaseID] = true
			}
		}
	}
	if p.truncated {
		stats.Truncated++
	}
	incomplete := p.truncated || plan.RecordingSearch != nil && (!p.full || plan.OmittedCodes > 0)
	var passing, files int
	var conflict, partial, exact, verifiedCodes bool
	var source string
	var multiPassed bool
	var audits []editionAudit
	var snapshots []persistence.ProviderMatchingSnapshot
	var passed []service.MatchingLayoutSelection
	for _, id := range ids {
		snapshot, err := p.cache.GetCanonicalMusicBrainzMatchingSnapshot(
			p.ctx, persistence.NormalizeMusicBrainzEndpoint(p.provider.Endpoint()), p.identity, []string{id}, nil,
		)
		if err == nil {
			err = persistence.ProjectRecoveryTracks(&snapshot)
		}
		if errors.Is(err, persistence.ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, persistence.ErrMatchingRecordingCardsUnavailable) {
			if !p.full {
				incomplete = true
				continue
			}
			start, requests := time.Now(), p.requests.Load()
			snapshot, err = p.recordings.FetchRecoverySnapshot(p.ctx, p.provider, id)
			stats.Hydration.measure(p, start, requests)
			if err == nil {
				stats.Fetched++
			}
		}
		if err != nil {
			return err
		}
		snapshots = append(snapshots, snapshot)
		layout, edges, err := service.CheckRecoveryEdition(p.ctx, input, snapshot)
		if err != nil {
			return err
		}
		stats.Checked++
		switch layout.Decision.Status {
		case service.MatchingLayoutSelectionNone:
			continue
		case service.MatchingLayoutSelectionSelected:
			passed = append(passed, layout.Decision)
			passing++
			stats.Passing++
			if fullCodes[id] {
				stats.FullISRCPassing++
			}
			files = len(layout.Assignments)
			partial = !coversEdition(layout, snapshot) || files != len(input.Tags)
			source = sources[id]
			conflict, exact, verifiedCodes = checkAssignments(input, snapshot, layout.Assignments)
			audit, err := auditEdition(input, snapshot.Releases[0], layout.Assignments, edges)
			if err != nil {
				return err
			}
			audits = append(audits, audit)
			if fullCodes[id] {
				multiPassed = true
				if verifiedCodes && !conflict && !partial {
					stats.FullISRCAssigned++
				}
				if exact {
					stats.FullISRCExact++
				}
			}
		default:
			incomplete = true
		}
	}
	if multiPassed && passing > 1 {
		stats.FullISRCCompeting++
	}
	if len(ids) != 0 {
		var stage service.MatchingLayoutStage
		if len(snapshots) != len(ids) {
			stats.Joint.Unavailable++
			stage.Decision.Status = service.MatchingLayoutSelectionIndeterminate
		} else {
			var edges []service.MatchingInput
			var err error
			stage, edges, err = service.SelectRecoveryLayout(p.ctx, input, ids, snapshots)
			if err != nil {
				return err
			}
			if err := stats.recordJoint(input, snapshots, stage, edges, passed, incomplete, fullCodes[stage.Decision.ReleaseID]); err != nil {
				return err
			}
		}
		if err := p.compareSteps(input, steps, snapshots, stage); err != nil {
			return err
		}
	}
	switch {
	case incomplete:
		stats.Incomplete++
	case len(ids) == 0:
		stats.Empty++
	case passing == 0:
		stats.NoLayout++
	case passing > 1:
		stats.Ambiguous++
		stats.auditGroup("ambiguous", audits)
	default:
		category := "other_single"
		if multiPassed {
			category = "multiple_isrc"
		} else if !partial && !conflict && exact && len(sources) == len(ids) {
			category = "full_exact"
		}
		stats.auditGroup(category, audits)
		stats.Single++
		stats.SingleFiles += files
		if stats.FirstSource == nil {
			stats.FirstSource = make(map[string]int)
			stats.StrictSource = make(map[string]int)
		}
		stats.FirstSource[source]++
		if !partial && !conflict && exact && len(sources) == len(ids) {
			stats.StrictSource[source]++
			if verifiedCodes {
				stats.VerifiedCodes++
			}
		}
		if len(sources) > len(ids) {
			stats.Outside++
		}
		if !exact {
			stats.TextRisk++
		}
		if conflict {
			stats.PositionRisk++
		}
		if partial {
			stats.Partial++
		}
	}
	return nil
}

// Keep contradictions visible even if the weighted layout score passes.
func checkAssignments(
	input persistence.RecoveryDiagnosticInput,
	snapshot persistence.ProviderMatchingSnapshot,
	assignments []service.MatchingLayoutAssignment,
) (conflict, exact, verifiedCodes bool) {
	exact = true
	release := snapshot.Releases[0]
	recordings := make(map[string][]string)
	for _, entity := range snapshot.ProjectionEntities {
		var fields struct {
			Codes []string `json:"isrcs"`
		}
		if entity.Kind == "recording" && json.Unmarshal(entity.Fields, &fields) == nil {
			recordings[entity.ProviderKey] = policy.RecoveryISRCCodes(map[string][]string{"ISRC": fields.Codes})
		}
	}
	confirmed := make(map[string]bool)
	tags := make(map[domain.MediaVariantID]map[string][]string, len(input.Tags))
	for i, member := range input.Intent.CapturedMembers {
		tags[member.MemberID] = input.Tags[i]
	}
	tracks := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack, len(release.Tracks))
	for _, track := range release.Tracks {
		tracks[track.ID] = track
	}
	for _, pair := range assignments {
		track, exists := tracks[pair.ProviderTrackID]
		fileTags, known := tags[pair.FileMemberID]
		if !exists || !known {
			return true, false, false
		}
		codes := policy.RecoveryISRCCodes(fileTags)
		if len(codes) == 1 && slices.Contains(recordings[track.RecordingProviderKey], codes[0]) {
			confirmed[codes[0]] = true
		}
		var title, album bool
		for key, values := range fileTags {
			var expected int
			switch compilation.Normalize(key) {
			case "title", "tracktitle", "track title":
				title = true
				exact = exact && exactTag(values, track.TrackTitle)
				continue
			case "album", "albumtitle", "album title":
				album = true
				exact = exact && exactTag(values, release.Name)
				continue
			case "track", "tracknumber", "track_number", "track number":
				expected = track.Position + 1
			case "disc", "discnumber", "disc_number", "disc number", "partnumber":
				expected = track.Medium + 1
			default:
				continue
			}
			actual, invalid, conflicting := compilation.Position(values)
			if invalid || conflicting || actual != 0 && actual != expected {
				conflict = true
			}
		}
		exact = exact && title && album
	}
	return conflict, exact, len(confirmed) > 1 && len(confirmed) == len(input.Tags)
}

func exactTag(values []string, target string) bool {
	target = compilation.Normalize(target)
	return target != "" && len(values) == 1 && compilation.Normalize(values[0]) == target
}
