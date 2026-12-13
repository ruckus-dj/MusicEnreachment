package jobs

import (
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// PipelineDispatchQueue carries exact admission wakes, never the work they
// admit, so an admission cannot hold a slot in the stage it feeds.
const PipelineDispatchQueue = "pipeline-dispatch"

// configuredQueues is the single source of truth for River queues registered by
// this process and for the Operations dashboard pool catalog.
func configuredQueues() map[string]river.QueueConfig {
	return map[string]river.QueueConfig{
		MatchingLocalRecheckQueue:             {MaxWorkers: 4},
		persistence.MatchingLocalQueue:        {MaxWorkers: 4},
		persistence.MaintenanceQueue:          {MaxWorkers: 4},
		PipelineDispatchQueue:                 {MaxWorkers: 4},
		service.SourceScanQueue:               {MaxWorkers: 4},
		publication.Queue:                     {MaxWorkers: 1},
		publication.PreparationQueue:          {MaxWorkers: 4},
		publication.AssetsQueue:               {MaxWorkers: 1},
		persistence.PublicationAutoAlbumQueue: {MaxWorkers: 4},
		service.LibraryArtistPhotoQueue:       {MaxWorkers: 1},
		service.LibraryReleaseCoversQueue:     {MaxWorkers: 1},
		persistence.LibraryFirstCoversQueue:   {MaxWorkers: 1},
		persistence.MusicBrainzFetchQueue:     {MaxWorkers: 1},
		service.AcoustIDFetchQueue:            {MaxWorkers: 1},
		service.ToolsOperationQueue:           {MaxWorkers: 1},
		service.SourceAnalysisQueue:           {MaxWorkers: 4},
	}
}
