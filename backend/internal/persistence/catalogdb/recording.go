package catalogdb

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

var LocalProviderID = uuid.MustParse("00000000-0000-4000-8000-000000000001")

// RecordingRow lets a mixed catalog page reuse the rows already selected
// for ordering and pagination, including the configured source projection.
type RecordingRow struct {
	RowID     uuid.UUID
	Binding   uuid.UUID
	Catalog   domain.CatalogKey
	TitleText string
	Data      json.RawMessage
	Credits   json.RawMessage
	Evidence  json.RawMessage
}

type RecordingReader interface {
	domain.RecordingRepository
	Code() string
	LoadRecordings(context.Context, []RecordingRow, domain.Load) ([]domain.Recording, error)
}

type Credit struct {
	ArtistID     uuid.UUID `json:"artist_id"`
	ProviderID   uuid.UUID `json:"provider_id"`
	ProviderCode string    `json:"provider_code"`
	ArtistName   string    `json:"artist_name"`
	Name         string    `json:"credit_name"`
	JoinPhrase   string    `json:"join_phrase"`
}

func (r RecordingRow) ID() uuid.UUID          { return r.RowID }
func (r RecordingRow) LocalID() uuid.UUID     { return r.Binding }
func (r RecordingRow) Key() domain.CatalogKey { return r.Catalog }
func (r RecordingRow) Title() string          { return r.TitleText }

type ArtistRow struct {
	RowID      uuid.UUID
	Binding    uuid.UUID
	Catalog    domain.CatalogKey
	Code       string
	ArtistName string
}

func (a ArtistRow) ID() uuid.UUID          { return a.RowID }
func (a ArtistRow) LocalID() uuid.UUID     { return a.Binding }
func (a ArtistRow) Key() domain.CatalogKey { return a.Catalog }
func (a ArtistRow) Name() string           { return a.ArtistName }
func (a ArtistRow) ProviderCode() string   { return a.Code }

// FieldEvidence ranks one accepted projection field. Persistence assigns
// FetchOrder from the refresh ticket.
type FieldEvidence struct {
	Authority  int                      `json:"authority"`
	FetchOrder int64                    `json:"fetch_order"`
	Browse     *RecordingBrowseEvidence `json:"browse,omitempty"`
}

type RecordingBrowseEvidence struct {
	ReleaseID string `json:"release_id"`
	Offset    int    `json:"offset"`
	Index     int    `json:"index"`
	Count     int    `json:"count"`
}
