package persistence

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type LocalArtist struct {
	bun.BaseModel   `bun:"table:local_artist"`
	ID              uuid.UUID       `bun:"id,pk,type:uuid"`
	Name            string          `bun:"name"`
	Metadata        json.RawMessage `bun:"metadata,type:jsonb"`
	MetadataVersion int             `bun:"metadata_version"`
	CatalogVisible  bool            `bun:"catalog_visible"`
	CreatedAt       time.Time       `bun:"created_at"`
	UpdatedAt       time.Time       `bun:"updated_at"`
}

type LocalRelease struct {
	bun.BaseModel   `bun:"table:local_release"`
	ID              uuid.UUID       `bun:"id,pk,type:uuid"`
	Title           string          `bun:"title"`
	Metadata        json.RawMessage `bun:"metadata,type:jsonb"`
	MetadataVersion int             `bun:"metadata_version"`
	CreatedAt       time.Time       `bun:"created_at"`
	UpdatedAt       time.Time       `bun:"updated_at"`
}

type LocalReleaseMedium struct {
	bun.BaseModel `bun:"table:release_medium"`
	ID            uuid.UUID `bun:"id,pk,type:uuid"`
	ReleaseID     uuid.UUID `bun:"release_id,type:uuid"`
	Medium        int       `bun:"medium"`
	Title         string    `bun:"title"`
	Format        string    `bun:"format"`
}

type LocalRecording struct {
	bun.BaseModel   `bun:"table:local_recording"`
	ID              uuid.UUID       `bun:"id,pk,type:uuid"`
	Title           string          `bun:"title"`
	Metadata        json.RawMessage `bun:"metadata,type:jsonb"`
	MetadataVersion int             `bun:"metadata_version"`
	CreatedAt       time.Time       `bun:"created_at"`
	UpdatedAt       time.Time       `bun:"updated_at"`
}

type LocalTrack struct {
	bun.BaseModel   `bun:"table:local_track"`
	ID              uuid.UUID       `bun:"id,pk,type:uuid"`
	Title           string          `bun:"title"`
	Metadata        json.RawMessage `bun:"metadata,type:jsonb"`
	MetadataVersion int             `bun:"metadata_version"`
	CreatedAt       time.Time       `bun:"created_at"`
	UpdatedAt       time.Time       `bun:"updated_at"`
}

type TrackSource struct {
	bun.BaseModel          `bun:"table:track_source"`
	ID                     uuid.UUID             `bun:"id,pk,type:uuid"`
	TrackID                uuid.UUID             `bun:"track_id,type:uuid"`
	MediaVariantID         domain.MediaVariantID `bun:"media_variant_id,type:bytea"`
	SourceMetadataResultID *uuid.UUID            `bun:"source_metadata_result_id,type:uuid,nullzero"`
	Selected               bool                  `bun:"selected"`
	Compatible             bool                  `bun:"compatible"`
	DecisionMethod         string                `bun:"decision_method"`
	DecisionOrigin         *string               `bun:"decision_origin,nullzero"`
	Metadata               json.RawMessage       `bun:"metadata,type:jsonb"`
	CreatedAt              time.Time             `bun:"created_at"`
	UpdatedAt              time.Time             `bun:"updated_at"`
}
