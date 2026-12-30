package service

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type PublishedEditionRechecker struct {
	Repository *persistence.SetupManagerRepository
}

func (r *PublishedEditionRechecker) RecheckPublishedEditions(ctx context.Context, code string, sourceID uuid.UUID,
	configurationIdentity string, delta *persistence.MusicBrainzEditionDelta,
) error {
	if code != "musicbrainz" || r == nil || r.Repository == nil {
		return catalog.ErrIncomplete
	}
	return r.Repository.ApplyPublishedEditions(ctx, sourceID, configurationIdentity, delta, comparePublishedEditions)
}

// Build the sources once. In particular, never compare a historical pair
// confidence from CURRENT with a fresh album score from the new list.
func comparePublishedEditions(ctx context.Context, album persistence.PublishedAlbum) (uuid.UUID, []persistence.MatchingLayoutDecisionAssignment, error) {
	if album.CurrentKey == "" {
		return uuid.Nil, nil, catalog.ErrIncomplete
	}
	rows := album.Snapshot.Releases
	reader := catalogdb.SnapshotReader{ProviderCode: "musicbrainz"}
	releases, err := reader.LoadReleases(album.Snapshot.Source.ProviderID, rows, domain.ReleaseMatching())
	if err != nil {
		return uuid.Nil, nil, err
	}
	return rankPublishedEditions(ctx, album, rows, releases)
}

// Additional bindings may cover only some CURRENT positions. The caller must
// verify full CURRENT coverage before replacing the published edition.
func rankPublishedEditions(ctx context.Context, album persistence.PublishedAlbum, rows []catalogdb.MatchingRelease, releases []domain.Release) (uuid.UUID, []persistence.MatchingLayoutDecisionAssignment, error) {
	view, err := incomingFilesFromCaptures(album.Captures)
	if err != nil {
		return uuid.Nil, nil, err
	}
	sources, err := matchingSources(view.Files, album.Captures, true)
	if err != nil {
		return uuid.Nil, nil, err
	}
	expected := make(map[string]bool)
	for _, id := range album.Positions {
		expected[id.String()] = true
	}
	if len(sources) == 0 || len(sources) != len(expected) || !validMatchingConfidence(album.Threshold) {
		return uuid.Nil, nil, catalog.ErrIncomplete
	}
	for _, source := range sources {
		if !expected[source.ID] {
			return uuid.Nil, nil, catalog.ErrIncomplete
		}
	}
	if len(releases) != len(rows) {
		return uuid.Nil, nil, catalog.ErrIncomplete
	}
	acoustic := acousticByRecording(album.Captures, nil)
	cardAt := func(i int) (matching.TrialRelease, error) {
		row := rows[i]
		if !row.Complete || row.ID == uuid.Nil || (len(row.Tracks) == 0 && album.CurrentKey != "") {
			return matching.TrialRelease{}, catalog.ErrIncomplete
		}
		if len(row.Tracks) == 0 {
			return matching.TrialRelease{}, nil
		}
		card, err := matchingEdition(releases[i], row, acoustic)
		if err == nil && card.ID != row.ProviderKey {
			err = catalog.ErrIncomplete
		}
		return card, err
	}
	if album.AdmitEdition != nil {
		cards := make([]matching.TrialRelease, len(rows))
		found := album.CurrentKey == ""
		hasTracks := false
		for i := range rows {
			cards[i], err = cardAt(i)
			if err != nil {
				return uuid.Nil, nil, err
			}
			found = found || cards[i].ID == album.CurrentKey
			hasTracks = hasTracks || len(rows[i].Tracks) != 0
		}
		if !found {
			return uuid.Nil, nil, catalog.ErrIncomplete
		}
		if !hasTracks {
			// A valid empty discovery may complete, but no trial ran.
			return uuid.Nil, nil, ctx.Err()
		}
		digest, err := editionScoreDigest(album.CurrentKey, album.Threshold, sources, cards)
		if err != nil {
			return uuid.Nil, nil, err
		}
		if err := album.AdmitEdition(digest); err != nil {
			return uuid.Nil, nil, err
		}
		cardAt = func(i int) (matching.TrialRelease, error) { return cards[i], nil }
	}
	// PreviewTrial is pure and returns context.Canceled only from its
	// direct ctx.Err checks (including solveTrial). Do not classify errors
	// from preparation, storage, or other callbacks by the state of ctx.
	trialError := func(err error) error {
		if album.AdmitEdition != nil && err == context.Canceled && ctx.Err() == context.Canceled {
			return persistence.ErrEditionInterrupted
		}
		return err
	}
	var incumbent *matching.TrialResult
	var challengers matching.TrialRanking
	for i, row := range rows {
		card, err := cardAt(i)
		if err != nil {
			return uuid.Nil, nil, err
		}
		if len(row.Tracks) == 0 {
			continue
		}
		result, err := matching.PreviewTrial(ctx, sources, card, album.Threshold, 1_000_000, nil)
		if err != nil {
			return uuid.Nil, nil, trialError(err)
		}
		if card.ID == album.CurrentKey {
			incumbent = &result
		} else {
			challengers.Consider(result, album.Threshold)
		}
	}
	if album.CurrentKey != "" && incumbent == nil {
		return uuid.Nil, nil, catalog.ErrIncomplete
	}
	best := challengers.Best
	if best == nil || (incumbent != nil && best.Score.Value <= incumbent.Score.Value) {
		return uuid.Nil, nil, trialError(ctx.Err())
	}
	// Coverage applies to the actual winner, never to a convenient runner-up.
	for _, row := range rows {
		if row.ProviderKey != best.ID {
			continue
		}
		tracks := make(map[[2]int]uuid.UUID)
		for _, track := range row.Tracks {
			tracks[[2]int{track.Medium, track.Position}] = track.ID
		}
		var pairs []persistence.MatchingLayoutDecisionAssignment
		for _, file := range view.Files {
			p, ok := best.Selected[file.VariantID.String()]
			if !ok {
				continue
			}
			id := tracks[[2]int{p.Medium, p.Ordinal}]
			if id == uuid.Nil {
				return uuid.Nil, nil, catalog.ErrIncomplete
			}
			pairs = append(pairs, persistence.MatchingLayoutDecisionAssignment{FileMemberID: file.VariantID, ProviderTrackID: id})
		}
		return row.ID, pairs, trialError(ctx.Err())
	}
	return uuid.Nil, nil, catalog.ErrIncomplete
}
