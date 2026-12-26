package catalog

import (
	"context"
	"maps"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type recordingBrowse struct {
	releaseMBID string
	positions   []string // One recording MBID per track, including repeats and non-targets.
	targets     []string
}

// planRecordingRequests partitions only the MBIDs still needed by the caller.
func planRecordingRequests(
	releases []catalogdb.MatchingRelease,
	needed []string,
) (browse []recordingBrowse, direct []string) {
	const pageSize = musicbrainz.RecordingBrowseLimit
	remaining := make(map[string]bool, len(needed))
	for _, id := range needed {
		remaining[id] = true
	}
	if len(remaining) < 2 {
		return nil, slices.Sorted(maps.Keys(remaining))
	}

	var candidates []recordingBrowse
	for i := range releases {
		release := &releases[i]
		if !release.Complete {
			continue
		}
		candidate := recordingBrowse{
			releaseMBID: release.ProviderKey,
			positions:   make([]string, len(release.Tracks)),
		}
		for j := range release.Tracks {
			id := release.Tracks[j].RecordingProviderKey
			candidate.positions[j] = id
			if remaining[id] {
				candidate.targets = append(candidate.targets, id)
			}
		}
		slices.Sort(candidate.targets)
		candidate.targets = slices.Compact(candidate.targets)
		candidates = append(candidates, candidate)
	}

	for len(remaining) > 1 {
		best, savings := -1, 0
		for i := range candidates {
			candidate := &candidates[i]
			candidate.targets = slices.DeleteFunc(candidate.targets, func(id string) bool { return !remaining[id] })
			pages := (len(candidate.positions) + pageSize - 1) / pageSize
			saved := len(candidate.targets) - pages
			if saved <= 0 {
				continue
			}
			if saved > savings || (saved == savings && candidate.releaseMBID < candidates[best].releaseMBID) {
				best, savings = i, saved
			}
		}
		if best < 0 {
			break
		}
		chosen := candidates[best]
		browse = append(browse, chosen)
		candidates = slices.Delete(candidates, best, best+1)
		for _, id := range chosen.targets {
			delete(remaining, id)
		}
	}
	return browse, slices.Sorted(maps.Keys(remaining))
}

// BrowseRecordingTargets runs the economical requests, then returns only
// outstanding dependencies. A transport failure stops admission of the rest.
func BrowseRecordingTargets(ctx context.Context, releases []catalogdb.MatchingRelease, needed []string,
	fetch func(context.Context, string, []string, []string) ([]string, error),
) ([]string, error) {
	batches, direct := planRecordingRequests(releases, needed)
	for _, batch := range batches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		covered, err := fetch(ctx, batch.releaseMBID, batch.positions, batch.targets)
		if err != nil {
			return nil, err
		}
		for _, id := range batch.targets {
			if !slices.Contains(covered, id) {
				direct = append(direct, id)
			}
		}
	}
	slices.Sort(direct)
	return direct, ctx.Err()
}
