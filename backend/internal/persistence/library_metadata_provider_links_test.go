package persistence

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestProviderNativeTrackMBIDAudioPositions(t *testing.T) {
	const releaseKey = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	const recording = "11111111-1111-4111-8111-111111111111"
	const otherRecording = "22222222-2222-4222-8222-222222222222"
	const pregap = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const first = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const last = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	const data = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"

	track := func(id, recording string) string {
		return fmt.Sprintf(`{"id":%q,"recording":{"id":%q}}`, id, recording)
	}
	media := json.RawMessage(fmt.Sprintf(`[{"pregap":%s,"tracks":[%s,%s],"data-tracks":[%s]}]`,
		track(pregap, recording), track(first, recording), track(last, otherRecording), track(data, recording)))
	recordingID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+recording))
	otherRecordingID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+otherRecording))
	tests := []struct {
		name        string
		position    int
		native      string
		recording   string
		recordingID uuid.UUID
	}{
		{name: "pregap", position: 0, native: pregap, recording: recording, recordingID: recordingID},
		{name: "first normal shared recording", position: 1, native: first, recording: recording, recordingID: recordingID},
		{name: "last normal", position: 2, native: last, recording: otherRecording, recordingID: otherRecordingID},
	}
	evidence := map[string]catalogdb.FieldEvidence{
		"media": {Authority: 3, FetchOrder: 7}, "normalized_tracks": {Authority: 3, FetchOrder: 7},
		"__tracks": {Authority: 3, FetchOrder: 7},
	}
	evidenceJSON, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trackID := musicbrainz.ReleaseTrackID(releaseKey, tt.native)
			normalized, err := json.Marshal([]ProviderNormalizedTrack{{
				ID: trackID, RecordingID: tt.recordingID, Medium: 0, Position: tt.position,
				RecordingProviderKey: tt.recording,
			}})
			if err != nil {
				t.Fatal(err)
			}
			fields := map[string]json.RawMessage{"media": media, "normalized_tracks": normalized}
			fieldsJSON, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			source := providerPositionTrackSource{TrackID: trackID, RecordingID: tt.recordingID, Medium: 0, Position: tt.position, Authority: 3, FetchOrder: 7}
			if got, ok := providerPositionNativeTrackKey(fieldsJSON, evidenceJSON, source, releaseKey, tt.recording); !ok || got != tt.native {
				t.Errorf("library link = %q, %v; want %q, true", got, ok, tt.native)
			}
			position := catalogdb.MatchingReleaseTrack{ID: trackID, Medium: 0, Position: tt.position, RecordingProviderKey: tt.recording, Authority: 3, FetchOrder: 7}
			if got, ok := acceptedPublicationNativeReleaseTrackMBID(fields, evidence, position, releaseKey); !ok || got != tt.native {
				t.Errorf("publication track MBID = %q, %v; want %q, true", got, ok, tt.native)
			}
			const wrongRelease = "ffffffff-ffff-4fff-8fff-ffffffffffff"
			if _, ok := providerPositionNativeTrackKey(fieldsJSON, evidenceJSON, source, wrongRelease, tt.recording); ok {
				t.Error("library accepted evidence from another release")
			}
			if _, ok := acceptedPublicationNativeReleaseTrackMBID(fields, evidence, position, wrongRelease); ok {
				t.Error("publication accepted evidence from another release")
			}
		})
	}
	if got, ok := providerMediaTrackMBID(media, 0, 3, recording); ok {
		t.Errorf("data track returned at audio position 3: %q", got)
	}
	legacy := json.RawMessage(fmt.Sprintf(`[{"tracks":[%s,%s],"data-tracks":[%s]}]`,
		track(first, recording), track(last, otherRecording), track(data, recording)))
	if got, ok := providerMediaTrackMBID(legacy, 0, 0, recording); !ok || got != first {
		t.Errorf("legacy first track = %q, %v; want %q, true", got, ok, first)
	}
	if got, ok := providerMediaTrackMBID(legacy, 0, 1, otherRecording); !ok || got != last {
		t.Errorf("legacy last track = %q, %v; want %q, true", got, ok, last)
	}
	if got, ok := providerMediaTrackMBID(media, 0, 1, otherRecording); ok {
		t.Errorf("track with mismatched recording accepted: %q", got)
	}
	nullPregap := json.RawMessage(fmt.Sprintf(`[{"pregap":null,"tracks":[%s]}]`, track(first, recording)))
	if got, ok := providerMediaTrackMBID(nullPregap, 0, 0, recording); !ok || got != first {
		t.Errorf("null pregap first track = %q, %v; want %q, true", got, ok, first)
	}
}
