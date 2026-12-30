package matching

import (
	"math"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

func TestStableUniqueMatchingValuesKeepsFirstOccurrence(t *testing.T) {
	values := []string{"artist-b", "artist-a", "artist-b", "artist-c", "artist-a"}
	got := textnorm.StableUniqueValues(values)
	want := []string{"artist-b", "artist-a", "artist-c"}
	if len(got) != len(want) {
		t.Fatalf("values = %#v, want %#v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("values = %#v, want %#v", got, want)
		}
	}
}

func TestGoTextCanonicalizationGoldenCases(t *testing.T) {
	if got, want := textnorm.CanonicalText("A_B—İ Straße"), "a b i strasse"; got != want {
		t.Fatalf("canonical text = %q, want %q", got, want)
	}
	if got, want := textnorm.CanonicalText("Cafe\u0301"), "café"; got != want {
		t.Fatalf("decomposed NFC form = %q, want %q", got, want)
	}
	if got, want := textnorm.CanonicalText("Café"), "café"; got != want {
		t.Fatalf("composed NFC form = %q, want %q", got, want)
	}
	for _, test := range []struct {
		left, right string
		want        float64
	}{
		{"Straße", "STRASSE", 1},
		{"Москва", "Moskva", 1},
		{"!!!", "???", 0},
		{"a b", "a", 0.7666666666666667},
	} {
		factor, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{Source: []string{test.left}, Candidate: []string{test.right}})
		if err != nil {
			t.Fatal(err)
		}
		if factor.State != MatchingFactorAvailable || math.Abs(factor.Value-test.want) > 1e-12 {
			t.Errorf("Go text similarity(%q, %q) = (%q, %.15f), want available %.15f", test.left, test.right, factor.State, factor.Value, test.want)
		}
	}
}

func TestMatchingTextAvailabilityAndUTF8Validation(t *testing.T) {
	blank, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{
		Source: []string{"\t\n\v\f\r"}, Candidate: []string{"Track"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if blank.State != MatchingFactorMissing {
		t.Fatalf("whitespace-only source state = %q, want missing", blank.State)
	}
	punctuation, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{
		Source: []string{"!!!"}, Candidate: []string{"???"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if punctuation.State != MatchingFactorAvailable || punctuation.Value != 0 {
		t.Fatalf("punctuation factor = (%q, %v), want available zero", punctuation.State, punctuation.Value)
	}
	mixed, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{
		Source: []string{" \t ", "Title", "Title"}, Candidate: []string{"Title"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mixed.State != MatchingFactorAvailable || mixed.Value != 1 || len(mixed.SourceRaw) != 3 ||
		mixed.SourceRaw[1] != "Title" || mixed.SourceRaw[2] != "Title" {
		t.Fatalf("mixed blank/nonblank values = %+v, want exact match preserving raw values", mixed)
	}
	invalid, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{
		Source: []string{string([]byte{0xff})}, Candidate: []string{"Track"},
	})
	if err == nil || invalid.State != "" {
		t.Fatalf("invalid UTF-8 factor = (%+v, %v), want an error", invalid, err)
	}
}

func TestRapidFuzzCoveragePenalty(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        float64
	}{
		{"fuzzy was a bear", "bear a was fuzzy", 1},
		{"alpha alpha beta", "alpha beta", 0.8583333333333333},
		{"a b", "a", 0.7666666666666667},
		{"alpha\u2003beta", "beta alpha", 1},
	} {
		got, err := softTokenSimilarity(tc.left, tc.right)
		if err != nil || math.Abs(got-tc.want) > 1e-12 {
			t.Errorf("similarity(%q, %q) = %v, %v, want %v", tc.left, tc.right, got, err, tc.want)
		}
	}
}

func TestDurationScoringGoldenFixturesAndGrossMismatchClamp(t *testing.T) {
	for _, test := range []struct {
		expected, actual, want float64
	}{
		{276, 276, 1.0},
		{278, 276, 0.783},
		{281, 276, 0.505},
		{291, 276, -0.029},
		{552, 276, -1.0},
		{1104, 276, -2.0},
		{3496, 276, -3.663},
	} {
		got, available := DurationSimilarity(&test.expected, &test.actual)
		if !available || math.Abs(got-test.want) > 0.001 {
			t.Errorf("DurationSimilarity(%v, %v) = (%v, %v), want (%v, true)", test.expected, test.actual, got, available, test.want)
		}
	}
	file := ExperimentFile{Duration: new(3496.0), Tags: map[string][]string{"ARTIST": {"Artist"}}}
	gross, err := ScoreTrack(file, ExperimentTrack{Credits: []domain.ArtistCredit{{Name: "Artist"}}, Duration: new(276.0)}, nil)
	if err != nil || gross.Value != 0 || gross.Weight != 6 {
		t.Fatalf("gross mismatch = %+v, %v", gross, err)
	}
	for _, invalid := range []float64{-1, 1.1, math.NaN(), math.Inf(1)} {
		if _, err := ScoreTrack(file, ExperimentTrack{AcoustID: &invalid}, nil); err == nil {
			t.Fatalf("accepted invalid AcoustID %g", invalid)
		}
	}
}

func TestLegacyDurationRoundingMatchesPythonTiesToEven(t *testing.T) {
	for _, test := range []struct{ input, want float64 }{{2.5, 2}, {3.5, 4}, {4.49, 4}} {
		got, ok := LegacyDurationSeconds(&test.input)
		if !ok || got != test.want {
			t.Errorf("LegacyDurationSeconds(%v) = (%v, %v), want (%v, true)", test.input, got, ok, test.want)
		}
	}
}

type scoringArtist struct {
	domain.Artist
	name string
}

func (a scoringArtist) Name() string { return a.name }

func scoringCredits() []domain.ArtistCredit {
	return []domain.ArtistCredit{
		{Name: "Slim", JoinPhrase: " feat. ", Artist: scoringArtist{name: "Eminem"}},
		{Name: "Rihanna", Artist: scoringArtist{name: "Rihanna"}},
	}
}

func checkExperimentScore(t *testing.T, got ExperimentScore, err error, weight int, value float64) {
	t.Helper()
	if err != nil || got.Weight != weight || math.IsNaN(got.Value) || math.Abs(got.Value-value) > 1e-10 {
		t.Errorf("got %+v, %v; want weight %d, value %g", got, err, weight, value)
	}
}

func TestExperimentTrack(t *testing.T) {
	// Title and artist each match 7 of 10 characters. With three equal
	// weights, moving AcoustID by three ULPs moves the mean by one.
	source := ExperimentFile{Tags: map[string][]string{"TITLE": {"abcdefghij"}, "ARTIST": {"abcdefghij"}}}
	candidate := ExperimentTrack{Title: "abcdefgxyz", Credits: []domain.ArtistCredit{{Name: "abcdefgxyz"}}}
	for _, want := range []float64{math.Nextafter(TrialThreshold, 0), TrialThreshold, math.Nextafter(TrialThreshold, 1)} {
		candidate.AcoustID = new(TrialThreshold + 3*(want-TrialThreshold))
		got, err := ScoreTrack(source, candidate, nil)
		if err != nil || got != (ExperimentScore{Value: want, Weight: 12}) {
			t.Errorf("scoreTrack with AcoustID %g = %+v, %v, want %g with weight 12", *candidate.AcoustID, got, err, want)
		}
	}

	file := ExperimentFile{Filename: "03 Song.flac", Duration: new(100.5), Tags: map[string][]string{
		"TITLE": {""}, "MUSICBRAINZ_TRACKID": {"11111111-1111-4111-8111-111111111111"},
	}}
	check := func(track ExperimentTrack, weight int, value float64) {
		t.Helper()
		got, err := ScoreTrack(file, track, nil)
		checkExperimentScore(t, got, err, weight, value)
	}
	check(ExperimentTrack{Number: new(3)}, 0, 0)
	check(ExperimentTrack{Title: "03 Song"}, 4, 1)
	if title := file.Tags["TITLE"]; len(title) != 1 || title[0] != "" {
		t.Fatal("filename fallback changed TITLE")
	}
	delete(file.Tags, "TITLE")
	check(ExperimentTrack{Title: "03 Song", RecordingDuration: new(199.5)}, 6, 2.0/6)
	check(ExperimentTrack{AcoustID: new(0.0), Duration: new(0.0)}, 4, 0)
	check(ExperimentTrack{RecordingDuration: file.Duration}, 2, 1)
	for _, length := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		check(ExperimentTrack{Duration: &length, RecordingDuration: file.Duration}, 0, 0)
	}

	file.Tags["TITLE"] = []string{"SONG!"}
	file.Tags["ARTIST"] = []string{"Slim feat. Rihanna"}
	file.Tags["TRACKNUMBER"] = []string{"3/12"}
	file.Tags["DISCNUMBER"] = []string{"1/2"}
	track := ExperimentTrack{
		Title: "Song", Credits: scoringCredits(), AcoustID: new(0.25),
		Duration: new(99.5), RecordingDuration: new(200.0), Number: new(3), Disc: new(2),
	}
	check(track, 17, (4+4+1+2+2+0)/17.0)
	file.Tags["ARTIST"] = []string{"Eminem; Rihanna"}
	check(ExperimentTrack{Credits: track.Credits}, 4, 1)
	file.Tags["ALBUMARTIST"] = []string{"Other"}
	check(ExperimentTrack{Credits: []domain.ArtistCredit{{Name: "Various Artists"}}}, 0, 0)
	track.Credits[0].Artist = nil
	track.Credits[0].EmbeddedName = "Eminem"
	check(ExperimentTrack{Credits: track.Credits}, 4, 1)
}

func TestExperimentAlbum(t *testing.T) {
	t.Run("catalog", checkTrialCatalog)
	first := map[string][]string{
		"ARTIST": {"Slim feat. Rihanna"}, "MUSICBRAINZ_ALBUMID": {"22222222-2222-4222-8222-222222222222"},
	}
	files := []albumFile{{File: ExperimentFile{Tags: first}, Position: new(0), TrackTotal: new(12)}}
	check := func(album ExperimentAlbum, weight int, value float64) {
		t.Helper()
		got, err := scoreAlbum(files, album)
		checkExperimentScore(t, got, err, weight, value)
	}
	album := ExperimentAlbum{Title: "Home", Credits: scoringCredits(), Year: new(2020), DiscTotal: new(2)}
	check(album, 4, 1)
	first["TRACKNUMBER"], first["DISCNUMBER"] = []string{"3/12"}, []string{"1/2"}
	check(album, 6, 1)
	first["TRACKTOTAL"], first["DISCTOTAL"] = []string{"11"}, []string{"3"}
	check(album, 6, 4.0/6)

	first["ARTIST"], first["ALBUMARTIST"] = []string{"Other"}, []string{"Slim feat. Rihanna"}
	check(album, 6, 4.0/6)
	first["ALBUM"], first["DATE"] = []string{"Home"}, []string{"2020-05-01"}
	first["ALBUMARTIST"] = []string{"Eminem; Rihanna"}
	files = append(files,
		albumFile{Position: new(0), File: ExperimentFile{Tags: map[string][]string{"DATE": {"2019"}}}},
		albumFile{File: ExperimentFile{Tags: map[string][]string{"DATE": {"2020"}, "TRACKTOTAL": {"12"}}}},
		albumFile{File: ExperimentFile{Tags: map[string][]string{"DATE": {"2019"}}}},
		albumFile{File: ExperimentFile{Tags: map[string][]string{"DATE": {"2019"}}}},
	)
	album.Mean, album.Coverage = new(0.75), new(0.5)
	check(album, 23, (6+4+4+2+(0.5+1+0+0)/4)/23)
	files[0].TrackTotal = nil // medium unknown for this release
	va := ExperimentAlbum{Credits: []domain.ArtistCredit{{Name: "Various Artists"}}}
	check(va, 0, 0)
	files[1].File.Tags["ALBUMARTIST"] = []string{"Various Artists"}
	check(va, 0, 0)
}
