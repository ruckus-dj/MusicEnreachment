package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var (
	ErrMatchingManualRecordingUnavailable = persistence.ErrMatchingManualRecordingUnavailable
	ErrMatchingManualRecordingRefused     = errors.New("selected edition recording recovery was refused")
)

type MatchingManualRecordingReadiness = persistence.MatchingManualRecordingReadiness

type matchingManualRecordingRepository interface {
	MatchingManualRecordingData(context.Context, uuid.UUID, string, uuid.UUID, bool) (persistence.MatchingManualRecordingReadiness, error)
}

func (s *MatchingManualService) SelectedEditionRecordingData(ctx context.Context, groupID uuid.UUID, revision string, releaseID uuid.UUID, prepare bool) (MatchingManualRecordingReadiness, error) {
	var empty MatchingManualRecordingReadiness
	if groupID == uuid.Nil || strings.TrimSpace(revision) == "" || releaseID == uuid.Nil {
		return empty, ErrMatchingManualInvalid
	}
	if s == nil {
		return empty, ErrMatchingManualRecordingUnavailable
	}
	repository, ok := s.repository.(matchingManualRecordingRepository)
	if !ok {
		return empty, ErrMatchingManualRecordingUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := repository.MatchingManualRecordingData(ctx, groupID, revision, releaseID, prepare)
	switch {
	case errors.Is(err, persistence.ErrMatchingManualRecordingLayout),
		errors.Is(err, persistence.ErrMatchingManualRecordingLimit),
		errors.Is(err, persistence.ErrMatchingManualRecordingOverdue):
		return empty, fmt.Errorf("%w: %w", ErrMatchingManualRecordingRefused, err)
	case err != nil:
		return empty, matchingManualError(err)
	default:
		return result, nil
	}
}
