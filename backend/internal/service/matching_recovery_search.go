package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// CheckRecoveryEdition measures a single candidate against the original
// two-pass layout. Its result is not a decision among competitors.
func CheckRecoveryEdition(
	ctx context.Context,
	input persistence.RecoveryDiagnosticInput,
	snapshot persistence.ProviderMatchingSnapshot,
) (MatchingLayoutStage, []MatchingInput, error) {
	if len(snapshot.Releases) != 1 {
		return MatchingLayoutStage{}, nil, fmt.Errorf("expected a single diagnostic release")
	}
	return SelectRecoveryLayout(
		ctx,
		input,
		[]string{snapshot.Releases[0].ProviderKey},
		[]persistence.ProviderMatchingSnapshot{snapshot},
	)
}

// SelectRecoveryLayout compares the entire recovery shortlist in one incoming
// layout stage. Each ID must have its own fully hydrated snapshot in the same order.
func SelectRecoveryLayout(
	ctx context.Context,
	input persistence.RecoveryDiagnosticInput,
	ids []string,
	snapshots []persistence.ProviderMatchingSnapshot,
) (MatchingLayoutStage, []MatchingInput, error) {
	captures, threshold, err := persistence.DecodeMatchingLayoutTarget(
		input.Intent.LayoutTarget, input.Group.ID, MatchingLayoutPolicyVersion,
	)
	if err != nil {
		return MatchingLayoutStage{}, nil, err
	}
	if len(ids) != len(snapshots) {
		return MatchingLayoutStage{}, nil, fmt.Errorf("recovery shortlist has %d IDs but %d snapshots", len(ids), len(snapshots))
	}
	releases := make([]catalogdb.MatchingRelease, 0, len(snapshots))
	for i, snapshot := range snapshots {
		if len(snapshot.Releases) != 1 || snapshot.Releases[0].ProviderKey != ids[i] {
			return MatchingLayoutStage{}, nil, fmt.Errorf("expected a single recovery release %q in snapshot %d", ids[i], i)
		}
		releases = append(releases, snapshot.Releases[0])
	}

	var edges []MatchingInput
	stage, err := calculateIncomingMatchingLayoutStage(
		ctx, captures, ids, releases, threshold,
		func() ([]MatchingInput, error) {
			// Only the scored edges are joined; recording evidence stays local to the edition.
			var combined []MatchingInput
			for i, snapshot := range snapshots {
				candidateEdges, err := BuildLayoutMatchingInputs(captures, snapshot, nil, nil)
				if err != nil {
					return nil, fmt.Errorf("score recovery release %q: %w", ids[i], err)
				}
				combined = append(combined, candidateEdges...)
			}
			edges = combined
			return edges, nil
		},
	)
	return stage, edges, err
}

// RecoveryLayoutsTied reports whether the production selector would need its
// stable ID tie-break. Rounded float scores are not reliable for this check.
func RecoveryLayoutsTied(a, b MatchingLayoutSelection) bool {
	return a.Status == MatchingLayoutSelectionSelected && b.Status == MatchingLayoutSelectionSelected &&
		a.ReleaseID != b.ReleaseID && a.FullEdition == b.FullEdition && len(a.Choices) == len(b.Choices) &&
		a.exactScore != nil && b.exactScore != nil && a.exactScore.Cmp(b.exactScore) == 0
}

// RecoveryParticipantHeaders reads the complete catalogue of a fitting
// participant. The caller supplies only the first hit of one alternative query.
func RecoveryParticipantHeaders(
	ctx context.Context,
	provider *musicbrainz.Provider,
	members []persistence.MatchingAcquisitionCapturedMember,
	artistID string,
) ([]MatchingReleaseHeader, bool, error) {
	artist, err := provider.LookupArtist(ctx, artistID)
	if err != nil {
		return nil, false, err
	}
	score, available, err := MatchingArtistFit(members, artist.Entity.Name)
	if err != nil || !available || score < matchingLocalRecheckArtistFitMinimum {
		return nil, false, err
	}
	var releases []musicbrainz.Entity
	total := -1
	for {
		page, err := provider.BrowseReleasesByArtist(ctx, artistID, len(releases), artistDiscographyPageSize)
		if err != nil {
			return nil, true, err
		}
		if total < 0 {
			total = page.Count
		}
		releases = append(releases, page.Items...)
		if total != page.Count || len(releases) > total || (len(page.Items) == 0 && len(releases) < total) {
			return nil, true, fmt.Errorf("inconsistent diagnostic artist catalogue")
		}
		if len(releases) == total {
			break
		}
	}
	headers, err := RecoveryReleaseHeaders(releases)
	return headers, true, err
}

// RecoveryReleaseHeaders projects release entities without filtering or ranking.
func RecoveryReleaseHeaders(releases []musicbrainz.Entity) ([]MatchingReleaseHeader, error) {
	headers := make([]MatchingReleaseHeader, 0, len(releases))
	for _, item := range releases {
		var raw musicBrainzMatchingReleaseHeader
		if err := json.Unmarshal(item.Raw, &raw); err != nil {
			return nil, fmt.Errorf("decode diagnostic release %q: %w", item.ID, err)
		}
		header, err := raw.shortlistHeader()
		if err != nil {
			return nil, fmt.Errorf("project diagnostic release %q: %w", item.ID, err)
		}
		headers = append(headers, header)
	}
	return headers, nil
}

// RecoveryRecordingHeaders projects every distinct nested release on a bounded
// recording search page. A medium's track count is not a release position count.
func RecoveryRecordingHeaders(page musicbrainz.SearchResult) ([]MatchingReleaseHeader, error) {
	ids, err := fallbackSearchReleaseKeys("provider_recording_search", page.Raw)
	if err != nil {
		return nil, fmt.Errorf("validate diagnostic recording search: %w", err)
	}
	var envelope struct {
		Recordings []struct {
			Releases []musicBrainzMatchingReleaseHeader `json:"releases"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(page.Raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode diagnostic recording search headers: %w", err)
	}
	byID := make(map[string]MatchingReleaseHeader, len(ids))
	for _, recording := range envelope.Recordings {
		for _, release := range recording.Releases {
			header, err := release.shortlistHeader()
			if err != nil {
				return nil, fmt.Errorf("project nested diagnostic release %q: %w", release.ID, err)
			}
			keepRecoveryHeader(byID, header)
		}
	}
	headers := make([]MatchingReleaseHeader, 0, len(ids))
	for _, id := range ids {
		headers = append(headers, byID[id])
	}
	if err := validateMatchingSearchHeaderKeys(ids, headers); err != nil {
		return nil, err
	}
	return headers, nil
}

// RecoveryLocalHeader projects a release from normalized provider source fields.
func RecoveryLocalHeader(id string, fields json.RawMessage) (MatchingReleaseHeader, error) {
	return matchingCanonicalReleaseHeader(id, fields)
}

// RankRecoveryCandidates deduplicates all recovery sources before applying
// the shared top-ten once, using the original group evidence for every release.
func RankRecoveryCandidates(
	members []persistence.MatchingAcquisitionCapturedMember,
	sources ...[]MatchingReleaseHeader,
) ([]string, error) {
	byID := make(map[string]MatchingReleaseHeader)
	for _, source := range sources {
		for _, header := range source {
			id, err := canonicalMBID(header.ID)
			if err != nil {
				return nil, fmt.Errorf("diagnostic release header %q has an invalid identity: %w", header.ID, err)
			}
			if header.PositionCount != nil && *header.PositionCount < 0 {
				return nil, fmt.Errorf("diagnostic release header %q has a negative position count", id)
			}
			header.ID = id
			keepRecoveryHeader(byID, header)
		}
	}
	headers := make([]MatchingReleaseHeader, 0, len(byID))
	for _, header := range byID {
		headers = append(headers, header)
	}
	return RankMatchingReleaseShortlist(members, headers)
}

func keepRecoveryHeader(byID map[string]MatchingReleaseHeader, header MatchingReleaseHeader) {
	current, ok := byID[header.ID]
	if !ok || compareRecoveryHeaders(header, current) < 0 {
		byID[header.ID] = header
	}
}

// Prefer the more complete header (usually the direct release) as a whole,
// never a combination of fields from conflicting projections. Equal evidence
// is resolved by stable field values, not source or provider hit order.
func compareRecoveryHeaders(left, right MatchingReleaseHeader) int {
	if order := cmp.Compare(recoveryHeaderCompleteness(right), recoveryHeaderCompleteness(left)); order != 0 {
		return order
	}
	switch {
	case left.PositionCount == nil && right.PositionCount != nil:
		return 1
	case left.PositionCount != nil && right.PositionCount == nil:
		return -1
	}
	var countOrder int
	if left.PositionCount != nil {
		countOrder = cmp.Compare(*left.PositionCount, *right.PositionCount)
	}
	return cmp.Or(
		cmp.Compare(left.Title, right.Title),
		cmp.Compare(left.Disambiguation, right.Disambiguation),
		cmp.Compare(left.Date, right.Date),
		cmp.Compare(left.ArtistCredit, right.ArtistCredit),
		slices.Compare(left.ArtistCredits, right.ArtistCredits),
		slices.Compare(left.CatalogNumbers, right.CatalogNumbers),
		countOrder,
	)
}

func recoveryHeaderCompleteness(header MatchingReleaseHeader) int {
	var count int
	for _, value := range []string{header.Title, header.Date, header.Disambiguation} {
		if strings.TrimSpace(value) != "" {
			count++
		}
	}
	if strings.TrimSpace(header.ArtistCredit) != "" || slices.ContainsFunc(header.ArtistCredits, recoveryNonblank) {
		count++
	}
	if slices.ContainsFunc(header.CatalogNumbers, recoveryNonblank) {
		count++
	}
	if header.PositionCount != nil {
		count++
	}
	return count
}

func recoveryNonblank(value string) bool {
	return strings.TrimSpace(value) != ""
}
