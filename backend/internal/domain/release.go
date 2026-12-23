package domain

import (
	"fmt"

	"github.com/google/uuid"
)

type Release interface {
	CatalogEntity
	Title() string
	Group() (ReleaseGroup, error)
	ArtistCredits() ([]ArtistCredit, error)
	Tracks() ([]Track, error)
}

// A group embedded in a release may have only a title, without a catalog key.
type ReleaseGroup interface {
	Key() CatalogKey
	Title() string
}

type Track interface {
	ID() uuid.UUID
	Position() TrackPosition
	Recording() (Recording, error)
	Overrides() TrackOverrides
}

type TrackPosition struct {
	// Medium and Ordinal are zero-based storage coordinates.
	Medium, Ordinal int
	// A missing provider number differs from an explicit zero (pregap).
	DiscNumber, Number *int
	DisplayedNumber    string
}

// TrackOverrides belong to one position, even when several share a recording.
type TrackOverrides struct {
	Title                       *string
	DurationMS, ReleaseLengthMS *int64
	ArtistNames                 *[]string
}

type ReleaseProfile struct {
	Summary, Group, Credits, Tracks, Recording Load
}

func ReleaseList() ReleaseProfile {
	return ReleaseProfile{Summary: SelectIn}
}

func ReleaseEdit() ReleaseProfile {
	return ReleaseProfile{Group: Joined, Credits: SelectIn, Tracks: SelectIn, Recording: Joined}
}

func ReleaseMatching() ReleaseProfile {
	return ReleaseProfile{Credits: SelectIn, Tracks: SelectIn, Recording: Joined}
}

// ValidateGraph checks the load strategies supported by release detail queries.
// Collections are batched separately to avoid multiplying tracks by credits.
func (p ReleaseProfile) ValidateGraph() error {
	if p.Summary != Raise ||
		(p.Group != Raise && p.Group != Joined) ||
		(p.Credits != Raise && p.Credits != SelectIn) ||
		(p.Tracks != Raise && p.Tracks != SelectIn) ||
		(p.Recording != Raise && (p.Recording != Joined || p.Tracks != SelectIn)) {
		return fmt.Errorf("unsupported release graph profile %+v", p)
	}
	return nil
}
