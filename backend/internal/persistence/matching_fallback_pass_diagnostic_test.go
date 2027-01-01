package persistence

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestFallbackPublishTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tail fallbackPublishTail
		tail.enter("ownership")
		time.Sleep(time.Millisecond)
		tail.enter("recheck_key")
		time.Sleep(2 * time.Millisecond)
		tail.closeTx(context.DeadlineExceeded)
		time.Sleep(3 * time.Millisecond)
		tail.log(t.Context(), false, context.DeadlineExceeded)
		if tail.failed != "recheck_key" || tail.since.Sub(tail.start) != 6*time.Millisecond || len(tail.elapsed) != 3 {
			t.Fatalf("unexpected cancellation timing %+v", tail)
		}
		for i, field := range []string{"ownership_us", "recheck_key_us", "tx_finish_us"} {
			if attr := tail.elapsed[i]; attr.Key != field || attr.Value.Int64() != int64(i+1)*1000 {
				t.Fatalf("phase %s got %v", field, attr)
			}
		}
	})
}

func TestFallbackPassObservation(t *testing.T) {
	release := matchingReleaseWithEmbeddedRecording()
	release.ProviderKey = "private release"
	recording := MatchingProjectionEntity{Kind: "recording", ProviderKey: "private recording", Fields: json.RawMessage(`{"title":"private"}`)}
	stage := CurrentFallbackStageInput{Projection: ProviderMatchingSnapshot{
		Releases:           []catalogdb.MatchingRelease{release},
		ProjectionEntities: []MatchingProjectionEntity{recording, {Kind: "artist"}},
	}}
	input := CurrentFallbackCalculationInput{Stages: []CurrentFallbackStageInput{stage, stage}}
	o := fallbackPassObservation{step: fallbackRecordings}
	o.elapsed[fallbackRecordings] = time.Millisecond
	values := make(map[string]int64)
	for _, attr := range o.attributes(&input, 3) {
		if attr.Key == "last_step" && attr.Value.String() == "recordings" {
			continue
		}
		if attr.Value.Kind() != slog.KindInt64 {
			t.Fatalf("unexpected non-numeric attribute %s", attr.Key)
		}
		values[attr.Key] = attr.Value.Int64()
	}
	if values["planned_stages"] != 3 || values["complete_stages"] != 2 || values["recordings_us"] != 1000 ||
		values["release_refs"] != 2 || values["recording_refs"] != 2 || values["unique_recordings"] != 1 ||
		values["unique_releases"] != 1 || values["positions"] != 2 || values["max_positions"] != 1 ||
		values["recording_field_bytes"] != int64(2*len(recording.Fields)) || values["release_field_bytes"] != int64(2*len(release.Fields)) {
		t.Fatalf("incorrect partial graph counts: %v", values)
	}
}
