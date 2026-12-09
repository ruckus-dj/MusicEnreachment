package persistence

import (
	"strings"
	"testing"
)

func TestMatchingRecordingFailureMessageUsesOnlySafeIDs(t *testing.T) {
	t.Parallel()
	const recording = "11111111-1111-4111-8111-111111111111"
	const release = "22222222-2222-4222-8222-222222222222"
	const untrusted = "unsafe response\nhttps://user:password@provider.internal"
	for _, tt := range []struct {
		name, recordingID, releaseID string
		wantRecording, wantRelease   bool
	}{
		{name: "both owned IDs", recordingID: recording, releaseID: release, wantRecording: true, wantRelease: true},
		{name: "invalid release ID", recordingID: recording, releaseID: untrusted, wantRecording: true},
		{name: "invalid recording ID", recordingID: untrusted, releaseID: release},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := matchingRecordingFailureMessage(tt.recordingID, tt.releaseID)
			if strings.Contains(got, recording) != tt.wantRecording || strings.Contains(got, release) != tt.wantRelease ||
				strings.Contains(got, "password") || !strings.Contains(got, "Retry") || !strings.Contains(got, "Incoming") {
				t.Fatalf("unexpected safe failure reason: %q", got)
			}
		})
	}
}
