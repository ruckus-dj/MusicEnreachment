package domain

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

type CatalogKey struct {
	ProviderID uuid.UUID
	Key        string
}

// ID identifies a catalog row. LocalID is the library binding, or uuid.Nil.
type CatalogEntity interface {
	ID() uuid.UUID
	Key() CatalogKey
	LocalID() uuid.UUID
}

type Artist interface {
	CatalogEntity
	ProviderCode() string
	Name() string
}

type ArtistCredit struct {
	Artist     Artist
	Name       string
	JoinPhrase string
	// EmbeddedName preserves the name in the source credit independently
	// of the current canonical artist name.
	EmbeddedName string
}

func (c ArtistCredit) DisplayName() string {
	if c.Name != "" {
		return c.Name
	}
	if c.EmbeddedName != "" || c.Artist == nil {
		return c.EmbeddedName
	}
	return c.Artist.Name()
}

type Recording interface {
	CatalogEntity
	Title() string
	Metadata() RecordingMetadata
	ArtistCredits() ([]ArtistCredit, error)
}

type Load uint8

const (
	Raise Load = iota
	SelectIn
	Joined
)

var ErrNotLoaded = errors.New("relationship not loaded")

type RecordingRepository interface {
	ReadRecording(ctx context.Context, id uuid.UUID, artists Load) (Recording, error)
}

type RecordingMetadata struct {
	DurationMS *int64          `json:"duration_ms"`
	Tags       []string        `json:"tags"`
	Genres     json.RawMessage `json:"genres"`
}
