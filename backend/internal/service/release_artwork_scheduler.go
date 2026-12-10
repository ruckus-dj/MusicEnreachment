package service

import (
	"context"
	"errors"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const LibraryReleaseCoversQueue = persistence.LibraryReleaseCoversQueue

// LibraryEditionArtworkArgs names the exact provider edition. Artist, local
// release and publication identities are deliberately not part of the job key.
type LibraryEditionArtworkArgs = persistence.LibraryEditionArtworkArgs

type releaseArtworkJobRepository interface {
	EnqueueReleaseArtwork(context.Context, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) error
}

// ReleaseArtworkScheduler admits provider artwork work from both discovery
// and active workflows without performing any network I/O.
type ReleaseArtworkScheduler struct {
	repository releaseArtworkJobRepository
	river      persistence.RiverInserter
}

func NewReleaseArtworkScheduler(repository releaseArtworkJobRepository, client persistence.RiverInserter) *ReleaseArtworkScheduler {
	return &ReleaseArtworkScheduler{repository: repository, river: client}
}

// EnqueueEdition admits work discovered by the library sweep.
func (scheduler *ReleaseArtworkScheduler) EnqueueEdition(ctx context.Context, releaseMBID string) error {
	return scheduler.enqueue(ctx, releaseMBID, 4, false)
}

// RequestEdition shares the same job with the sweep but moves it ahead of the
// low-priority backlog when an active workflow needs the result.
func (scheduler *ReleaseArtworkScheduler) RequestEdition(ctx context.Context, releaseMBID string) error {
	return scheduler.enqueue(ctx, releaseMBID, 1, false)
}

func (scheduler *ReleaseArtworkScheduler) RequestEditionFront(ctx context.Context, releaseMBID string) error {
	return scheduler.enqueue(ctx, releaseMBID, 1, true)
}

func (scheduler *ReleaseArtworkScheduler) enqueue(ctx context.Context, releaseMBID string, priority int, frontOnly bool) error {
	if scheduler == nil || scheduler.repository == nil || scheduler.river == nil {
		return errors.New("release artwork scheduler is unavailable")
	}
	mbid, ok := CanonicalMusicBrainzReleaseMBID(releaseMBID)
	if !ok {
		return errors.New("library artwork release MBID is invalid")
	}
	return scheduler.repository.EnqueueReleaseArtwork(ctx, scheduler.river, LibraryEditionArtworkArgs{ReleaseMBID: mbid, FrontOnly: frontOnly}, persistence.ReleaseArtworkInsertOpts(priority))
}
