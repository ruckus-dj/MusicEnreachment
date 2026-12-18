package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// CheckRecoveryEdition measures a single candidate against the original
// two-pass layout. A passing candidate is not a decision among competitors.
func CheckRecoveryEdition(
	ctx context.Context,
	input persistence.RecoveryDiagnosticInput,
	snapshot persistence.ProviderMatchingSnapshot,
) (bool, error) {
	captures, threshold, err := persistence.DecodeMatchingLayoutTarget(
		input.Intent.LayoutTarget, input.Group.ID, MatchingLayoutPolicyVersion,
	)
	if err != nil {
		return false, err
	}
	if len(snapshot.Releases) != 1 {
		return false, fmt.Errorf("expected a single diagnostic release")
	}
	stage, err := calculateIncomingMatchingLayoutStage(
		ctx, captures, []string{snapshot.Releases[0].ProviderKey}, snapshot.Releases, threshold,
		func() ([]MatchingInput, error) {
			return BuildLayoutMatchingInputs(captures, snapshot, nil, nil)
		},
	)
	return stage.Decision.Status == MatchingLayoutSelectionSelected, err
}

// RecoveryParticipantShortlist is diagnostic only. The caller supplies the
// first hit of one alternative query, never a list of artists to browse.
func RecoveryParticipantShortlist(
	ctx context.Context,
	provider *musicbrainz.Provider,
	members []persistence.MatchingAcquisitionCapturedMember,
	artistID string,
) (ids []string, fit bool, err error) {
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
	ids, err = RankRecoveryReleases(members, releases)
	return ids, true, err
}

// RankRecoveryReleases keeps alternative search terms out of scoring.
func RankRecoveryReleases(
	members []persistence.MatchingAcquisitionCapturedMember,
	releases []musicbrainz.Entity,
) ([]string, error) {
	headers := make([]MatchingReleaseHeader, 0, len(releases))
	for _, item := range releases {
		var raw musicBrainzMatchingReleaseHeader
		if err := json.Unmarshal(item.Raw, &raw); err != nil {
			return nil, err
		}
		header, err := raw.shortlistHeader()
		if err != nil {
			return nil, err
		}
		headers = append(headers, header)
	}
	return RankMatchingReleaseShortlist(members, headers)
}
