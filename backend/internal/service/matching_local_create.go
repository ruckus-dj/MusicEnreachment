package service

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type MatchingLocalCreateRepository interface {
	CreateMatchingLocalRelease(context.Context, uuid.UUID, persistence.MatchingLocalCreateIntent, uuid.UUID) (persistence.MatchingLocalPreview, error)
}

type MatchingLocalCreateService struct {
	Repository MatchingLocalCreateRepository
}

type MatchingLocalCreateTrack struct {
	FileMemberID *domain.MediaVariantID `json:"file_member_id" pattern:"^[0-9a-f]{64}$"`
	Title        string                 `json:"title"`
	Artists      []string               `json:"artists" nullable:"false"`
	DurationMS   *int64                 `json:"duration_ms,omitempty" minimum:"0"`
}

type MatchingLocalCreateIntent struct {
	RequestID                 uuid.UUID
	ExpectedGroupRevision     string
	ExpectedAuthorityRevision int64
	Artist                    string
	Release                   LocalProviderItem
	Tracks                    []MatchingLocalCreateTrack
}

func (s MatchingLocalCreateService) Create(ctx context.Context, groupID uuid.UUID, input MatchingLocalCreateIntent) (MatchingLocalPreview, error) {
	release := input.Release
	if groupID == uuid.Nil || input.RequestID == uuid.Nil || strings.TrimSpace(input.ExpectedGroupRevision) == "" ||
		input.ExpectedAuthorityRevision < 0 || strings.TrimSpace(release.Title) == "" || strings.TrimSpace(input.Artist) == "" || len(input.Tracks) == 0 {
		return MatchingLocalPreview{}, ErrMatchingLocalInvalid
	}
	draft := persistence.MatchingLocalCreateIntent{
		ExpectedGroupRevision: input.ExpectedGroupRevision, ExpectedAuthorityRevision: input.ExpectedAuthorityRevision,
		Title: release.Title, ReleaseGroupTitle: release.ReleaseGroupTitle, Artist: input.Artist,
		PrimaryType: release.PrimaryType, SecondaryTypes: release.SecondaryTypes,
		Language: release.Language, Script: release.Script, Genres: release.Genres,
		Tracks: make([]persistence.MatchingLocalCreateTrack, len(input.Tracks)),
	}
	if release.Edition != nil {
		draft.Edition = persistence.LocalProviderEdition(*release.Edition)
	}
	seen := make(map[domain.MediaVariantID]bool, len(input.Tracks))
	for i, track := range input.Tracks {
		if track.FileMemberID == nil || seen[*track.FileMemberID] || strings.TrimSpace(track.Title) == "" ||
			track.DurationMS != nil && *track.DurationMS < 0 {
			return MatchingLocalPreview{}, ErrMatchingLocalInvalid
		}
		seen[*track.FileMemberID] = true
		draft.Tracks[i] = persistence.MatchingLocalCreateTrack{
			FileMemberID: *track.FileMemberID, Title: track.Title, Artists: track.Artists, DurationMS: track.DurationMS,
		}
	}
	result, err := s.Repository.CreateMatchingLocalRelease(ctx, groupID, draft, input.RequestID)
	switch {
	case errors.Is(err, persistence.ErrMatchingLocalCreateInvalid):
		return MatchingLocalPreview{}, ErrMatchingLocalInvalid
	case errors.Is(err, persistence.ErrMatchingAlbumReview):
		return MatchingLocalPreview{}, ErrMatchingLocalConflict
	case err != nil:
		return MatchingLocalPreview{}, matchingLocalError(err)
	}
	return matchingLocalResult(result), nil
}
