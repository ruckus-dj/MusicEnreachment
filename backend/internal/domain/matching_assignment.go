package domain

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

// MatchingAssignment records a file and its one-based provider coordinates.
type MatchingAssignment struct {
	FileMemberID    MediaVariantID `json:"file_member_id"`
	ProviderTrackID uuid.UUID      `json:"provider_track_id"`
	Medium          int            `json:"medium"`
	Position        int            `json:"position"`
}

func (a *MatchingAssignment) UnmarshalJSON(data []byte) error {
	// Missing and null are invalid, but the all-zero digest is a valid key.
	type fields MatchingAssignment
	var wire struct {
		fields
		FileMemberID *MediaVariantID `json:"file_member_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if wire.FileMemberID == nil {
		return errors.New("matching assignment requires file_member_id")
	}
	wire.fields.FileMemberID = *wire.FileMemberID
	*a = MatchingAssignment(wire.fields)
	return nil
}
