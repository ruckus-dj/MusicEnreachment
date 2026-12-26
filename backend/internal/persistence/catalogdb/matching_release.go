package catalogdb

import (
	"encoding/json"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// MatchingRelease and its children contain only persistence-owned values; no
// MusicBrainz SDK types cross the repository boundary.
type MatchingRelease struct {
	CatalogID     uuid.UUID `json:"-"`
	ID            uuid.UUID
	ProviderKey   string
	Name          string
	Fields        json.RawMessage
	FieldEvidence map[string]FieldEvidence
	RawSource     json.RawMessage
	Authority     int
	FetchOrder    int64
	Complete      bool
	Credits       []MatchingReleaseCredit
	Tracks        []MatchingReleaseTrack
}

// FullTitle also handles snapshots captured before Name included the edition.
func (r MatchingRelease) FullTitle() string {
	if _, ok := r.FieldEvidence["disambiguation"]; !ok {
		return r.Name
	}
	var fields struct {
		Title, Disambiguation string
	}
	if json.Unmarshal(r.Fields, &fields) != nil || fields.Title == "" {
		return r.Name
	}
	return domain.ReleaseTitle(fields.Title, fields.Disambiguation)
}

type MatchingReleaseCredit struct {
	Artist            *ArtistRow `json:"-"`
	Position          int
	ArtistProviderKey string
	Name              string
	NameJoinPhrase    string
	Authority         int
	FetchOrder        int64
}

// LocalTrackFacts retain the unmodified recording alongside the
// scoring projection. They never enter stored snapshots or evidence digests.
type LocalTrackFacts struct {
	MusicBrainz        bool
	Credits            []domain.ArtistCredit
	ID, ProviderID     uuid.UUID
	Title              string
	DurationMS         *int64
	TitleOverride      *string
	DurationOverrideMS *int64
}

type MatchingReleaseTrack struct {
	// ScoringCredits keeps credited and embedded names together, including
	// position-specific aliases and the original join phrases.
	ScoringCredits       []domain.ArtistCredit `json:"-"`
	Local                *LocalTrackFacts      `json:"-"`
	ID                   uuid.UUID
	Medium               int // Persisted zero-based medium ordinal.
	Position             int // Persisted zero-based track ordinal.
	DisplayedNumber      string
	RecordingProviderKey string
	// Recording values come from direct recording evidence. A recording
	// embedded in a release is only evidence for that position.
	RecordingTitle    string
	RecordingArtists  []string
	RecordingLengthMS *int64
	// ReleaseLengthMS is the position-owned track length from the release.
	ReleaseLengthMS *int64
	// TrackTitle, TrackArtists, and TrackLengthMS are the values used to match
	// one source file against this release position. They prefer release
	// normalized_tracks values, then direct recording evidence, then the
	// position-scoped embedded recording.
	TrackTitle    string    `json:"track_title,omitempty"`
	TrackArtists  *[]string `json:"track_artists,omitempty"`
	TrackLengthMS *int64    `json:"track_length_ms,omitempty"`
	Authority     int
	FetchOrder    int64
}
