package service

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

const matchingAudioProbe = `{"format":{"duration":"180"},"streams":[{"codec_type":"audio"}]}`

func TestBuildLayoutMatchingInputsSeparatesCompilationAndTrackCredits(t *testing.T) {
	analysisID := uuid.New()
	captures := []persistence.IncomingGroupingCapture{{
		VariantID: &domain.MediaVariantID{1}, CaptureAnalysisID: &analysisID, Ready: true, ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"),
		Tags: json.RawMessage(`{"ALBUM":["Compilation"],"ALBUMARTIST":["Various Artists"],"ARTIST":["Performer"],"TITLE":["Song"]}`),
	}}
	snapshot := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{
		ProviderKey: "compilation", Name: "Compilation",
		Credits: []catalogdb.MatchingReleaseCredit{{Name: "Various Artists"}},
		Tracks: []catalogdb.MatchingReleaseTrack{{
			RecordingTitle: "Song", RecordingArtists: []string{"Performer"},
		}},
	}}}
	pairs, err := BuildLayoutMatchingInputs(captures, snapshot, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 {
		t.Fatalf("expected one file to position pair, got %d", len(pairs))
	}
	pair := pairs[0]
	releaseArtist := matchingFactor(pair.AssignmentScore.Factors, matching.MatchingReleaseArtist)
	trackArtist := matchingFactor(pair.AssignmentScore.Factors, matching.MatchingRecordingArtist)
	if matchingFactor(pair.ReleaseScore.Factors, matching.MatchingReleaseArtist).State != matching.MatchingFactorMissing ||
		releaseArtist.State != matching.MatchingFactorMissing || trackArtist.State != matching.MatchingFactorAvailable ||
		trackArtist.Value != 1 || pair.AssignmentScore.Confidence < 0.70 {
		t.Fatalf("unexpected compilation evidence: %+v / %+v", releaseArtist, trackArtist)
	}
}

func TestBuildMatchingInputsMapsSavedEvidence(t *testing.T) {
	fileID, analysisID := domain.MediaVariantID{1}, uuid.New()
	captures := []persistence.IncomingGroupingCapture{{
		VariantID: &fileID, WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(),
		CaptureAnalysisID: &analysisID, Ready: true, RelativePath: "disc/track.flac",
		ConfiguredPath: "/music", InventoryPath: "/music", Mtime: time.Unix(1, 0),
		Tags:        json.RawMessage(`{"ALBUM":["Album","Album"],"ARTIST":["Artist"],"TRACKNUMBER":["2/12"],"DISCNUMBER":["01/02"],"MUSICBRAINZ_ALBUMID":["bad","also-bad"],"RELEASECOUNTRY":["ZZ"]}`),
		ProbeResult: json.RawMessage(`{"format":{"duration":"12.5"},"streams":[{"codec_type":"audio","duration":"12.5"}]}`),
	}}
	snapshot := persistence.ProviderMatchingSnapshot{
		Releases: []catalogdb.MatchingRelease{{ProviderKey: "release", Name: "Album", Credits: []catalogdb.MatchingReleaseCredit{
			{Position: 0, Name: "Artist"}, {Position: 1, Name: "Artist"},
		}, Tracks: []catalogdb.MatchingReleaseTrack{{Medium: 0, Position: 0, DisplayedNumber: "A1", RecordingProviderKey: "recording", RecordingTitle: "Song", ReleaseLengthMS: int64Pointer(13500)}}}},
		SearchScores: map[string]map[string]persistence.MatchingSearchScore{
			"file-release-query":   {"release": {Value: 80, Present: true}},
			"file-recording-query": {"recording": {Value: 60, Present: true}},
		},
	}
	// The same source can be scored after its work and location disappear.
	release := snapshot.Releases[0]
	release.Tracks[0].ID = uuid.New()
	provider := persistence.PublicationProviderTagContext{Release: release, Position: release.Tracks[0]}
	for _, probe := range []string{
		`{}`, `{"format":{"duration":"12"},"streams":[{"codec_type":"audio"},{"codec_type":"audio"}]}`, `{"format":{"duration":"12"},"streams":[{"codec_type":"video"}]}`,
		`{"format":{"duration":"0"},"streams":[{"codec_type":"audio"}]}`, string(captures[0].ProbeResult),
	} {
		incomplete := captures[0]
		incomplete.ProbeResult = json.RawMessage(probe)
		if probe != string(captures[0].ProbeResult) {
			incomplete.Fingerprint = new("fp")
		}
		if edges, err := BuildLayoutMatchingInputs([]persistence.IncomingGroupingCapture{incomplete}, snapshot, nil, nil); err != nil || len(edges) != 0 {
			t.Fatalf("incomplete audio %s produced %d edges, %v", probe, len(edges), err)
		}
	}
	captures[0].Fingerprint = new("fp")
	live := captures[0]
	live.MediaVariantID = &fileID
	before, err := ScorePublicationMatchingCapture(live, provider)
	if err != nil || before == nil || *before <= 0 {
		t.Fatalf("live publication confidence = %v, %v", before, err)
	}
	retained := persistence.IncomingGroupingCapture{
		VariantID: &fileID, MediaVariantID: &fileID, CaptureAnalysisID: &analysisID, Ready: true,
		Tags: live.Tags, ProbeResult: live.ProbeResult,
	}
	after, err := ScorePublicationMatchingCapture(retained, provider)
	if err != nil || after == nil || *after != *before {
		t.Fatalf("retained publication confidence = %v, %v, want %v", after, err, *before)
	}
	inputs, err := buildMatchingInputs(captures, snapshot, matchingScoringOptions{searchKeys: map[domain.MediaVariantID]MatchingSearchKeys{fileID: {Release: "file-release-query", Recording: "file-recording-query"}}, recordingArtists: map[string][]string{"recording": {"Recording Artist"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 1 {
		t.Fatalf("got %d inputs, want one", len(inputs))
	}
	input := inputs[0]
	if input.FileID != fileID || input.CaptureAnalysisID != analysisID || input.ReleaseID != "release" || input.RecordingID != "recording" {
		t.Fatalf("unexpected input identity: %+v", input)
	}
	if got := input.AssignmentInput.ReleaseTitle.Source; len(got) != 2 || got[0] != "Album" || got[1] != "Album" {
		t.Fatalf("raw source multiplicity/order was not preserved: %#v", got)
	}
	if got := input.AssignmentInput.ReleaseArtist.Source; len(got) != 1 || got[0] != "Artist" {
		t.Fatalf("album artist did not fall back to artist: %#v", got)
	}
	if got := input.AssignmentInput.ReleaseArtist.Candidate; len(got) != 2 {
		t.Fatalf("provider credits were not preserved in order/repetition: %#v", got)
	}
	if got := input.AssignmentInput.RecordingArtist.Source; len(got) != 1 || got[0] != "Artist" {
		t.Fatalf("recording artist must use source ARTIST: %#v", got)
	}
	if got := input.AssignmentInput.RecordingArtist.Candidate; len(got) != 1 || got[0] != "Recording Artist" {
		t.Fatalf("recording artist must use recording credits: %#v", got)
	}
	if input.ReleaseScoreInput.Profile != matching.ReleaseMatchingProfile || input.ReleaseScore.Profile != matching.ReleaseMatchingProfile {
		t.Fatalf("release score did not use release profile: %+v / %+v", input.ReleaseScoreInput, input.ReleaseScore)
	}
	if input.AssignmentInput.Profile != matching.RecordingReleaseMatchingProfile || input.AssignmentScore.Profile != matching.RecordingReleaseMatchingProfile {
		t.Fatalf("assignment score did not use combined profile: %+v / %+v", input.AssignmentInput, input.AssignmentScore)
	}
	if input.ReleaseScoreInput.ReleaseMusicBrainzScore == nil || *input.ReleaseScoreInput.ReleaseMusicBrainzScore != 80 || input.AssignmentInput.RecordingMusicBrainzScore == nil || *input.AssignmentInput.RecordingMusicBrainzScore != 60 {
		t.Fatalf("file-scoped provider scores missing: %+v / %+v", input.ReleaseScoreInput, input.AssignmentInput)
	}
	if input.AssignmentInput.Evidence.ReleaseMBID != "" {
		t.Fatalf("invalid/multiple source MBIDs were selected: %+v", input.AssignmentInput.Evidence)
	}
	if input.AssignmentInput.TrackNumber == nil || *input.AssignmentInput.TrackNumber != 2 ||
		input.AssignmentInput.TrackTotal == nil || *input.AssignmentInput.TrackTotal != 12 ||
		input.AssignmentInput.DiscNumber == nil || *input.AssignmentInput.DiscNumber != 1 ||
		input.AssignmentInput.DiscTotal == nil || *input.AssignmentInput.DiscTotal != 2 ||
		input.AssignmentInput.CandidateTrack == nil || *input.AssignmentInput.CandidateTrack != 1 {
		t.Fatalf("track position projection incorrect: %+v", input.AssignmentInput)
	}
	number, total := matching.PositionAndTotal([]string{"4/3", "2/3/4", "01 / 02"}, []string{"3"})
	if number == nil || *number != 1 || total == nil || *total != 3 {
		t.Fatal("invalid compound positions must be skipped and explicit totals preserved")
	}
	if len(input.Diagnostics) != 1 || input.Diagnostics[0].Code != "invalid_release_mbid" {
		t.Fatalf("invalid MBIDs should remain diagnostic-only: %#v", input.Diagnostics)
	}
	if input.ReleaseScoreInput.ReleaseExpectedDurationSeconds == nil || *input.ReleaseScoreInput.ReleaseExpectedDurationSeconds != 12.5 || input.AssignmentInput.RecordingExpectedDurationSeconds == nil || *input.AssignmentInput.RecordingExpectedDurationSeconds != 12.5 {
		t.Fatalf("saved ffprobe duration missing: %+v / %+v", input.ReleaseScoreInput.ReleaseExpectedDurationSeconds, input.AssignmentInput.RecordingExpectedDurationSeconds)
	}
	if input.AssignmentInput.ReleaseExpectedDurationSeconds == input.AssignmentInput.RecordingExpectedDurationSeconds {
		t.Fatal("release and recording duration inputs should be independently projected")
	}
	if input.ReleaseScoreInput.ReleaseActualDurationSeconds == nil || *input.ReleaseScoreInput.ReleaseActualDurationSeconds != 13.5 ||
		input.AssignmentInput.ReleaseActualDurationSeconds == nil || *input.AssignmentInput.ReleaseActualDurationSeconds != 13.5 {
		t.Fatalf("release actual duration missing or incorrect: %v / %v", input.ReleaseScoreInput.ReleaseActualDurationSeconds, input.AssignmentInput.ReleaseActualDurationSeconds)
	}
	if matchingFactor(input.ReleaseScore.Factors, matching.MatchingReleaseDuration).State != matching.MatchingFactorAvailable ||
		matchingFactor(input.AssignmentScore.Factors, matching.MatchingReleaseDuration).State != matching.MatchingFactorAvailable ||
		matchingFactor(input.AssignmentScore.Factors, matching.MatchingRecordingDuration).State != matching.MatchingFactorMissing {
		t.Fatal("release track and recording duration evidence were not scored independently")
	}
	for _, factor := range []matching.MatchingFactor{
		matchingFactor(input.ReleaseScore.Factors, matching.MatchingReleaseDuration),
		matchingFactor(input.AssignmentScore.Factors, matching.MatchingReleaseDuration),
	} {
		if factor.SourceNormalized != "12" || factor.CandidateNormalized != "14" {
			t.Fatalf("release track duration did not use ties-to-even seconds: %+v", factor)
		}
	}
	acoustIDFactor := matchingFactor(input.AssignmentScore.Factors, matching.MatchingAcoustID)
	if acoustIDFactor.State != matching.MatchingFactorMissing {
		t.Fatal("absent AcoustID evidence should remain missing")
	}
	if acoustIDFactor.Weight != 4 || input.AssignmentScore.TotalWeight != 21 {
		t.Fatalf("missing AcoustID should not enter the score denominator: factor=%+v weight=%d", acoustIDFactor, input.AssignmentScore.TotalWeight)
	}
	if factorsContainRecordingEvidence(input.ReleaseScore) {
		t.Fatal("release score contains recording-only evidence")
	}
	if input.AssignmentInput.ReleaseMusicBrainzScore != nil {
		*input.AssignmentInput.ReleaseMusicBrainzScore = 0
	}
	if got := snapshot.SearchScores["file-release-query"]["release"].Value; got != 80 {
		t.Fatalf("mapping mutated provider snapshot: %v", got)
	}
}

func TestBuildMatchingInputsUsesRecordingProjectionForAssignment(t *testing.T) {
	fileID, analysisID := domain.MediaVariantID{1}, uuid.New()
	capture := persistence.IncomingGroupingCapture{
		VariantID: &fileID, WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(), CaptureAnalysisID: &analysisID,
		Ready: true, RelativePath: "track.flac", ConfiguredPath: "/music", InventoryPath: "/music", Mtime: time.Unix(1, 0),
		Tags: json.RawMessage(`{"ARTIST":["Recording Artist"],"TITLE":["Song"]}`), Fingerprint: new("fp"), ProbeResult: json.RawMessage(`{"format":{"duration":"200"},"streams":[{"codec_type":"audio","duration":"200"}]}`),
	}
	snapshot := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{
		ProviderKey: "release", Name: "Album", Credits: []catalogdb.MatchingReleaseCredit{{Name: "Release Artist"}},
		Tracks: []catalogdb.MatchingReleaseTrack{{RecordingProviderKey: "recording", RecordingTitle: "Song", RecordingArtists: []string{"Recording Artist", "Recording Artist"}, RecordingLengthMS: int64Pointer(123000)}},
	}}}
	inputs, err := buildMatchingInputs([]persistence.IncomingGroupingCapture{capture}, snapshot, matchingScoringOptions{recordingArtists: map[string][]string{"recording": {"Stale caller artist"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 1 {
		t.Fatalf("got %d inputs, want one", len(inputs))
	}
	input := inputs[0].AssignmentInput
	if got := input.RecordingArtist.Candidate; len(got) != 2 || got[0] != "Recording Artist" || got[1] != "Recording Artist" {
		t.Fatalf("recording artist projection = %#v", got)
	}
	if got := input.ReleaseArtist.Candidate; len(got) != 1 || got[0] != "Release Artist" {
		t.Fatalf("release artist projection changed: %#v", got)
	}
	if input.RecordingExpectedDurationSeconds == nil || *input.RecordingExpectedDurationSeconds != 200 || input.RecordingActualDurationSeconds == nil || *input.RecordingActualDurationSeconds != 123 || input.ReleaseExpectedDurationSeconds == nil || *input.ReleaseExpectedDurationSeconds != 200 || input.ReleaseActualDurationSeconds != nil {
		t.Fatalf("release/recording durations = %v / %v", input.ReleaseExpectedDurationSeconds, input.RecordingExpectedDurationSeconds)
	}
	if matchingFactor(inputs[0].AssignmentScore.Factors, matching.MatchingReleaseDuration).State != matching.MatchingFactorMissing || matchingFactor(inputs[0].AssignmentScore.Factors, matching.MatchingRecordingDuration).State != matching.MatchingFactorAvailable {
		t.Fatal("release and recording durations were not scored from their distinct evidence")
	}
}

func int64Pointer(value int64) *int64 { return &value }

func TestBuildMatchingInputsKeepsSearchScoresFileScopedAndOptional(t *testing.T) {
	fileOne, fileTwo := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	analysisOne, analysisTwo := uuid.New(), uuid.New()
	capture := func(file domain.MediaVariantID, analysis uuid.UUID, path string) persistence.IncomingGroupingCapture {
		return persistence.IncomingGroupingCapture{VariantID: &file, WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(), CaptureAnalysisID: &analysis, Ready: true, RelativePath: path, ConfiguredPath: "/music", InventoryPath: "/music", Mtime: time.Unix(1, 0), Tags: json.RawMessage(`{"TITLE":["Song"],"ARTIST":["Artist"]}`), Fingerprint: new("fp"), ProbeResult: json.RawMessage(matchingAudioProbe)}
	}
	snapshot := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{ProviderKey: "r", Name: "Album", Tracks: []catalogdb.MatchingReleaseTrack{{Position: 1, Medium: 0, RecordingProviderKey: "rec", RecordingTitle: "Song"}}}}, SearchScores: map[string]map[string]persistence.MatchingSearchScore{"query-one": {"r": {Value: 95, Present: true}}}}
	inputs, err := buildMatchingInputs([]persistence.IncomingGroupingCapture{capture(fileOne, analysisOne, "one.flac"), capture(fileTwo, analysisTwo, "two.flac")}, snapshot, matchingScoringOptions{searchKeys: map[domain.MediaVariantID]MatchingSearchKeys{fileOne: {Release: "query-one"}, fileTwo: {Release: "query-two"}}, acoustIDScores: map[MatchingAcoustIDKey]float64{{FileID: fileTwo, RecordingID: "rec"}: .75}})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 2 {
		t.Fatalf("got %d inputs, want two", len(inputs))
	}
	byFile := map[domain.MediaVariantID]matching.MatchingScoreInput{inputs[0].FileID: inputs[0].AssignmentInput, inputs[1].FileID: inputs[1].AssignmentInput}
	if score := byFile[fileOne].ReleaseMusicBrainzScore; score == nil || *score != 95 {
		t.Fatalf("file one's query score absent: %v", score)
	}
	if score := byFile[fileTwo].ReleaseMusicBrainzScore; score != nil {
		t.Fatalf("score leaked across files: %v", *score)
	}
	if score := byFile[fileTwo].AcoustIDScore; score == nil || *score != .75 {
		t.Fatalf("optional saved AcoustID evidence lost: %v", score)
	}
	if byFile[fileOne].AcoustIDScore != nil {
		t.Fatalf("missing AcoustID evidence should remain absent")
	}
	for _, input := range inputs {
		if input.FileID == fileOne && matchingFactor(input.AssignmentScore.Factors, matching.MatchingAcoustID).State != matching.MatchingFactorMissing {
			t.Fatal("absent AcoustID score should not be projected as available")
		}
	}
	if len(inputs[0].AssignmentInput.RecordingArtist.Candidate) != 0 || matchingFactor(inputs[0].AssignmentScore.Factors, matching.MatchingRecordingArtist).State != matching.MatchingFactorMissing {
		t.Fatal("missing recording credits must not be replaced with release artists")
	}
}

func TestBuildMatchingInputsSeparatesReleaseWinnerFromAssignmentWinner(t *testing.T) {
	fileID, analysisID := domain.MediaVariantID{1}, uuid.New()
	capture := persistence.IncomingGroupingCapture{
		VariantID: &fileID, WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(),
		CaptureAnalysisID: &analysisID, Ready: true, RelativePath: "song.flac", ConfiguredPath: "/music", InventoryPath: "/music",
		Mtime: time.Unix(1, 0), Tags: json.RawMessage(`{"ALBUM":["юность в стиле панк (baby punk version)"],"TITLE":["Song"],"ARTIST":["Artist"],"MUSICBRAINZ_TRACKID":["11111111-1111-4111-8111-111111111111","22222222-2222-4222-8222-222222222222"]}`), Fingerprint: new("fp"), ProbeResult: json.RawMessage(matchingAudioProbe),
	}
	snapshot := persistence.ProviderMatchingSnapshot{
		Releases: []catalogdb.MatchingRelease{
			{ProviderKey: "release-exact", Name: "юность в стиле панк",
				Fields:        json.RawMessage(`{"title":"юность в стиле панк","disambiguation":" baby punk version "}`),
				FieldEvidence: map[string]catalogdb.FieldEvidence{"title": {}, "disambiguation": {}}, Credits: []catalogdb.MatchingReleaseCredit{{Name: "Artist"}}, Tracks: []catalogdb.MatchingReleaseTrack{{Medium: 0, Position: 0, RecordingProviderKey: "recording-wrong", RecordingTitle: "Wrong"}}},
			{ProviderKey: "release-assignment", Name: "Elsewhere", Credits: []catalogdb.MatchingReleaseCredit{{Name: "Artist"}}, Tracks: []catalogdb.MatchingReleaseTrack{{Medium: 0, Position: 0, RecordingProviderKey: "recording-exact", RecordingTitle: "Song"}}},
		},
		SearchScores: map[string]map[string]persistence.MatchingSearchScore{
			"release-search":   {"release-exact": {Value: 0, Present: true}, "release-assignment": {Value: 100, Present: true}},
			"recording-search": {"recording-wrong": {Value: 0, Present: true}, "recording-exact": {Value: 100, Present: true}},
		},
	}
	inputs, err := buildMatchingInputs([]persistence.IncomingGroupingCapture{capture}, snapshot, matchingScoringOptions{searchKeys: map[domain.MediaVariantID]MatchingSearchKeys{fileID: {Release: "release-search", Recording: "recording-search"}}, acoustIDScores: map[MatchingAcoustIDKey]float64{
		{FileID: fileID, RecordingID: "recording-wrong"}: 0.1,
		{FileID: fileID, RecordingID: "recording-exact"}: 0.95,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 2 {
		t.Fatalf("got %d candidate edges, want two", len(inputs))
	}
	byRelease := map[string]MatchingInput{inputs[0].ReleaseID: inputs[0], inputs[1].ReleaseID: inputs[1]}
	for _, score := range []matching.MatchingScore{byRelease["release-exact"].ReleaseScore, byRelease["release-exact"].AssignmentScore} {
		if got := matchingFactor(score.Factors, matching.MatchingReleaseTitle); got.Value != 1 {
			t.Fatalf("full edition title factor = %+v", got)
		}
	}
	if byRelease["release-exact"].ReleaseScore.Confidence <= byRelease["release-assignment"].ReleaseScore.Confidence {
		t.Fatalf("release profile did not prefer exact release: exact=%v other=%v", byRelease["release-exact"].ReleaseScore.Confidence, byRelease["release-assignment"].ReleaseScore.Confidence)
	}
	if byRelease["release-assignment"].AssignmentScore.Confidence <= byRelease["release-exact"].AssignmentScore.Confidence {
		t.Fatalf("combined assignment profile did not prefer track edge: exact=%v other=%v", byRelease["release-assignment"].AssignmentScore.Confidence, byRelease["release-exact"].AssignmentScore.Confidence)
	}
	if got := byRelease["release-assignment"].AssignmentInput.AcoustIDScore; got == nil || *got != 0.95 {
		t.Fatalf("AcoustID score for the matched recording was not selected: %v", got)
	}
	if got := byRelease["release-exact"].AssignmentInput.AcoustIDScore; got == nil || *got != 0.1 {
		t.Fatalf("AcoustID score leaked from a different recording: %v", got)
	}
	if got := byRelease["release-assignment"].SourceRecordingMBIDs; len(got) != 2 || got[0] != "11111111-1111-4111-8111-111111111111" || got[1] != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("valid source recording MBIDs were not retained: %#v", got)
	}
	if byRelease["release-assignment"].AssignmentInput.Evidence.RecordingMBID != "" {
		t.Fatalf("multiple source recording MBIDs should not select an arbitrary one: %+v", byRelease["release-assignment"].AssignmentInput.Evidence)
	}
}

func matchingFactor(factors []matching.MatchingFactor, component matching.MatchingComponent) matching.MatchingFactor {
	for _, factor := range factors {
		if factor.Component == component {
			return factor
		}
	}
	return matching.MatchingFactor{}
}

func factorsContainRecordingEvidence(score matching.MatchingScore) bool {
	for _, factor := range score.Factors {
		switch factor.Component {
		case matching.MatchingRecordingArtist, matching.MatchingRecordingTitle, matching.MatchingRecordingDuration, matching.MatchingRecordingMusicBrainz, matching.MatchingAcoustID:
			return true
		}
	}
	return false
}

func TestMatchingSourceArtistFields(t *testing.T) {
	album := []string{"Band", "Guest"}
	track := []string{"Singer", "Duo & Trio"}
	for _, tc := range []struct {
		albumTag, trackTag, release, recording []string
	}{
		{album, track, album, track},
		{[]string{" ", ""}, track, track, track},
		{album, []string{"", "\t"}, album, album},
		{[]string{" Various ARTISTS "}, []string{"Singer", "Various Artists", "", "Duo & Trio"}, track, track},
		{nil, []string{"Various Artists"}, nil, nil},
	} {
		fields := catalog.SourceFields(map[string][]string{"ALBUMARTIST": tc.albumTag, "ARTIST": tc.trackTag})
		if !slices.Equal(fields["album_artist"], tc.release) || !slices.Equal(fields["artist"], tc.recording) {
			t.Errorf("album %q, track %q: got %v, want %q / %q", tc.albumTag, tc.trackTag, fields, tc.release, tc.recording)
		}
	}
}

func TestBuildMatchingInputsDoesNotInventTotalsForIncompleteTracks(t *testing.T) {
	fileID, analysisID := domain.MediaVariantID{1}, uuid.New()
	capture := persistence.IncomingGroupingCapture{
		VariantID: &fileID, WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(), CaptureAnalysisID: &analysisID,
		Ready: true, RelativePath: "track.flac", ConfiguredPath: "/music", InventoryPath: "/music", Mtime: time.Unix(1, 0),
		Tags: json.RawMessage(`{"ALBUM":["Album"],"ARTIST":["Artist"]}`), Fingerprint: new("fp"), ProbeResult: json.RawMessage(matchingAudioProbe),
	}
	track := catalogdb.MatchingReleaseTrack{Medium: 0, Position: 0, RecordingProviderKey: "recording", RecordingTitle: "Song"}
	for _, complete := range []bool{false, true} {
		snapshot := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{ProviderKey: "release", Name: "Album", Complete: complete, Tracks: []catalogdb.MatchingReleaseTrack{track}}}}
		inputs, err := buildMatchingInputs([]persistence.IncomingGroupingCapture{capture}, snapshot, matchingScoringOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(inputs) != 1 {
			t.Fatalf("got %d inputs, want one", len(inputs))
		}
		got := inputs[0].AssignmentInput
		if complete {
			if got.CandidateTrackTotal == nil || *got.CandidateTrackTotal != 1 || got.CandidateDiscTotal == nil || *got.CandidateDiscTotal != 1 {
				t.Fatalf("complete track collection totals missing: %+v", got)
			}
		} else if got.CandidateTrackTotal != nil || got.CandidateDiscTotal != nil {
			t.Fatalf("partial track graph fabricated totals: %+v", got)
		}
	}
}
