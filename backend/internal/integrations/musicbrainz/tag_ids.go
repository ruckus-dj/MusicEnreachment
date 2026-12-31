package musicbrainz

import (
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// Sparse results can omit identities. Check only fields used to build tags,
// not unrelated IDs in arbitrary provider extensions or URL relationships.
type optionalTagID struct{}

func (*optionalTagID) UnmarshalJSON(data []byte) error {
	var id string
	if json.Unmarshal(data, &id) != nil || id != "" && !validMBID(id) {
		return ErrInvalidResponse
	}
	return nil
}

// A zero identity invalidates the journal page. Other nested defects only
// exclude their own recording in validBrowsedRecording. Keep scanning past
// malformed nonzero IDs so they cannot mask a later zero on the same item.
var errZeroBrowseTagID = errors.New("zero MusicBrainz browse tag id")

type browseTagID struct{}

func (*browseTagID) UnmarshalJSON(data []byte) error {
	var value string
	if json.Unmarshal(data, &value) == nil {
		if id, err := domain.ParseUUID(value); err == nil && id == uuid.Nil {
			return errZeroBrowseTagID
		}
	}
	return nil
}

type tagParty[T any] struct {
	ID T `json:"id"`
}

type tagCredit[T any] struct {
	Artist tagParty[T] `json:"artist"`
}

type recordingTagIDs[T any] struct {
	ID        T              `json:"id"`
	Credits   []tagCredit[T] `json:"artist-credit"`
	Relations []struct {
		Artist tagParty[T] `json:"artist"`
		Work   struct {
			ID        T              `json:"id"`
			Relations []tagCredit[T] `json:"relations"`
		} `json:"work"`
	} `json:"relations"`
}

type trackTagIDs struct {
	ID        optionalTagID                  `json:"id"`
	Credits   []tagCredit[optionalTagID]     `json:"artist-credit"`
	Recording recordingTagIDs[optionalTagID] `json:"recording"`
}

type releaseTagIDs struct {
	Group   tagParty[optionalTagID]    `json:"release-group"`
	Credits []tagCredit[optionalTagID] `json:"artist-credit"`
	Media   []struct {
		Pregap     trackTagIDs   `json:"pregap"`
		Tracks     []trackTagIDs `json:"tracks"`
		DataTracks []trackTagIDs `json:"data-tracks"`
	} `json:"media"`
}

// ValidReleaseTagIDs also guards normalization of older, saved summaries.
func ValidReleaseTagIDs(raw json.RawMessage) bool {
	return json.Unmarshal(raw, &releaseTagIDs{}) == nil
}

func validRecordingTagIDs(raw json.RawMessage) bool {
	return json.Unmarshal(raw, &recordingTagIDs[optionalTagID]{}) == nil
}

// Recording search also supplies release summaries for later lookups.
func validRecordingHitIDs(raw json.RawMessage) bool {
	var hit struct {
		recordingTagIDs[optionalTagID]
		Releases []struct {
			ID string `json:"id"`
			releaseTagIDs
		} `json:"releases"`
	}
	if json.Unmarshal(raw, &hit) != nil {
		return false
	}
	for i := range hit.Releases {
		if !validMBID(hit.Releases[i].ID) {
			return false
		}
	}
	return true
}
