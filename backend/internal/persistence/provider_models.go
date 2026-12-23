package persistence

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type Provider struct {
	bun.BaseModel `bun:"table:provider"`
	ID            uuid.UUID `bun:"id,pk,type:uuid"`
	Code          string    `bun:"code"`
	CreatedAt     time.Time `bun:"created_at,nullzero"`
}

// ConfigurationIdentity is an opaque caller-supplied fence. Endpoint and
// namespace identify the source; configuration changes advance this identity.
type ProviderSource struct {
	bun.BaseModel         `bun:"table:provider_source"`
	ID                    uuid.UUID `bun:"id,pk,type:uuid"`
	ProviderID            uuid.UUID `bun:"provider_id,type:uuid"`
	Namespace             string    `bun:"namespace"`
	Endpoint              string    `bun:"endpoint"`
	ConfigurationIdentity string    `bun:"configuration_identity"`
	CreatedAt             time.Time `bun:"created_at,nullzero"`
	UpdatedAt             time.Time `bun:"updated_at,nullzero"`
}

type ProviderArtist struct {
	ID          uuid.UUID       `json:"id"`
	ProviderKey string          `json:"provider_key"`
	Name        string          `json:"name"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	RawSource   json.RawMessage `json:"raw_source,omitempty"`
}

type ProviderRelease struct {
	ID          uuid.UUID       `json:"id"`
	ProviderKey string          `json:"provider_key"`
	Title       string          `json:"title"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	RawSource   json.RawMessage `json:"raw_source,omitempty"`
}

// ProviderRecording is the provider-scoped recording identity registry. Title,
// Metadata, and RawSource are populated only by a direct recording lookup;
// search hits and release-embedded recordings contribute identity only.
type ProviderRecording struct {
	ID          uuid.UUID       `json:"id"`
	ProviderKey string          `json:"provider_key"`
	Title       string          `json:"title"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	RawSource   json.RawMessage `json:"raw_source,omitempty"`
}

type ProviderReleaseArtistCredit struct {
	ReleaseID      uuid.UUID `json:"release_id"`
	Position       int       `json:"position"`
	ArtistID       uuid.UUID `json:"artist_id"`
	Name           string    `json:"name,omitempty"`
	NameJoinPhrase string    `json:"name_join_phrase"`
}

type ProviderReleaseTrack struct {
	ID                   uuid.UUID `json:"id"`
	ReleaseID            uuid.UUID `json:"release_id"`
	RecordingID          uuid.UUID `json:"recording_id"`
	Medium               int       `json:"medium"`
	Position             int       `json:"position"`
	DisplayedNumber      string    `json:"displayed_number"`
	RecordingProviderKey string    `json:"recording_provider_key,omitempty"`
	LengthMS             *int64    `json:"length,omitempty"`
}

// ProviderNormalizedTrack preserves source track-level fields that are not part
// of the provider track identity/position tables.
type ProviderNormalizedTrack struct {
	// MusicBrainzPosition is the number on the medium (zero for a pregap).
	// Position is the internal zero-based slot, including any pregap.
	MusicBrainzPosition  *int             `json:"musicbrainz_position,omitempty"`
	ID                   uuid.UUID        `json:"id"`
	RecordingID          uuid.UUID        `json:"recording_id"`
	Medium               int              `json:"medium"`
	Position             int              `json:"position"`
	DisplayedNumber      string           `json:"displayed_number"`
	RecordingProviderKey string           `json:"recording_provider_key"`
	LengthMS             *int64           `json:"length,omitempty"`
	Title                string           `json:"title,omitempty"`
	ArtistCredit         *json.RawMessage `json:"artist-credit,omitempty"`
	// TrackRecording is the raw recording object embedded at this release
	// position. It is intentionally position-scoped rather than normalized into
	// the provider-wide recording identity.
	TrackRecording json.RawMessage `json:"recording,omitempty"`
}

// ProviderGraph is one provider-scoped response graph. Complete is trusted only
// as a caller-provided fact; partial responses never mark unseen rows absent.
type ProviderGraph struct {
	Complete   bool                          `json:"complete"`
	Artists    []ProviderArtist              `json:"artists,omitempty"`
	Releases   []ProviderRelease             `json:"releases,omitempty"`
	Recordings []ProviderRecording           `json:"recordings,omitempty"`
	Credits    []ProviderReleaseArtistCredit `json:"credits,omitempty"`
	Tracks     []ProviderReleaseTrack        `json:"tracks,omitempty"`
	Entities   []ProviderSourceEntity        `json:"entities,omitempty"`
}

// ProviderSourceEntity is a source-specific current projection. Fields are a
// sparse object so omitted provider fields remain distinguishable from explicit
// empty values. Authority orders lookup, search, and nested summary evidence.
type ProviderSourceEntity struct {
	Kind          string                           `json:"kind"`
	ProviderKey   string                           `json:"provider_key"`
	Name          string                           `json:"name,omitempty"`
	Fields        json.RawMessage                  `json:"fields"`
	RawSource     json.RawMessage                  `json:"raw_source"`
	Authority     int                              `json:"authority"`
	FieldEvidence map[string]ProviderFieldEvidence `json:"field_evidence,omitempty"`
	Complete      bool                             `json:"complete"`
}

// ProviderFieldEvidence is the winning source rank for one sparse projection field.
// FetchOrder is assigned by persistence from the refresh ticket, never trusted from callers.
type ProviderFieldEvidence = catalogdb.FieldEvidence

// DirectRecordingLookupEvidence marks a recording projection accepted from its
// dedicated MusicBrainz lookup rather than a legacy merged observation.
const DirectRecordingLookupEvidence = "__direct_recording_lookup"

type ProviderCachedResponse struct {
	ProviderSourceID uuid.UUID       `bun:"provider_source_id,type:uuid"`
	ProviderID       uuid.UUID       `bun:"provider_id,type:uuid"`
	CacheKey         string          `bun:"cache_key"`
	Payload          json.RawMessage `bun:"payload,type:jsonb,nullzero"`
	FetchedAt        *time.Time      `bun:"fetched_at,nullzero"`
	Revision         *string         `bun:"revision,nullzero"`
	Generation       int64           `bun:"generation"`
	FetchOrder       int64           `bun:"fetch_order"`
}

// AcoustIDCachedResponseSnapshot contains only accepted responses from the
// fixed official AcoustID source. Reservation generation/order are omitted:
// refreshing a key must not invalidate its last accepted payload.
type AcoustIDCachedResponseSnapshot struct {
	Source    ProviderSource
	Responses map[string]*ProviderCachedResponse
}

type ProviderRefreshTicket struct {
	ProviderSourceID      uuid.UUID
	ProviderID            uuid.UUID
	CacheKey              string
	Generation            int64
	ConfigurationIdentity string
	FetchOrder            int64
}

type ProviderSuccessfulResponse struct {
	Ticket                      ProviderRefreshTicket
	FetchedAt                   time.Time
	Revision                    string
	Payload                     json.RawMessage
	Graph                       ProviderGraph
	Delivery                    *ProviderDeliveryFence
	ReleaseURLRelationsIncluded bool
}

// ProviderDeliveryFence binds a cache write to the durable worker delivery that
// fetched it. Nil is reserved for existing non-operation maintenance callers.
type ProviderDeliveryFence struct {
	OperationID    uuid.UUID
	Attempt        int
	RiverJobID     int64
	ExecutionEpoch int64
}
