package catalogdb

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type EditableCatalog interface {
	RecordingReader
	ReadRelease(context.Context, uuid.UUID, domain.ReleaseProfile) (EditableRelease, error)
	LoadReleaseSummaries(context.Context, []uuid.UUID, domain.ReleaseProfile) (map[uuid.UUID]ReleaseSummary, error)
	ReplaceReleaseCredits(context.Context, bun.Tx, uuid.UUID, []ReleaseCreditWrite) error
	ReplaceReleaseTracks(context.Context, bun.Tx, uuid.UUID, []ReleaseTrackWrite, TrackWriter) error
}

// EditableRelease carries the extra fields needed by the catalog editor.
type EditableRelease interface {
	domain.Release
	Metadata() json.RawMessage
	RecordingProviderCode(providerID uuid.UUID) string
}

type ReleaseSummary struct {
	ArtistCredit *string
	TrackCount   int
}
