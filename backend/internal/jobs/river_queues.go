package jobs

import (
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// PipelineDispatchQueue carries only the periodic dispatchers that turn durable
// pending records into work. It never carries the dispatched work itself, so a
// slow dispatcher cannot starve the pools it feeds.
const PipelineDispatchQueue = "pipeline-dispatch"

// MatchingReviewQueue carries the artist matching review refresh detector. It
// stays off the local matching pool because a refresh tick can issue provider
// requests and must not throttle local matching evaluation.
const MatchingReviewQueue = "matching-review"

// configuredQueues is the single source of truth for River queues registered by
// this process and for the Operations dashboard pool catalog.
func configuredQueues() map[string]river.QueueConfig {
	return map[string]river.QueueConfig{
		GenreCatalogQueue:                       {MaxWorkers: 1},
		MatchingLocalRecheckQueue:               {MaxWorkers: 1},
		MatchingReviewQueue:                     {MaxWorkers: 1},
		persistence.MatchingLocalQueue:          {MaxWorkers: 1},
		persistence.MaintenanceQueue:            {MaxWorkers: 1},
		PipelineDispatchQueue:                   {MaxWorkers: 1},
		service.SourceScanQueue:                 {MaxWorkers: 1},
		publication.Queue:                       {MaxWorkers: 1},
		publication.PreparationQueue:            {MaxWorkers: 1},
		publication.AssetsQueue:                 {MaxWorkers: 1},
		persistence.PublicationAutoAlbumQueue:   {MaxWorkers: 1},
		service.LibraryArtworkQueue:             {MaxWorkers: 1},
		service.LibraryArtistPhotoQueue:         {MaxWorkers: 2},
		service.LibraryReleaseCoversQueue:       {MaxWorkers: 1},
		service.ProviderFetchQueue:              {MaxWorkers: 1},
		service.MusicBrainzSelfHostedFetchQueue: {MaxWorkers: 1},
		service.AcoustIDFetchQueue:              {MaxWorkers: 1},
		service.ToolsOperationQueue:             {MaxWorkers: 1},
		service.SourceAnalysisQueue:             {MaxWorkers: 1},
	}
}
