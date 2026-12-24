package domain

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestIncomingMemberID(t *testing.T) {
	if _, err := json.Marshal(IncomingMemberID{}); err == nil {
		t.Fatal("absent member encoded as a valid identity")
	}
	location := uuid.New()
	digest := MediaVariantID{}
	copy(digest[:], location[:])
	members := map[IncomingMemberID][]byte{ProvisionalMember(location): location[:], MediaMember(digest): digest[:], MediaMember(MediaVariantID{}): make([]byte, 32)}
	if len(members) != 3 {
		t.Fatal("member identities collided")
	}
	for id, raw := range members {
		value, err := id.Value()
		if err != nil || !bytes.Equal(value.([]byte), raw) {
			t.Fatalf("invalid bytea for %s: %v", id, err)
		}
		var scanned IncomingMemberID
		if err := scanned.Scan(raw); err != nil || scanned != id {
			t.Fatalf("scan %s: %v", id, err)
		}
	}
	encoded, err := json.Marshal(members)
	if err != nil || !bytes.Contains(encoded, []byte(location.String())) || !bytes.Contains(encoded, []byte(digest.String())) {
		t.Fatalf("member JSON %s: %v", encoded, err)
	}
	var decoded map[IncomingMemberID][]byte
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	for id, raw := range members {
		if !bytes.Equal(decoded[id], raw) {
			t.Fatalf("lost member %s", id)
		}
	}
	id := MediaMember(digest)
	if id.Scan(make([]byte, 17)) == nil || id.UnmarshalText([]byte("invalid")) == nil || id != MediaMember(digest) {
		t.Fatal("invalid input changed member")
	}
}
