package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var (
	ErrReleaseCoverGalleryNotFound = errors.New("release cover gallery release not found")
	ErrReleaseCoverGalleryConflict = errors.New("release cover gallery binding changed or is ineligible")
	ErrReleaseCoverGalleryInvalid  = errors.New("invalid release cover gallery request")
)

const releaseCoverGalleryMaxTargets = 500

type ReleaseCoverGalleryStatus struct {
	Status      string                    `json:"status" enum:"unlisted,empty,pending,partial,complete"`
	ReleaseMBID string                    `json:"release_mbid,omitempty" format:"uuid"`
	Items       []ReleaseCoverGalleryItem `json:"items"`
}

type ReleaseCoverGalleryItem struct {
	ImageID        string                               `json:"image_id"`
	Status         string                               `json:"status" enum:"available,pending,exhausted"`
	SavedBytes     int64                                `json:"saved_bytes" minimum:"0"`
	TotalBytes     *int64                               `json:"total_bytes,omitempty" minimum:"1"`
	Reason         string                               `json:"reason,omitempty" enum:"request_limit,no_progress_limit,claim_expired"`
	ExhaustedEpoch string                               `json:"exhausted_epoch,omitempty" pattern:"^[1-9][0-9]{0,18}$"`
	RequestCount   int                                  `json:"request_count" minimum:"0" maximum:"30"`
	MaxRequests    int                                  `json:"max_requests" minimum:"30" maximum:"30"`
	LastFailure    *persistence.CoverArtOriginalFailure `json:"last_failure,omitempty"`
}

type ReleaseCoverGalleryTarget struct {
	ImageID        string `json:"image_id" pattern:"^[1-9][0-9]{0,19}$"`
	ExhaustedEpoch string `json:"exhausted_epoch" pattern:"^[1-9][0-9]{0,18}$"`
}

type releaseCoverGalleryRepository interface {
	ReadReleaseArtworkGallery(context.Context, uuid.UUID) (persistence.ReleaseArtworkGallery, error)
	RetryReleaseArtworkGallery(context.Context, persistence.RiverInserter, uuid.UUID, string, []persistence.ReleaseArtworkRetryTarget) ([]persistence.ReleaseArtworkRetryTarget, error)
}

// ReleaseCoverGallery exposes cached progress and durable admission only. It
// has no provider client and cannot list or download images on a request.
type ReleaseCoverGallery struct {
	repository releaseCoverGalleryRepository
	river      persistence.RiverInserter
}

func NewReleaseCoverGallery(repository releaseCoverGalleryRepository, river persistence.RiverInserter) *ReleaseCoverGallery {
	return &ReleaseCoverGallery{repository: repository, river: river}
}

func (s *ReleaseCoverGallery) Read(ctx context.Context, releaseID uuid.UUID) (ReleaseCoverGalleryStatus, error) {
	if releaseID == uuid.Nil {
		return ReleaseCoverGalleryStatus{}, ErrReleaseCoverGalleryInvalid
	}
	snapshot, err := s.repository.ReadReleaseArtworkGallery(ctx, releaseID)
	if errors.Is(err, persistence.ErrLibraryReleaseNotFound) {
		return ReleaseCoverGalleryStatus{}, ErrReleaseCoverGalleryNotFound
	}
	if err != nil {
		return ReleaseCoverGalleryStatus{}, fmt.Errorf("read release cover gallery: %w", err)
	}
	return releaseCoverGalleryStatus(snapshot), nil
}

func releaseCoverGalleryStatus(snapshot persistence.ReleaseArtworkGallery) ReleaseCoverGalleryStatus {
	result := ReleaseCoverGalleryStatus{
		Status: snapshot.State, ReleaseMBID: snapshot.ReleaseMBID,
		Items: make([]ReleaseCoverGalleryItem, 0, len(snapshot.Images)),
	}
	for _, row := range snapshot.Images {
		item := ReleaseCoverGalleryItem{
			ImageID: row.ImageID, Status: row.State, SavedBytes: row.SavedBytes, TotalBytes: row.TotalBytes,
			RequestCount: row.RequestCount, MaxRequests: persistence.CoverArtOriginalMaxRequests,
		}
		if row.State != "available" && row.LastFailure != nil {
			item.LastFailure = row.LastFailure.Safe()
		}
		if row.State == "exhausted" && snapshot.CanRetry && row.ExhaustedEpoch != nil {
			// A saturated bigint cannot be incremented to begin a new epoch.
			if epoch := *row.ExhaustedEpoch; epoch > 0 && epoch < math.MaxInt64 {
				item.ExhaustedEpoch = strconv.FormatInt(epoch, 10)
			}
		}
		if row.State == "exhausted" && row.Reason != nil {
			switch *row.Reason {
			case "request_limit", "no_progress_limit", "claim_expired":
				item.Reason = *row.Reason
			}
		}
		if row.State == "pending" && row.Reason != nil && *row.Reason == "claim_expired" {
			item.Reason = *row.Reason
		}
		result.Items = append(result.Items, item)
	}
	return result
}

func (s *ReleaseCoverGallery) Retry(ctx context.Context, releaseID uuid.UUID, expectedMBID string, targets []ReleaseCoverGalleryTarget) (int, error) {
	mbid, ok := CanonicalMusicBrainzReleaseMBID(expectedMBID)
	validTargetCount := len(targets) > 0 && len(targets) <= releaseCoverGalleryMaxTargets
	if releaseID == uuid.Nil || !ok || !validTargetCount {
		return 0, ErrReleaseCoverGalleryInvalid
	}
	admissions := make([]persistence.ReleaseArtworkRetryTarget, 0, len(targets))
	seen := make(map[persistence.ReleaseArtworkRetryTarget]struct{}, len(targets))
	for _, target := range targets {
		id, err := strconv.ParseUint(target.ImageID, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != target.ImageID {
			return 0, ErrReleaseCoverGalleryInvalid
		}
		epoch, err := strconv.ParseInt(target.ExhaustedEpoch, 10, 64)
		if err != nil || epoch <= 0 || strconv.FormatInt(epoch, 10) != target.ExhaustedEpoch {
			return 0, ErrReleaseCoverGalleryInvalid
		}
		admission := persistence.ReleaseArtworkRetryTarget{ImageID: target.ImageID, Epoch: epoch}
		if _, duplicate := seen[admission]; duplicate {
			continue
		}
		seen[admission] = struct{}{}
		admissions = append(admissions, admission)
	}
	accepted, err := s.repository.RetryReleaseArtworkGallery(ctx, s.river, releaseID, mbid, admissions)
	switch {
	case errors.Is(err, persistence.ErrLibraryReleaseNotFound):
		return 0, ErrReleaseCoverGalleryNotFound
	case errors.Is(err, persistence.ErrReleaseArtworkGalleryConflict):
		return 0, ErrReleaseCoverGalleryConflict
	case errors.Is(err, persistence.ErrReleaseArtworkRetryInvalid):
		return 0, ErrReleaseCoverGalleryInvalid
	case err != nil:
		return 0, fmt.Errorf("retry release cover gallery: %w", err)
	default:
		return len(accepted), nil
	}
}
