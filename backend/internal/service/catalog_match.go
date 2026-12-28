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

func (service *LibraryReleaseRematch) validateCatalogMatchIntent(intent persistence.CatalogMatchIntent) error {
	if service == nil || service.library == nil {
		return ErrLibraryReleaseRematchUnavailable
	}
	if intent.ReleaseID == uuid.Nil || intent.EditionID == uuid.Nil ||
		(intent.Provider != "musicbrainz" && intent.Provider != "local") {
		return persistence.ErrCatalogMatchInvalid
	}
	return nil
}

func (service *LibraryReleaseRematch) CatalogMatchCandidate(ctx context.Context, intent persistence.CatalogMatchIntent) (persistence.CatalogMatchPreview, error) {
	if err := service.validateCatalogMatchIntent(intent); err != nil {
		return persistence.CatalogMatchPreview{}, err
	}
	return service.library.ReadCatalogMatchCandidate(ctx, intent, scoreCatalogMatch)
}

func (service *LibraryReleaseRematch) PreviewCatalogMatch(ctx context.Context, intent persistence.CatalogMatchIntent) (persistence.CatalogMatchPreview, error) {
	if err := service.validateCatalogMatchIntent(intent); err != nil {
		return persistence.CatalogMatchPreview{}, err
	}
	return service.library.PreviewCatalogMatch(ctx, intent, scoreCatalogMatch)
}

func (service *LibraryReleaseRematch) ConfirmCatalogMatch(ctx context.Context, command persistence.CatalogMatchConfirmation) (persistence.CatalogMatchReceipt, error) {
	if err := service.validateCatalogMatchIntent(command.CatalogMatchIntent); err != nil {
		return persistence.CatalogMatchReceipt{}, err
	}
	return service.library.ConfirmCatalogMatch(ctx, command, scoreCatalogMatch)
}

func (service *LibraryReleaseRematch) ReadCatalogMatchReceipt(ctx context.Context, releaseID, requestID uuid.UUID) (persistence.CatalogMatchReceipt, error) {
	if service == nil || service.library == nil {
		return persistence.CatalogMatchReceipt{}, ErrLibraryReleaseRematchUnavailable
	}
	if releaseID == uuid.Nil || requestID == uuid.Nil {
		return persistence.CatalogMatchReceipt{}, persistence.ErrCatalogMatchInvalid
	}
	return service.library.ReadCatalogMatchReceipt(ctx, releaseID, requestID)
}

func scoreCatalogMatch(ctx context.Context, provider string, album persistence.PublishedAlbum) ([]persistence.CatalogMatchScore, error) {
	reader := catalogdb.SnapshotReader{ProviderCode: provider}
	releases, err := reader.LoadReleases(album.Snapshot.Source.ProviderID, album.Snapshot.Releases, domain.ReleaseMatching())
	if err != nil {
		return nil, err
	}
	if len(releases) != 1 || !validMatchingConfidence(album.Threshold) {
		return nil, catalog.ErrIncomplete
	}
	row := album.Snapshot.Releases[0]
	card, err := matchingEdition(releases[0], row, acousticByRecording(album.Captures, nil))
	if err != nil {
		return nil, err
	}
	view, err := incomingFilesFromCaptures(album.Captures)
	if err != nil {
		return nil, err
	}
	sources, err := matchingSources(view.Files, album.Captures, true)
	if err != nil || len(sources) == 0 {
		return nil, err
	}
	positions := make(map[string][]uuid.UUID)
	for id, file := range album.Positions {
		positions[file.String()] = append(positions[file.String()], id)
	}
	tracks := make(map[[2]int]uuid.UUID)
	for _, track := range row.Tracks {
		tracks[[2]int{track.Medium, track.Position}] = track.ID
	}
	var scores []persistence.CatalogMatchScore
	observe := func(source matching.TrialSource, p matching.TrialPosition, score matching.ExperimentScore, _ []matching.MatchingFactor) {
		if score.Weight == 0 {
			return
		}
		for _, id := range positions[source.ID] {
			scores = append(scores, persistence.CatalogMatchScore{
				PositionID: id, ProviderTrackID: tracks[[2]int{p.Medium, p.Ordinal}], Score: score.Value,
			})
		}
	}
	result, err := matching.PreviewTrial(ctx, sources, card, album.Threshold, 1_000_000, observe)
	if err != nil {
		return nil, err
	}
	// A file can back several positions, and independent folders can win
	// the same target. Keep their scores but never choose an owner by order.
	selected := make(map[uuid.UUID]uuid.UUID)
	owners := make(map[uuid.UUID]int)
	for file, p := range result.Selected {
		target := tracks[[2]int{p.Medium, p.Ordinal}]
		for _, id := range positions[file] {
			selected[id] = target
			owners[target]++
		}
	}
	for i := range scores {
		pair := &scores[i]
		pair.Suggested = owners[pair.ProviderTrackID] == 1 && selected[pair.PositionID] == pair.ProviderTrackID
	}
	return scores, ctx.Err()
}
