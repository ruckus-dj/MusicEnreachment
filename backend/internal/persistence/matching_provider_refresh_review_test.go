package persistence

import (
	"encoding/json"
	"testing"
)

func TestMatchingProviderRefreshReviewOnly(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		review  bool
		wantErr bool
	}{
		{name: "empty"},
		{name: "null", input: "null"},
		{name: "unmarked", input: `{}`},
		{name: "legacy review", input: `{"provider_refresh_review":{"version":1}}`, review: true},
		{name: "invalid version", input: `{"provider_refresh_review":{"version":2}}`, wantErr: true},
		{name: "invalid marker", input: `{"provider_refresh_review":null}`, wantErr: true},
		{name: "invalid evidence", input: `[]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := matchingProviderRefreshReviewOnly(json.RawMessage(tt.input))
			if got != tt.review || (err != nil) != tt.wantErr {
				t.Fatalf("got review=%t err=%v; want review=%t error=%t", got, err, tt.review, tt.wantErr)
			}
		})
	}
}
