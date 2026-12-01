package service

import (
	"context"
	"errors"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const LibraryReleaseCoversQueue = "library-release-covers"

// LibraryEditionArtworkArgs names the exact provider edition. Artist, local
// release and publication identities are deliberately not part of the job key.
type LibraryEditionArtworkArgs struct {
	ReleaseMBID string `json:"release_mbid"`
}

func (LibraryEditionArtworkArgs) Kind() string { return "library_edition_artwork_v2" }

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
	return scheduler.enqueue(ctx, releaseMBID, 4)
}

// RequestEdition shares the same job with the sweep but moves it ahead of the
// low-priority backlog when an active workflow needs the result.
func (scheduler *ReleaseArtworkScheduler) RequestEdition(ctx context.Context, releaseMBID string) error {
	return scheduler.enqueue(ctx, releaseMBID, 1)
}

func (scheduler *ReleaseArtworkScheduler) enqueue(ctx context.Context, releaseMBID string, priority int) error {
	if scheduler == nil || scheduler.repository == nil || scheduler.river == nil {
		return errors.New("release artwork scheduler is unavailable")
	}
	mbid, ok := CanonicalMusicBrainzReleaseMBID(releaseMBID)
	if !ok {
		return errors.New("library artwork release MBID is invalid")
	}
	return scheduler.repository.EnqueueReleaseArtwork(ctx, scheduler.river, LibraryEditionArtworkArgs{ReleaseMBID: mbid}, &river.InsertOpts{
		Queue: LibraryReleaseCoversQueue, MaxAttempts: 5, Priority: priority,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRetryable,
				rivertype.JobStateRunning,
				rivertype.JobStateScheduled,
			},
		},
	})
}
