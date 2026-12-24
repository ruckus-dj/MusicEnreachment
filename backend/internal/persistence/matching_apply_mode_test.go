package persistence

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestRejectManualOnlyMatchingEvaluation(t *testing.T) {
	t.Run("manual scope survives only an equivalent replacement work", func(t *testing.T) {
		digest := domain.MediaVariantID(sha256.Sum256([]byte("manual audio")))
		original := IncomingMatchMemberFence{FileMemberID: uuid.New(), WorkID: uuid.New(), SourceSHA256: &digest}
		current := original
		current.WorkID = uuid.New()
		same := func() bool {
			return sameManualMemberFences([]IncomingMatchMemberFence{original}, []IncomingMatchMemberFence{current})
		}
		if !same() {
			t.Fatal("same variant and SHA rejected after work replacement")
		}
		current.FileMemberID = uuid.New()
		if same() {
			t.Fatal("different variant accepted with same SHA")
		}
		current.FileMemberID = original.FileMemberID
		current.SourceSHA256 = &domain.MediaVariantID{}
		if same() {
			t.Fatal("changed SHA accepted")
		}
		current.SourceSHA256, original.SourceSHA256 = nil, nil
		if same() {
			t.Fatal("unidentified replacement accepted")
		}
	})

	tests := []struct {
		name      string
		evidence  string
		wantError string
	}{
		{
			name:     "automatic evaluation remains applicable",
			evidence: `{"evaluation_decision":{}}`,
		},
		{
			name:      "manual review authority cannot be automatically applied",
			evidence:  `{"evaluation_decision":{},"manual_authority":{"version":1,"execution_mode":"manual_review","selected_release_mbid":"00000000-0000-4000-8000-000000000001"}}`,
			wantError: "manual-review evaluations cannot be applied automatically",
		},
		{
			name:      "unknown manual authority fields fail closed",
			evidence:  `{"manual_authority":{"version":1,"execution_mode":"manual_review","selected_release_mbid":"00000000-0000-4000-8000-000000000001","unexpected":true}}`,
			wantError: "manual authority is invalid",
		},
		{
			name:      "malformed manual authority fails closed",
			evidence:  `{"manual_authority":{"version":1,"execution_mode":"automatic","selected_release_mbid":"00000000-0000-4000-8000-000000000001"}}`,
			wantError: "manual authority is invalid",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := rejectManualOnlyMatchingEvaluation(json.RawMessage(test.evidence))
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error = %v, want substring %q", err, test.wantError)
			}
		})
	}
}
