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
	configurationIdentity, listKind, listMBID string, contentRevision int64, candidateKeys []string,
) error {
	if code != "musicbrainz" || r == nil || r.Repository == nil {
		return catalog.ErrIncomplete
	}
	return r.Repository.ApplyPublishedEditions(ctx, sourceID, configurationIdentity, listKind, listMBID, contentRevision, candidateKeys, comparePublishedEditions)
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

// With no incumbent in this catalog the result is evidence for an additional
// binding only. The caller still has to verify coverage of every CURRENT.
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
	var incumbent *matching.TrialResult
	var challengers matching.TrialRanking
	for i, row := range rows {
		if !row.Complete || row.ID == uuid.Nil || (len(row.Tracks) == 0 && album.CurrentKey != "") {
			return uuid.Nil, nil, catalog.ErrIncomplete
		}
		if len(row.Tracks) == 0 {
			continue
		}
		card, err := matchingEdition(releases[i], row, acoustic, nil)
		if err != nil {
			return uuid.Nil, nil, err
		}
		if card.ID != row.ProviderKey {
			return uuid.Nil, nil, catalog.ErrIncomplete
		}
		result, err := matching.PreviewTrial(ctx, sources, card, album.Threshold, 1_000_000, nil)
		if err != nil {
			return uuid.Nil, nil, err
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
		return uuid.Nil, nil, ctx.Err()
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
		return row.ID, pairs, ctx.Err()
	}
	return uuid.Nil, nil, catalog.ErrIncomplete
}
