package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestReplay(t *testing.T) {
	evidence := json.RawMessage(`{"evaluation_decision":{"version":1,"group_id":"11111111-1111-4111-8111-111111111111","outcome":"review","assignments":[]}}`)
	var report totals
	for _, kind := range []string{persistence.MatchingProviderFencedResultKind, "invalid"} {
		report.addRow(row{Kind: kind, Evidence: evidence, Members: []domain.MediaVariantID{{1}}})
	}
	if report != (totals{ProviderFencedRows: 1, InvalidRows: 1, BaselineFiles: 1, BaselineReview: 1}) {
		t.Fatalf("unexpected replay counts: %+v", report)
	}

	const input = `{"Sources":[{"ID":"a","Folders":["x"],"File":{"Tags":{"TITLE":[%q]}}}],%s}`
	const single = `{"ID":"s","Positions":[{"Medium":1,"Ordinal":1,"Track":{"Title":"Song"}}]}`
	const first = `{"Medium":2,"Ordinal":1,"Track":{"Title":"Song"}}`
	const second = `{"Medium":2,"Ordinal":2,"Track":{"Title":"Jazz"}}`
	const double = `{"ID":"d","Positions":[` + first + `,` + second + `]}`
	const reversed = `{"ID":"d","Positions":[` + second + `,` + first + `]}`
	const repeated = `"Fallback":[[` + double + `],[` + reversed + `]]`
	acoustic := strings.Replace(`"Artist":[`+single+`]`, `"Track"`, `"AcousticByFile":{"a":%s},"Track"`, 1)
	const artist = `"Artist":[` + single + `,` + double + `]`
	const fallback = `"Fallback":[[` + single + `],[` + double + `]]`

	// Both releases match Song, but only the single has full coverage.
	song := &experimentOutput{"s", 1, map[string]experimentPosition{"a": {1, 1}}}
	jazz := &experimentOutput{"d", 8.0 / 9, map[string]experimentPosition{"a": {2, 2}}}
	const rec = "11111111-1111-4111-8111-111111111111"
	const edition = "22222222-2222-4222-8222-222222222222"
	const card = `{"ID":"` + edition + `","Positions":[{"Medium":1,"Ordinal":1,"RecordingMBID":"` + rec + `","Track":{"Title":"Song"}}]}`
	const recording = `"RecordingIDs":[{"Namespace":"musicbrainz","ID":"` + rec + `"}]`
	const release = `"ReleaseIDs":[{"Namespace":"musicbrainz","ID":"` + edition + `"}]`
	const ready = `,"Identification":[{"FileID":"a","Code":"acoustid","State":"ready","Candidates":[`
	const extra = `"Artist":[],"Additional":[` + card + `]`
	const known = `"Fallback":[[` + card + `]]`
	identified := &experimentOutput{edition, 1, song.Selected}
	// Equal title and acoustic weights give (1+.5)/2. Album weights are 8 and 4.
	half := &experimentOutput{edition, 5.0 / 6, song.Selected}
	for _, tc := range []struct {
		name, title, route string
		want               *experimentOutput
	}{
		{"artist single", "Song", artist, song},
		{"null acoustic", "Song", fmt.Sprintf(acoustic, "null"), song},
		{"zero acoustic", "Song", fmt.Sprintf(acoustic, "0"), nil},
		{"fallback reordered", "Jazz", repeated, jazz},
		{"artist double", "Jazz", artist, jazz},
		{"fallback earlier best", "Song", fallback, song},
		{"fallback later match", "Jazz", fallback, jazz},
		{"fallback later best", "Song", `"Fallback":[[` + double + `],[` + single + `,` + double + `]]`, song},
		{"below threshold", "Jazz", artist + `,"Threshold":0.9`, nil},
		{"recording expands", "Song", extra + ready + `{` + recording + `}]}]`, identified},
		{"release does not score recording", "Song", extra + ready + `{` + release + `,"Score":0}]}]`, identified},
		{"maximum without expansion", "Song", known + ready + `{` + recording + `,"Score":0.5},{` + recording + `,"Score":0}]}]`, half},
		{"zero counts", "Song", known + ready + `{` + recording + `,"Score":0}]}]`, nil},
		{"different recording", "Song", known + ready + `{` + strings.Replace(recording, rec, edition, 1) + `,"Score":0}]}]`, identified},
		{"other namespace", "Song", extra + ready + `{` + strings.Replace(recording, "musicbrainz", "other", 1) + `}]}]`, nil},
		{"other provider", "Song", known + strings.Replace(ready, "acoustid", "other", 1) + `{` + recording + `,"Score":0}]}]`, identified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := runExperiment(strings.NewReader(fmt.Sprintf(input, tc.title, tc.route)), &out); code != 0 {
				t.Fatalf("exit %d: %s", code, &out)
			}
			var got *experimentOutput
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %s, want %+v", &out, tc.want)
			}
		})
	}

	conflict := strings.Replace(fallback, `"ID":"d"`, `"ID":"s"`, 1)
	for _, invalid := range []string{fmt.Sprintf(input, "Song", artist) + " {}",
		fmt.Sprintf(input, "Song", known+strings.Replace(ready, "ready", "pending", 1)+`]}]`),
		fmt.Sprintf(input, "Song", known+ready+`]}, {"FileID":"a","Code":"acoustid","State":"failed"}]`),
		fmt.Sprintf(input, "Song", extra+ready+`{"Score":1.1}]}]`),
		fmt.Sprintf(input, "Song", conflict),
		fmt.Sprintf(input, "Jazz", strings.Replace(repeated, "Jazz", "Blues", 1)),
	} {
		var out bytes.Buffer
		if runExperiment(strings.NewReader(invalid), &out) != 1 || out.Len() != 0 {
			t.Fatalf("unexpected result for invalid input: %s", &out)
		}
	}
}
