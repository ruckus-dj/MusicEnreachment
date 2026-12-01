package publication

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

// AssetsQueue prepares optional lyrics before the installation job is enqueued.
// Cover acquisition finishes before admission and has its own artwork workers.
const AssetsQueue = "publication-assets"

// AssetsArgs identifies the same operation that will later install the track.
type AssetsArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (AssetsArgs) Kind() string { return "prepare_publication_assets_v1" }

func (AssetsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: AssetsQueue}
}
