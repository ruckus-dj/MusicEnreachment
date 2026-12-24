package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMediaVariantID(t *testing.T) {
	const digest = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	var id MediaVariantID
	if err := id.UnmarshalText([]byte(digest)); err != nil {
		t.Fatal(err)
	}
	raw, err := id.Value()
	if err != nil {
		t.Fatal(err)
	}
	var scanned MediaVariantID
	if err := scanned.Scan(raw); err != nil || scanned != id || scanned.String() != digest {
		t.Fatalf("bytea round trip: %v, %v", scanned, err)
	}
	for _, value := range []any{nil, []byte{}, make([]byte, 31), make([]byte, 33), digest} {
		if scanned.Scan(value) == nil || scanned != id {
			t.Fatal("invalid bytea changed identity")
		}
	}
	for _, value := range []string{strings.ToUpper(digest), digest[:62], digest + "00", "zz" + digest[2:]} {
		if scanned.UnmarshalText([]byte(value)) == nil || scanned != id {
			t.Fatal("noncanonical identity accepted")
		}
	}
	for _, value := range []*MediaVariantID{nil, {}, &id} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var decoded *MediaVariantID
		if err := json.Unmarshal(encoded, &decoded); err != nil || !decoded.Equal(value) {
			t.Fatalf("JSON %s: %v", encoded, err)
		}
		if value != nil && string(encoded) != "\""+value.String()+"\"" {
			t.Fatalf("unexpected encoding %s", encoded)
		}
	}
}
