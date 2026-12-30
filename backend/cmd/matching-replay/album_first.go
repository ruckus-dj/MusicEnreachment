package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type albumFirstReport struct {
	DatabaseErrors int             `json:"database_errors"`
	ProviderErrors int             `json:"provider_setup_errors"`
	ReplayErrors   int             `json:"replay_errors"`
	Groups         int             `json:"groups"`
	Files          int             `json:"files"`
	NoCapturedTags int             `json:"groups_without_captured_tags"`
	ArtistRoute    albumFirstRoute `json:"artist_route"`
	FallbackRoute  albumFirstRoute `json:"fallback_route"`
	Requests       int64           `json:"requests"`
}

type albumFirstRoute struct {
	Groups         int                         `json:"groups"`
	Files          int                         `json:"files"`
	AssignedGroups int                         `json:"assigned_groups"`
	AssignedFiles  int                         `json:"assigned_files"`
	NoPlan         int                         `json:"groups_without_plan"`
	HitGroups      int                         `json:"search_hit_groups"`
	HitFiles       int                         `json:"search_hit_files"`
	BackupGroups   int                         `json:"backup_hit_groups"`
	BackupFiles    int                         `json:"backup_hit_files"`
	EmptyGroups    int                         `json:"groups_with_only_empty_searches"`
	ErrorGroups    int                         `json:"groups_with_provider_errors"`
	Stages         map[string]*albumFirstStage `json:"stages"`
}

type albumFirstStage struct {
	InvalidPages    int `json:"invalid_pages,omitempty"`
	MissingReleases int `json:"missing_releases,omitempty"`
	Candidates      int `json:"candidate_releases"`
	MaxCandidates   int `json:"max_candidate_releases"`
	Attempts        int `json:"attempts"`
	Empty           int `json:"empty"`
	Errors          int `json:"errors"`
	AssignedGroups  int `json:"assigned_groups"`
	AssignedFiles   int `json:"assigned_files"`
	HitGroups       int `json:"hit_groups"`
	HitFiles        int `json:"hit_files"`
}

func runAlbumFirst(dsn string, output io.Writer) int {
	report := readAlbumFirst(dsn)
	if json.NewEncoder(output).Encode(report) != nil || report.DatabaseErrors != 0 ||
		report.ProviderErrors != 0 || report.ReplayErrors != 0 ||
		report.ArtistRoute.ErrorGroups != 0 || report.FallbackRoute.ErrorGroups != 0 {
		return 1
	}
	return 0
}

func readAlbumFirst(dsn string) (report albumFirstReport) {
	defer func() {
		if recover() != nil {
			// A database or provider panic must not print its input.
			report = albumFirstReport{ReplayErrors: 1}
		}
	}()
	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	partition, err := persistence.NewIncomingGroupingRepository(db).ReadPartition(ctx)
	if err != nil {
		return albumFirstReport{DatabaseErrors: 1}
	}
	report.ArtistRoute.Stages = make(map[string]*albumFirstStage)
	report.FallbackRoute.Stages = make(map[string]*albumFirstStage)
	if len(partition.Groups) == 0 {
		return report
	}
	saved := make(map[uuid.UUID]decision)
	err = persistence.ReadMatchingDiagnosticSnapshot(ctx, db, func(row persistence.MatchingDiagnosticDatabaseRow) {
		members := make(map[domain.MediaVariantID]struct{}, len(row.Members))
		for _, id := range row.Members {
			members[id] = struct{}{}
		}
		if d, ok := decodeDecision(row.Evidence, members); ok && len(d.assignments) != 0 {
			saved[d.GroupID] = d
		}
	})
	if err != nil {
		return albumFirstReport{DatabaseErrors: 1}
	}
	byLocation := make(map[uuid.UUID]persistence.IncomingGroupingCapture, len(partition.Captures))
	for _, capture := range partition.Captures {
		byLocation[capture.LocationID] = capture
	}

	// No network call holds a diagnostic database snapshot open. Use the same
	// governed adapter as recovery replay, with no persistent provider cache.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	probe, err := newLiveProbe(ctx, registry, persistence.NewProviderCacheRepository(db))
	if err != nil {
		report.ProviderErrors++
	}
	for _, group := range partition.Groups {
		report.addGroup(group, byLocation, saved[group.ID], probe)
	}
	if probe != nil {
		report.Requests = probe.requests.Load()
	}
	return report
}

func (r *albumFirstReport) addGroup(
	group persistence.IncomingGroupingGroup,
	byLocation map[uuid.UUID]persistence.IncomingGroupingCapture,
	baseline decision,
	probe *liveProbe,
) {
	files := len(group.Members) + len(group.UnreadyMembers)
	r.Groups++
	r.Files += files

	captures := make([]persistence.IncomingGroupingCapture, 0, len(group.Locations))
	for _, location := range group.Locations {
		capture, ok := byLocation[location.LocationID]
		if !ok || capture.RootStale || capture.MemberID() != location.VariantID ||
			capture.WorkID != location.WorkID || capture.RootID != location.RootID ||
			capture.ConfiguredPath != location.ConfiguredPath || capture.InventoryPath != location.InventoryPath ||
			capture.RelativePath != location.RelativePath || capture.SizeBytes != location.SizeBytes ||
			!capture.Mtime.Equal(location.Mtime) {
			continue
		}
		captures = append(captures, capture)
	}
	members := persistence.MatchingMembersFromCaptures(captures)
	if len(members) == 0 {
		r.NoCapturedTags++
	}
	tagSets, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		r.ReplayErrors++
		return
	}
	plan, artistRoute := policy.PlanFallbackQueries(tagSets)
	route := &r.FallbackRoute
	if artistRoute {
		route = &r.ArtistRoute
	}
	route.Groups++
	route.Files += files

	var releaseID string
	var assigned int
	if baseline.SelectedRelease != nil {
		for _, id := range group.Members {
			media, confirmed := id.MediaID()
			if _, ok := baseline.assignments[media]; confirmed && ok {
				assigned++
			}
		}
		for _, id := range group.UnreadyMembers {
			media, confirmed := id.MediaID()
			if _, ok := baseline.assignments[media]; confirmed && ok {
				assigned++
			}
		}
		if assigned != 0 {
			releaseID = baseline.SelectedRelease.ProviderReleaseKey
			route.AssignedGroups++
			route.AssignedFiles += assigned
		}
	}
	if len(plan.Stages) == 0 {
		// Artist routing is counted separately; artist hits are not release
		// search hits and browsing a discography is outside this diagnostic.
		route.NoPlan++
		return
	}
	if probe != nil {
		route.search(probe, plan, releaseID, assigned)
	}
}

func (r *albumFirstRoute) search(probe *liveProbe, plan policy.TypedFallbackQueryPlan, releaseID string, assigned int) {
	var failed, failedSearch, searched, nonempty, recovered bool
	for _, stage := range plan.Stages {
		if probe.ctx.Err() != nil {
			// Don't count a canceled, unattempted stage as an empty result.
			failed, failedSearch = true, true
			break
		}
		counts := r.Stages[stage.Kind]
		if counts == nil {
			counts = new(albumFirstStage)
			r.Stages[stage.Kind] = counts
		}
		counts.Attempts++
		if assigned != 0 {
			counts.AssignedGroups++
			counts.AssignedFiles += assigned
		}
		direct := stage.Kind == "release_id"
		searched = searched || !direct
		candidateIDs, err := probe.albumFirstReleaseIDs(stage)
		if err != nil {
			counts.Errors++
			switch {
			case errors.Is(err, musicbrainz.ErrInvalidResponse):
				counts.InvalidPages++
			case errors.Is(err, persistence.ErrRecordingReleaseListMissing):
				counts.MissingReleases++
			}
			failed = true
			failedSearch = failedSearch || !direct
			continue
		}
		counts.Candidates += len(candidateIDs)
		counts.MaxCandidates = max(counts.MaxCandidates, len(candidateIDs))
		if len(candidateIDs) == 0 {
			counts.Empty++
			continue
		}
		hit := assigned != 0 && slices.ContainsFunc(candidateIDs, func(id string) bool {
			return strings.EqualFold(id, releaseID)
		})
		if hit {
			counts.HitGroups++
			counts.HitFiles += assigned
		}
		// Exact-ID lookups are reported separately and never mask search recall.
		if direct {
			continue
		}
		nonempty = true
		// Count the first hit once, but measure every applicable search.
		if hit && !recovered {
			recovered = true
			r.HitGroups++
			r.HitFiles += assigned
			if stage.Kind != "album" {
				r.BackupGroups++
				r.BackupFiles += assigned
			}
		}
	}
	if failed {
		r.ErrorGroups++
	}
	if searched && !failedSearch && !nonempty {
		r.EmptyGroups++
	}
}

func (p *liveProbe) albumFirstReleaseIDs(stage policy.TypedFallbackQueryStage) ([]string, error) {
	kind, _, known := policy.ProviderKindForFallbackStage(stage.Kind)
	if !known {
		return nil, musicbrainz.ErrInvalidResponse
	}
	if kind == "provider_release_lookup" {
		result, err := p.provider.LookupRelease(p.ctx, stage.Query)
		if errors.Is(err, musicbrainz.ErrEntityNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []string{result.Entity.ID}, nil
	}
	const top = 10
	limit := min(stage.Limit, top)
	var search func(context.Context, string, int, int) (musicbrainz.SearchResult, error)
	switch kind {
	case "provider_release_search":
		search = p.provider.SearchReleases
	case "provider_recording_search":
		search = p.provider.SearchRecordings
	default:
		return nil, musicbrainz.ErrInvalidResponse
	}
	page, err := search(p.ctx, stage.Query, stage.Offset, limit)
	if err != nil {
		return nil, err
	}
	if page.Offset != stage.Offset || page.Count < len(page.Items) || len(page.Items) > limit ||
		(len(page.Items) == 0 && page.Count != 0) {
		return nil, musicbrainz.ErrInvalidResponse
	}
	return persistence.FallbackSearchReleaseIDs(kind, page.Raw)
}
