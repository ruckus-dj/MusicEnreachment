package domain

import (
	"encoding/json"
	"testing"
)

func TestMatchingAssignmentRequiresFileMemberID(t *testing.T) {
	var assignment MatchingAssignment
	data, err := json.Marshal(MatchingAssignment{Medium: 1, Position: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &assignment); err != nil || assignment != (MatchingAssignment{Medium: 1, Position: 2}) {
		t.Fatalf("zero digest round trip = %+v, %v", assignment, err)
	}
	for _, raw := range []string{`{}`, `{"file_member_id":null}`, `{"file_member_id":"00"}`, `{"extra":true,` + string(data[1:])} {
		if err := json.Unmarshal([]byte(raw), &assignment); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
