package domain

import (
	"database/sql/driver"
	"fmt"

	"github.com/google/uuid"
)

// IncomingMemberID keeps provisional locations distinct from confirmed content.
// The zero value is absent. A digest containing only zeroes is valid.
type IncomingMemberID struct {
	data MediaVariantID
	size uint8
}

func ProvisionalMember(id uuid.UUID) IncomingMemberID {
	if id == uuid.Nil {
		return IncomingMemberID{}
	}
	var m IncomingMemberID
	copy(m.data[:], id[:])
	m.size = 16
	return m
}

func MediaMember(id MediaVariantID) IncomingMemberID { return IncomingMemberID{data: id, size: 32} }

func (m IncomingMemberID) MediaID() (MediaVariantID, bool) { return m.data, m.size == 32 }

func (m IncomingMemberID) String() string {
	switch m.size {
	case 16:
		return uuid.UUID(m.data[:16]).String()
	case 32:
		return m.data.String()
	}
	return ""
}

func (m IncomingMemberID) MarshalText() ([]byte, error) {
	if m.size == 0 {
		return nil, fmt.Errorf("missing incoming member")
	}
	return []byte(m.String()), nil
}

func (m *IncomingMemberID) UnmarshalText(text []byte) error {
	if len(text) == 36 {
		id, err := uuid.ParseBytes(text)
		if err != nil || id == uuid.Nil || id.String() != string(text) {
			return fmt.Errorf("invalid provisional member")
		}
		*m = ProvisionalMember(id)
		return nil
	}
	var id MediaVariantID
	if err := id.UnmarshalText(text); err != nil {
		return err
	}
	*m = MediaMember(id)
	return nil
}

func (m IncomingMemberID) Value() (driver.Value, error) {
	if m.size == 0 {
		return nil, fmt.Errorf("missing incoming member")
	}
	return m.data[:m.size], nil
}

func (m *IncomingMemberID) Scan(value any) error {
	raw, _ := value.([]byte)
	switch len(raw) {
	case 16:
		id := uuid.UUID(raw)
		if id == uuid.Nil {
			return fmt.Errorf("invalid provisional member")
		}
		*m = ProvisionalMember(id)
	case 32:
		*m = MediaMember(MediaVariantID(raw))
	default:
		return fmt.Errorf("expected 16 or 32 bytes for incoming member")
	}
	return nil
}

func MediaMembers(ids []MediaVariantID) []IncomingMemberID {
	members := make([]IncomingMemberID, len(ids))
	for i, id := range ids {
		members[i] = MediaMember(id)
	}
	return members
}
