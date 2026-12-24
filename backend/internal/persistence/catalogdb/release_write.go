package catalogdb

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type ReleaseCreditWrite struct {
	ArtistID   uuid.UUID `json:"artist_id"`
	Name       string    `json:"credit_name"`
	JoinPhrase string    `json:"join_phrase"`
}

type ReleaseTrackWrite struct {
	ID                 uuid.UUID `json:"id"`
	RecordingID        uuid.UUID `json:"recording_id"`
	TitleOverride      *string   `json:"title_override"`
	DurationOverrideMS *int64    `json:"duration_override_ms"`
}

// TrackWriter executes a track mutation with catalog revision accounting.
type TrackWriter func(context.Context, bun.Tx, string, ...any) ([]uuid.UUID, error)
