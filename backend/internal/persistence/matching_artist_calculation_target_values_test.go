package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func TestCurrentArtistScoringProbeUsesExactEffectiveDuration(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, probe string
		duration    *int64
		malformed   bool
	}{
		{name: "empty", probe: `{}`},
		{name: "non-audio", probe: `{"format":{"duration":1},"streams":[{"codec_type":"video"}]}`, malformed: true},
		{name: "number", probe: `{"format":{"duration":12.0035},"streams":[{"codec_type":"audio"}]}`, duration: new(int64(12004))},
		{name: "equivalent string and irrelevant probe details", probe: `{"format":{"duration":" 120035e-4 ","bit_rate":"9999"},"streams":[{"codec_type":"audio","codec_name":"flac"}]}`, duration: new(int64(12004))},
		{name: "exact below half", probe: `{"format":{"duration":"12.003499999999999999"},"streams":[{"codec_type":"audio"}]}`, duration: new(int64(12003))},
		{name: "absence differs from measured zero", probe: `{"format":{"duration":"0.000001"},"streams":[{"codec_type":"audio"}]}`, duration: new(int64(0))},
		{name: "overflow", probe: `{"format":{"duration":"9223372036854775.8075"},"streams":[{"codec_type":"audio"}]}`},
		{name: "invalid signs", probe: `{"format":{"duration":"+-1"},"streams":[{"codec_type":"audio"}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := currentArtistScoringProbe(json.RawMessage(tt.probe))
			want := currentArtistProbe{DurationMS: tt.duration, Malformed: tt.malformed}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("probe = %+v, want %+v", got, want)
			}
		})
	}
}

func TestCurrentArtistScoringTagsUseCorrectedValuesNotReportMetadata(t *testing.T) {
	t.Parallel()
	observed := json.RawMessage(`{"ALBUM":["Raw album"],"ARTIST":["Artist"],"TRACKNUMBER":["01"],"GENRE":["Unrelated"]}`)
	corrected := json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[
		{"key":"ALBUM","index":0,"original":"Raw album","replacement":"Corrected album"}]},"user_revision":"old"}`)
	got, err := currentArtistScoringTags(observed, corrected)
	if err != nil {
		t.Fatal(err)
	}
	// A correction with the same effective value must compare equal to a
	// native spelling, even if the tag alias or numeric spelling differs.
	want, err := currentArtistScoringTags(json.RawMessage(`{"album":["Corrected album"],"ARTIST":["Artist"],"TRACK":["1"]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || len(got.Album) != 1 || got.Album[0] != "Corrected album" {
		t.Fatalf("effective source tags = %+v, want %+v", got, want)
	}
	const id = "abcdef01-2345-4678-9abc-def012345678"
	got, err = currentArtistScoringTags(json.RawMessage(`{"MUSICBRAINZ_ALBUM_ID":["`+id+`"],"MUSICBRAINZ RELEASE ID":["{`+id+`}"],
		"MUSICBRAINZ_RELEASEMBID":["x`+id+`y"],"MUSICBRAINZ_TRACKID":["`+uuid.Nil.String()+`"]}`), nil)
	if err != nil || !reflect.DeepEqual(got.ReleaseIDs, []string{id}) || len(got.RecordingIDs) != 0 ||
		!reflect.DeepEqual(got.InvalidReleases, []string{"x" + id + "y"}) || !reflect.DeepEqual(got.InvalidRecordings, []string{uuid.Nil.String()}) {
		t.Fatalf("artist target lost source identity or diagnostics: %+v %v", got, err)
	}
}

func TestProjectCurrentArtistTargetComparesEffectiveValuesAcrossLocations(t *testing.T) {
	t.Parallel()
	first := IncomingGroupingCapture{
		VariantID: &domain.MediaVariantID{1}, LocationID: uuid.UUID{2}, WorkID: uuid.UUID{3},
		RelativePath: "edition/one.flac", CaptureAnalysisID: new(uuid.UUID{4}),
		MetadataWinner: new(uuid.UUID{4}), ProbeWinner: new(uuid.UUID{5}), Ready: true,
		Tags:               json.RawMessage(`{"ALBUM":["Album"],"TRACKNUMBER":["01"]}`),
		ProbeResult:        json.RawMessage(`{"format":{"duration":1},"streams":[{"codec_type":"audio"}]}`),
		MetadataProvenance: json.RawMessage(`{"source":"first"}`),
		Fingerprint:        new("same"), FingerprintResultID: new(uuid.UUID{6}), FingerprintWinner: new(uuid.UUID{6}),
		FingerprintDuration: new(1.0), FingerprintVersion: new("version"),
		FingerprintAlgorithmNamespace: new("test"), FingerprintAlgorithmID: new(int16(1)),
		FingerprintParserVersion: new(1),
	}
	second := first
	second.LocationID, second.WorkID, second.RelativePath = uuid.UUID{7}, uuid.UUID{8}, "second-folder/one.flac"
	second.CaptureAnalysisID, second.MetadataWinner, second.ProbeWinner = new(uuid.UUID{9}), new(uuid.UUID{9}), new(uuid.UUID{10})
	second.FingerprintResultID, second.FingerprintWinner = new(uuid.UUID{11}), new(uuid.UUID{11})
	second.MetadataProvenance = json.RawMessage(`{"source":"second"}`)
	second.Tags = json.RawMessage(`{"album":["Album"],"TRACK":["1"],"GENRE":["Unrelated"]}`)
	second.TagEncoding = json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[]},"user_revision":"new"}`)
	second.ProbeResult = json.RawMessage(`{"format":{"duration":"1.00001","bit_rate":"123"},"streams":[{"codec_type":"audio","codec_name":"flac"}]}`)

	// Compare the original observations before any scoring normalization.
	key, err := AcoustIDRequestCacheKeyForCapture(first)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := AcoustIDRequestCacheKeyForCapture(second); err != nil || other != key || !SameAcoustIDFingerprintIdentity(first, second) {
		t.Fatalf("equivalent fingerprint from another work lost cache identity: %q, %v", other, err)
	}
	for name, change := range map[string]func(*IncomingGroupingCapture){
		"fingerprint": func(c *IncomingGroupingCapture) { c.Fingerprint = new("other") },
		"duration":    func(c *IncomingGroupingCapture) { c.FingerprintDuration = new(2.0) },
		"namespace":   func(c *IncomingGroupingCapture) { c.FingerprintAlgorithmNamespace = new("other") },
		"algorithm":   func(c *IncomingGroupingCapture) { c.FingerprintAlgorithmID = new(int16(2)) },
		"fpcalc":      func(c *IncomingGroupingCapture) { c.FingerprintVersion = new("other") },
		"parser":      func(c *IncomingGroupingCapture) { c.FingerprintParserVersion = new(2) },
		"source":      func(c *IncomingGroupingCapture) { c.VariantID = &domain.MediaVariantID{} },
	} {
		changed := second
		change(&changed)
		if other, err := AcoustIDRequestCacheKeyForCapture(changed); err != nil || other == key || SameAcoustIDFingerprintIdentity(first, changed) {
			t.Fatalf("changed %s did not produce a distinct valid cache identity: %q, %v", name, other, err)
		}
	}

	input := CurrentArtistCalculationInput{
		GroupID: uuid.UUID{12}, Captures: []IncomingGroupingCapture{first, second},
		Locations: []IncomingGroupingMemberLocation{
			{VariantID: first.MemberID(), LocationID: first.LocationID, WorkID: first.WorkID, RelativePath: first.RelativePath, Mtime: time.Unix(1, 0)},
			{VariantID: second.MemberID(), LocationID: second.LocationID, WorkID: second.WorkID, RelativePath: second.RelativePath, Mtime: time.Unix(1, 0)},
		},
	}
	read := func() (string, []IncomingGroupingCapture) {
		t.Helper()
		digest, captures, err := projectCurrentArtistTarget(input, "0.7")
		if err != nil {
			t.Fatal(err)
		}
		return digest, captures
	}
	baseline, scoring := read()
	// All locations remain available to the solver, but only the scoring copy
	// shares the representative observation needed by the legacy comparator.
	if len(scoring) != 2 || scoring[1].LocationID != second.LocationID || scoring[1].RelativePath != second.RelativePath ||
		scoring[0].CaptureAnalysisID != scoring[1].CaptureAnalysisID ||
		!bytes.Equal(scoring[0].TagEncoding, scoring[1].TagEncoding) ||
		!bytes.Equal(scoring[0].ProbeResult, scoring[1].ProbeResult) ||
		!SameAcoustIDFingerprintIdentity(scoring[0], scoring[1]) || input.Captures[1].CaptureAnalysisID != second.CaptureAnalysisID {
		t.Fatalf("equivalent locations were not normalized for scoring without changing authority: %+v", scoring)
	}
	input.Captures[0].CaptureAnalysisID = new(uuid.UUID{13})
	input.Captures[0].MetadataWinner = new(uuid.UUID{13})
	input.Captures[0].ProbeWinner = new(uuid.UUID{14})
	input.Captures[0].FingerprintWinner = new(uuid.UUID{15})
	input.Locations[0].InventoryPath = "/different-inventory-only-field"
	if got, _ := read(); got != baseline {
		t.Fatal("equivalent winner IDs or incidental inventory path changed witness")
	}

	for _, conflict := range []struct {
		name string
		edit func(*IncomingGroupingCapture)
	}{
		{"effective tags", func(c *IncomingGroupingCapture) { c.Tags = json.RawMessage(`{"ALBUM":["different"]}`) }},
		{"compound track total", func(c *IncomingGroupingCapture) {
			c.Tags = json.RawMessage(`{"ALBUM":["Album"],"TRACKNUMBER":["01/12"]}`)
		}},
		{"release year", func(c *IncomingGroupingCapture) {
			c.Tags = json.RawMessage(`{"ALBUM":["Album"],"TRACKNUMBER":["01"],"DATE":["1994"]}`)
		}},
		{"effective duration", func(c *IncomingGroupingCapture) {
			c.ProbeResult = json.RawMessage(`{"format":{"duration":2},"streams":[{"codec_type":"audio"}]}`)
		}},
	} {
		t.Run(conflict.name, func(t *testing.T) {
			conflict.edit(&input.Captures[1])
			if _, _, err := projectCurrentArtistTarget(input, "0.7"); !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("disagreeing locations returned %v", err)
			}
			input.Captures[1] = second
		})
	}
	for i := range input.Captures {
		input.Captures[i].Fingerprint = nil
	}
	if got, _ := read(); got == baseline {
		t.Fatal("missing local fingerprints did not change matching readiness witness")
	}
	input.Captures[0].Fingerprint = first.Fingerprint
	input.Captures[1].Fingerprint = new("different")
	if got, scoring := read(); got == baseline || SameAcoustIDFingerprintIdentity(scoring[0], scoring[1]) {
		t.Fatal("a fingerprint that changes the selector's conflict outcome was not witnessed")
	}
	input.Captures[1] = second
	if restored, _ := read(); restored != baseline {
		t.Fatal("restoring equivalent values did not restore the witness")
	}
	a, b, c := uuid.UUID{1}.String(), uuid.UUID{2}.String(), uuid.UUID{3}.String()
	// The same captured tags used to produce an artist-only search or an
	// album plan without the recording stage. Neither covers the new scope.
	member := first
	member.Tags = json.RawMessage(`{"ARTIST":["Artist"],"MUSICBRAINZ_TRACKID":["invalid"]}`)
	if err := (currentSearchScope{}).validate([]IncomingGroupingCapture{member}); err != nil {
		t.Fatalf("invalid recording tag changed artist route: %v", err)
	}
	member.Tags = json.RawMessage(`{"ARTIST":["Artist"],"MUSICBRAINZ_TRACKID":["` + a + `"]}`)
	if err := (currentSearchScope{}).validate([]IncomingGroupingCapture{member}); !errors.Is(err, errArtistIdentificationChanged) {
		t.Fatalf("artist delivery missed tag-only recording: %v", err)
	}
	member.Tags = json.RawMessage(`{"ALBUM":["Album"],"MUSICBRAINZ_TRACKID":["` + a + `"]}`)
	for _, includeRecording := range []bool{false, true} {
		tags := map[string][]string{"ALBUM": {"Album"}}
		if includeRecording {
			tags["MUSICBRAINZ_TRACKID"] = []string{a}
		}
		plan, _ := policy.PlanFallbackQueries([]map[string][]string{tags})
		digest, err := digestCurrentArtistValues(fallbackPlanDomain, plan)
		if err != nil {
			t.Fatal(err)
		}
		scope := currentSearchScope{witness: &CurrentFallbackInputV1{PlanSHA256: digest}}
		err = scope.validate([]IncomingGroupingCapture{member})
		if includeRecording && err != nil || !includeRecording && !errors.Is(err, ErrCurrentFallbackScopeChanged) {
			t.Fatalf("fallback plan includes recording=%t: %v", includeRecording, err)
		}
	}

	ids, scores := projectAcoustID(acoustid.LookupResult{Available: true, Matches: []acoustid.Match{
		{RecordingIDs: []string{a, b}, Score: new(0.0)},
		{RecordingIDs: []string{a}, Score: new(0.42)},
		{RecordingIDs: []string{c}, ReleaseIDs: []string{b}},
	}})
	if !reflect.DeepEqual(ids, domain.MusicBrainzIDs{Recordings: []string{a, b, c}, Releases: []string{b}}) ||
		!reflect.DeepEqual(scores, map[string]float64{a: 0.42, b: 0}) {
		t.Fatalf("wrong recording or confidence scope: %+v, %v", ids, scores)
	}
	input.Captures[0].Identification, input.Captures[0].AcoustIDScores = ids, scores
	identified, _ := read()
	delete(scores, b)
	if changed, _ := read(); identified == baseline || changed == identified {
		t.Fatal("target digest lost identification or treated missing confidence as zero")
	}
	input.Captures[0] = first
	input.Captures[0].RelativePath = "edition/renamed.flac"
	if renamed, _ := read(); renamed == baseline {
		t.Fatal("filename fallback changed without invalidating the witness")
	}
	input.Captures[0].RelativePath = first.RelativePath
	input.Locations[0].Mtime = time.Unix(2, 0)
	if moved, _ := read(); moved == baseline {
		t.Fatal("physical source replacement did not change witness")
	}
}
