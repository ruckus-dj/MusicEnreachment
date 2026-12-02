package publication

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

// LyricsPreparationOperationKind is the durable explicit lookup that resolves
// one pending source-republish lyrics plan. It is not a publication admission:
// the caller must refresh the preview and confirm again after the result is
// saved.
const LyricsPreparationOperationKind = "prepare_publication_lyrics_v1"

// LyricsPreparationArgs carries only the durable operation ID so the worker
// reloads the exact frozen lookup from persistence.
type LyricsPreparationArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (LyricsPreparationArgs) Kind() string { return LyricsPreparationOperationKind }

func (LyricsPreparationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: AssetsQueue}
}
