package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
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

	const otherEdition = "33333333-3333-4333-8333-333333333333"
	const otherRec = "44444444-4444-4444-8444-444444444444"
	const otherCard = `{"ID":"` + otherEdition + `","Positions":[
		{"Medium":2,"Ordinal":1,"RecordingMBID":"55555555-5555-4555-8555-555555555555","Track":{"Title":"Blues"}},
		{"Medium":2,"Ordinal":2,"RecordingMBID":"` + otherRec + `","Track":{"Title":"Song"}}]}`
	full := modeTotals{Automatic: 1, Full: 1}
	for _, route := range []string{"artist", "fallback split"} {
		t.Run(route, func(t *testing.T) {
			v := sourceVersion{SHA256: strings.Repeat("a", 64), Version: "v1", AcceptedProbe: "probe"}
			pos := assignment{Edition: edition, Recording: rec, Medium: 1, Ordinal: 1}
			row := comparison{
				Control: control{
					Origin: "synthetic", Group: "group", Revision: "2ebb4929", Parameters: "default", Complete: true, Execution: &cost{},
					PositionCounts: map[string]int{edition: 1}, Versions: map[string]sourceVersion{"a": v},
					A: map[string]observation{"a": {
						Selected: &pos, Stage: 1, Apply: "done", Publish: "done",
						Current: &publication{
							Position: pos, SourceSHA256: v.SHA256, AcceptedProbe: v.AcceptedProbe,
							CatalogPolicy: "policy", MetadataEdition: edition, Generation: "g1", OutputSHA256: strings.Repeat("f", 64),
						},
					}},
				},
				Complete: true, Lookup: &cost{}, Expansion: &cost{}, Additional: []experimentRelease{}, AdditionalCounts: map[string]int{},
			}
			decode := func(data string, dst any) {
				t.Helper()
				if err := json.Unmarshal([]byte(data), dst); err != nil {
					t.Fatal(err)
				}
			}
			in := &row.Control.Input
			decode(fmt.Sprintf(input, "Song", `"Artist":[`+card+`],"Threshold":0.7`), in)
			var other experimentRelease
			decode(otherCard, &other)
			if route == "artist" {
				// Zero removes the single in C. Only D can then select the double.
				// Without scoring, the single still wins on coverage.
				row.AdditionalCounts[otherEdition] = 2
				row.Additional = append(row.Additional, other)
				decode(`[{"FileID":"a","State":"ready","Candidates":[{`+recording+`,"Score":0},
					{"ReleaseIDs":[{"Namespace":"musicbrainz","ID":"`+otherEdition+`"}]}]}]`, &row.Identification)
				e := captureEvidence{
					Control: row.Control, GroupID: uuid.NewString(), RunID: uuid.NewString(),
					Revision: uuid.NewString(), Policy: "matching-rapidfuzz-v1", Members: map[string]string{"a": uuid.NewString()},
					BuildVerified: true, ProbesVerified: true, CardsVerified: true,
					WithoutAcoustID: true, BeforeSplit: true, CurrentVerified: true, OutcomesVerified: true, Mixed: &row.Control.Mixed,
				}
				saved := captureEvaluation{
					GroupID: e.GroupID, RunID: e.RunID, Revision: e.Revision, Policy: e.Policy,
					Kind: "artist_current_v1", Threshold: "0.7", Artist: []string{edition},
					Hashes: map[string]string{e.Members["a"]: ""},
					Decision: fmt.Sprintf(`{"version":1,"group_id":"%s","policy_version":"%s","outcome":"unique",
						"selected_release":{"provider_release_id":"%s","provider_release_key":"%s"},
						"assignments":[{"file_member_id":"%s","provider_track_id":"%s","medium":1,"position":1}]}`,
						e.GroupID, e.Policy, uuid.NewString(), edition, e.Members["a"], uuid.NewString()),
				}
				missing := prepareCapture(e, saved)
				if missing.Excluded != "missing_source_sha256" || missing.Control.Complete || missing.Control.A != nil || missing.Control.Input.Sources != nil {
					t.Fatalf("missing SHA: %+v", missing)
				}
				var data, out bytes.Buffer
				if json.NewEncoder(&data).Encode(missing.Control) != nil || runSeal(&data, &out) != 1 || out.Len() != 0 {
					t.Fatal("expected seal rejection")
				}
				rejected := row
				rejected.Control = missing.Control
				var report comparisonReport
				if json.NewEncoder(&data).Encode([]comparison{rejected}) != nil || runComparison(&data, &out) != 0 ||
					json.Unmarshal(out.Bytes(), &report) != nil || report.Excluded["invalid_control"] != 1 || report.Compared != 0 {
					t.Fatalf("expected invalid_control: %s", &out)
				}
				for pair, diff := range report.Changes {
					if diff.Lost != 0 {
						t.Fatalf("excluded capture affected %s: %+v", pair, diff)
					}
				}
				saved.Hashes[e.Members["a"]] = v.SHA256
				for reason, flag := range map[string]*bool{
					"unverified_build": &e.BuildVerified, "unverified_probe": &e.ProbesVerified,
					"unverified_cards": &e.CardsVerified, "unverified_group": &e.BeforeSplit,
					"unverified_outcomes": &e.OutcomesVerified, "unverified_current": &e.CurrentVerified,
				} {
					*flag = false
					got := prepareCapture(e, saved)
					if got.Excluded != reason || got.Control.Complete || got.Control.valid() {
						t.Fatalf("expected exclusion %s, got %q", reason, got.Excluded)
					}
					*flag = true
				}
				if saved.sameDecision(e.Control.A, map[string]string{e.Members["a"]: "a", uuid.NewString(): "leftover"}) {
					t.Fatal("accepted an unreported split")
				}
				conflict := saved
				conflict.Decision = strings.Replace(saved.Decision, `"position":1`, `"position":2`, 1)
				if prepareCapture(e, conflict).Excluded != "different_decision" {
					t.Fatal("accepted conflicting position")
				}
				conflict = saved
				conflict.Artist = []string{otherEdition}
				if prepareCapture(e, conflict).Excluded != "different_candidates" {
					t.Fatal("accepted changed candidates")
				}
				captured := prepareCapture(e, saved)
				if captured.Excluded != "" {
					t.Fatal(captured.Excluded)
				}
				row.Control = captured.Control
				changed := changes{Recording: 1, Edition: 1, Position: 1}
				checkComparison(t, row, map[string]modeTotals{
					"A": full, "B": full, "C": {Manual: 1}, "D": full, "DWithoutScore": full,
				}, map[string]changes{
					"B>C": {Lost: 1}, "A>C": {Lost: 1}, "C>D": {Gained: 1}, "A>D": changed, "DWithoutScore>D": changed,
				})
				return
			}

			// A fills both positions before matching the remaining file on a second pass.
			firstCard := &in.Artist[0]
			firstCard.Positions = append(firstCard.Positions, other.Positions[0])
			row.Control.PositionCounts[edition] = 2
			row.Control.PositionCounts[otherEdition] = 2
			row.Control.Mixed = true
			other.Positions[1].Track.Title = "Jazz"
			in.Fallback = [][]experimentRelease{in.Artist, {other}}
			in.Artist = nil
			in.Sources = append(in.Sources, in.Sources[0], in.Sources[0])
			in.Sources[1].ID = "b"
			in.Sources[1].File.Tags = map[string][]string{"TITLE": {"Jazz"}}
			row.Control.Versions["b"] = sourceVersion{SHA256: strings.Repeat("b", 64), Version: "v2", AcceptedProbe: "probe2"}
			row.Control.A["b"] = observation{
				Selected: &assignment{Edition: otherEdition, Recording: otherRec, Medium: 2, Ordinal: 2},
				Stage:    2, Pass: 1, Apply: "none", Publish: "none",
			}
			in.Sources[2].ID = "c"
			in.Sources[2].File.Tags = map[string][]string{"TITLE": {"Blues"}}
			row.Control.Versions["c"] = sourceVersion{SHA256: strings.Repeat("c", 64), Version: "v3", AcceptedProbe: "probe3"}
			row.Control.A["c"] = observation{Selected: &assignment{Edition: edition, Recording: other.Positions[0].RecordingMBID, Medium: 2, Ordinal: 1}, Stage: 1, Apply: "done", Publish: "none"}
			row.Identification = []identification{{FileID: "a", State: "ready"}, {FileID: "b", State: "ready"}, {FileID: "c", State: "ready"}}
			partial := modeTotals{Automatic: 2, Partial: 1, Manual: 1}
			loss := changes{Lost: 1, LostFromLaterPasses: 1}
			checkComparison(t, row, map[string]modeTotals{
				"A": {Automatic: 3, Full: 1}, "B": partial, "C": partial, "D": partial, "DWithoutScore": partial,
			}, map[string]changes{"A>B": loss, "A>C": loss, "A>D": loss, "A>DWithoutScore": loss})
		})
	}
}

func checkComparison(t *testing.T, row comparison, wantModes map[string]modeTotals, wantChanges map[string]changes) {
	t.Helper()
	marshal := func(v any) *bytes.Reader {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.NewReader(data)
	}
	var out bytes.Buffer
	if code := runSeal(marshal(row.Control), &out); code != 0 {
		t.Fatalf("seal exit %d: %s", code, &out)
	}
	if err := json.Unmarshal(out.Bytes(), &row.Seal); err != nil || len(row.Seal) != 64 {
		t.Fatalf("invalid seal %q: %v", out.String(), err)
	}
	for i := range row.Identification {
		row.Identification[i].Source = row.Control.Versions[row.Identification[i].FileID]
	}
	out.Reset()
	if runFreeze(marshal(row), &out) != 0 || json.Unmarshal(out.Bytes(), &row.PreparedSeal) != nil {
		t.Fatal("freeze")
	}
	compare := func() comparisonReport {
		t.Helper()
		out.Reset()
		if code := runComparison(marshal([]comparison{row}), &out); code != 0 {
			t.Fatalf("comparison exit %d: %s", code, &out)
		}
		var got comparisonReport
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := compare()
	if got.ReplayErrors != 0 || got.Compared != 1 || got.NotComparable != 0 || got.Published != 1 {
		t.Fatalf("unexpected comparison counts: %s", &out)
	}
	for mode, want := range wantModes {
		m := got.Modes[mode]
		if m == nil || m.Automatic != want.Automatic || m.Full != want.Full || m.Partial != want.Partial || m.Manual != want.Manual {
			t.Fatalf("mode %s: got %+v, want %+v", mode, m, want)
		}
	}
	for _, pair := range []string{"A>B", "B>C", "C>D", "B>DWithoutScore", "DWithoutScore>D", "A>C", "A>D", "A>DWithoutScore"} {
		if diff := got.Changes[pair]; diff == nil || *diff != wantChanges[pair] {
			t.Fatalf("%s: got %+v, want %+v", pair, diff, wantChanges[pair])
		}
	}

	if row.Control.Mixed {
		if got.Applied != 2 || got.Fallback != 1 || got.Mixed != 1 || got.SplitAssignments != 1 || got.Changes["A>AFirstPass"].Lost != 1 || *got.Changes["AFirstPass>B"] != (changes{}) {
			t.Fatalf("unexpected split counts: %s", &out)
		}
		// A second full edition leaves one file for terminal review.
		split := row.Control
		split.A = maps.Clone(split.A)
		split.Versions = maps.Clone(split.Versions)
		split.Input.Sources = slices.Clone(split.Input.Sources)
		for _, id := range []string{"d", "e"} {
			src := split.Input.Sources[0]
			src.ID = id
			split.Input.Sources = append(split.Input.Sources, src)
			split.Versions[id] = split.Versions["a"]
		}
		track := split.Input.Fallback[1][0].Positions[0]
		other := split.A["b"]
		other.Selected = &assignment{Edition: other.Selected.Edition, Recording: track.RecordingMBID, Medium: track.Medium, Ordinal: track.Ordinal}
		split.A["d"] = other
		for pass, want := range map[int]int{0: 1, 1: 0, 2: 0} {
			split.A["e"] = observation{Pass: pass, Reason: "review", Apply: "none", Publish: "none"}
			out.Reset()
			if code := runSeal(marshal(split), &out); code != want || (code != 0 && out.Len() != 0) {
				t.Fatalf("review pass %d: seal exit %d", pass, code)
			}
		}
		// Disjoint folders allow copies on one position only without a remainder.
		row.Control.Input.Sources[2].Folders = []string{"y"}
		second := row.Control.A["c"]
		copyA := row.Control.A["a"]
		copyA.Publish = "none"
		copyA.Current = nil
		row.Control.A["c"] = copyA
		if row.Control.valid() {
			t.Fatal("incomplete split accepted")
		}
		row.Control.A["b"] = second
		if !row.Control.valid() {
			t.Fatal("disjoint copies rejected")
		}
		return
	}
	if got.Applied != 1 || got.Artist != 1 {
		t.Fatalf("unexpected artist counts: %s", &out)
	}
	excluded := func(reason string) {
		t.Helper()
		r := compare()
		if r.NotComparable != 1 || r.Excluded[reason] != 1 || r.Compared != 0 || r.ReplayErrors != 0 {
			t.Fatalf("expected exclusion %s: %s", reason, &out)
		}
		for pair, diff := range r.Changes {
			if *diff != (changes{}) {
				t.Fatalf("excluded input affected %s: %+v", pair, diff)
			}
		}
	}
	invalidID := []domain.ExternalID{{Namespace: "musicbrainz", ID: "bad"}}
	saved := row.Identification[0].Candidates
	for _, hit := range []domain.IdentificationCandidate{{Score: new(2.0)}, {RecordingIDs: invalidID}, {ReleaseIDs: invalidID}} {
		row.Identification[0].Candidates = []domain.IdentificationCandidate{hit}
		unsealed := row
		unsealed.PreparedSeal = ""
		out.Reset()
		if runFreeze(marshal(unsealed), &out) != 1 || out.Len() != 0 {
			t.Fatalf("froze invalid hit: %+v", hit)
		}
		excluded("identification_invalid")
	}
	row.Identification[0].Candidates = saved
	row.AdditionalCounts[row.Additional[0].ID] = 3
	excluded("additional_cards")
	row.AdditionalCounts[row.Additional[0].ID] = 2
	row.Lookup.Errors = 1
	row.Identification[0].State = "private-input"
	excluded("identification_invalid")
	if strings.Contains(out.String(), "private-input") {
		t.Fatal("untrusted state in aggregate")
	}
	if r := compare(); r.ExcludedCosts.Lookup.Errors != 1 || r.Lookup.Errors != 0 {
		t.Fatal("excluded expenses")
	}
	row.Lookup.Errors = 0
	row.Identification[0].State = "ready"
	row.Additional[0].Positions[0].Track.Title = "changed"
	excluded("changed_experiment")
	row.Complete = false
	excluded("incomplete_search")
	row.Complete = true
	current := row.Control.A["a"].Current
	original := *current
	current.CatalogPolicy = "changed"
	excluded("changed_control")
	*current = original
	current.MetadataEdition = "33333333-3333-4333-8333-333333333333"
	excluded("changed_control")
	*current = original
	// Keep the publication consistent with the accepted source observation.
	v := row.Control.Versions["a"]
	v.AcceptedProbe = "replacement"
	row.Control.Versions["a"] = v
	current.AcceptedProbe = v.AcceptedProbe
	excluded("changed_control")
}
