package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"go.senan.xyz/taglib"
)

func TestPublicationSimplePreparationManualLyricsNativeFLAC(t *testing.T) {
	ctx := context.Background()
	fixture := makeRewriteFixture(t)
	if err := os.Remove(filepath.Join(fixture.output, "current.mp3")); err != nil {
		t.Fatal(err)
	}
	inputPath := filepath.Join(fixture.output, "current.flac")
	contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	contents, err = flacFixtureWithoutPictures(contents)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(ctx, inputPath, map[string][]string{"TITLE": {"Track"}, "ARTIST": {"Artist"}}, nil); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	digest := sha256.Sum256(original)
	input := fixture.input.Clone()
	input.Rewrite.RelativePath = "current.flac"
	input.Rewrite.Ownership = persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(digest[:])}
	input.Version = persistence.PublicationInputsVersion
	input.QualityPolicyVersion = publication.QualityPolicyVersion
	input.Format = publication.AudioFormatSource
	lossless := true
	input.Rewrite.AudioFacts = persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Container: "flac", SupportedSourceContainer: true}
	lyrics := "[ar:Artist]\r\n[00:01.00]Words\r\n"
	input.ManualLyrics = &persistence.PublicationManualLyricsInput{State: "value", Value: lyrics, ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration}
	input.DesiredTags = map[string][]string{"TITLE": {"Track"}, "ARTIST": {"Artist"}}
	_, input.Tools, _ = pinnedToolFixture(t, true)
	outputPath := filepath.Join(publicationValidationTempDir(t), "candidate.flac")
	validator := RealPublicationStageValidator{
		Tools: publicationValidatorTools{}, MetadataReader: metadata.Reader{},
		Probe: func(context.Context, string, sourcefs.RegularFile, publication.AudioContainer) ([]byte, error) {
			return []byte(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"sample_rate":"44100"}]}`), nil
		},
	}
	prepared, err := (PublicationSimplePreparation{
		Commands: simplePreparationUnexpectedCommand{}, Metadata: metadata.Writer{}, Validator: simpleManualLyricsValidator{validator: validator},
	}).Prepare(ctx, input, inputPath, filepath.Join(t.TempDir(), "temporary"), outputPath)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := (metadata.Reader{}).Read(ctx, outputPath, metadata.ReadRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := actual.Tags["LYRICS"]; len(got) != 1 || got[0] != lyrics {
		t.Fatalf("actual LYRICS tag = %#v, want %#v", got, []string{lyrics})
	}
	unchanged, err := os.ReadFile(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(unchanged, original) {
		t.Fatal("Prepare changed the original input bytes")
	}
	if prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetEmbedded || prepared.Observation.Version != 1 {
		t.Fatalf("manual lyrics outcome/observation = %#v / %#v", prepared.LyricsOutcome, prepared.Observation)
	}
}

type simplePreparationUnexpectedCommand struct{}

func (simplePreparationUnexpectedCommand) Run(context.Context, string, ...string) (PublicationCommandResult, error) {
	return PublicationCommandResult{QuiescenceEstablished: true}, errors.New("unexpected command in native publication preparation")
}

type simplePreparationProbeCommand struct {
	calls int
	args  []string
}

func (command *simplePreparationProbeCommand) Run(_ context.Context, executable string, args ...string) (PublicationCommandResult, error) {
	if executable != "ffmpeg" {
		return PublicationCommandResult{QuiescenceEstablished: true}, errors.New("unexpected command in initial publication preparation")
	}
	command.calls++
	command.args = append([]string(nil), args...)
	input, output := "", args[len(args)-1]
	for index := 0; index+1 < len(args); index++ {
		if args[index] == "-i" {
			input = args[index+1]
			break
		}
	}
	if input == "" {
		return PublicationCommandResult{QuiescenceEstablished: true}, errors.New("ffmpeg input was not specified")
	}
	contents, err := os.ReadFile(input)
	if err != nil {
		return PublicationCommandResult{QuiescenceEstablished: true}, err
	}
	if err := os.WriteFile(output, contents, 0o600); err != nil {
		return PublicationCommandResult{QuiescenceEstablished: true}, err
	}
	return PublicationCommandResult{QuiescenceEstablished: true}, nil
}

func TestSimplePreparationInitialLyricsConsumesPreparedReceipt(t *testing.T) {
	ctx := context.Background()
	const lyrics = "[00:01.00]provider lyrics\n"
	plain := "First line\nSecond line\n"
	plainDigest := sha256.Sum256([]byte(plain))
	for _, tc := range []struct {
		name       string
		desired    *librarymetadata.FieldValue
		prepared   *persistence.PublicationPreparedLyrics
		wantText   string
		wantSource string
		wantFormat string
	}{
		{
			name:     "automatic authority",
			wantText: lyrics, wantSource: "lrclib", wantFormat: "lrc",
			prepared: &persistence.PublicationPreparedLyrics{Source: "lrclib", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics)},
		},
		{
			name:     "first publication selects stored plain text",
			wantText: plain, wantSource: "lrclib", wantFormat: "plain",
		},
		{
			name: "manual LRC wins over stored plain text in plain mode",
			desired: func() *librarymetadata.FieldValue {
				value := librarymetadata.ManualFieldValue(librarymetadata.StateValue, lyrics, true)
				return &value
			}(),
			wantText: lyrics, wantSource: "manual", wantFormat: "lrc",
		},
		{
			name: "manual authority suppresses automatic",
			desired: func() *librarymetadata.FieldValue {
				value := librarymetadata.ManualFieldValue(librarymetadata.StateValue, "[00:02.00]manual authority", true)
				return &value
			}(),
			prepared: &persistence.PublicationPreparedLyrics{Source: "none"},
		},
		{
			name:     "explicit empty suppresses automatic",
			desired:  &librarymetadata.FieldValue{State: librarymetadata.StateExplicitEmpty, Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual}},
			prepared: &persistence.PublicationPreparedLyrics{Source: "none"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newSimplePreparationFixture(t)
			inputPath := fixture.source
			contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
			if err != nil {
				t.Fatal(err)
			}
			contents, err = flacFixtureWithoutPictures(contents)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inputPath, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := (metadata.Writer{}).Write(ctx, inputPath, map[string][]string{"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}}, nil); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(inputPath)
			if err != nil {
				t.Fatal(err)
			}
			_, tools, _ := pinnedToolFixture(t, true)
			lossless := true
			frozenDuration := 183.456789
			variantID := publicationFixtureDigest(t, inputPath)
			input := persistence.PublicationInputs{
				Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
				IntentKind: "audio", InitialLyrics: &persistence.PublicationInitialLyricsInput{ExpectedMetadataRevision: 7, Desired: tc.desired},
				Format: publication.AudioFormatSource, DesiredTags: map[string][]string{"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}}, Tools: tools,
				Audio: &persistence.PublicationAudioInput{
					WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(), MediaVariantID: variantID, ProbeResultID: uuid.New(),
					ConfiguredRootPath: filepath.Dir(filepath.Dir(inputPath)), InventoryRootPath: filepath.Dir(filepath.Dir(inputPath)),
					RelativePath: "album/track.flac", SizeBytes: info.Size(), MTime: info.ModTime().UTC().Truncate(time.Microsecond),
					AnalysisPolicyVersion: 1, FFProbeVersion: "test", AudioFacts: persistence.PersistedAudioFacts{StreamIndex: 2, Codec: "flac", Lossless: &lossless, Container: "flac", SupportedSourceContainer: true},
					LyricsMatch:      lrclib.Metadata{Artist: "Current Artist", Title: "Current Title"},
					AnalysedMetadata: &persistence.PublicationAnalysedMetadata{Tags: map[string][]string{"ARTIST": {"Frozen Artist"}, "TITLE": {"Frozen Title"}, "ALBUM": {"Frozen Album"}}, DurationSeconds: &frozenDuration, MetadataResultID: uuid.New(), WinningResultID: uuid.New()},
				},
			}
			receipt := tc.prepared
			if receipt == nil {
				read := func(key string) (*persistence.PublicationFirstLyricsResult, error) {
					want := lrclib.Metadata{Artist: "Current Artist", Title: "Current Title", Duration: frozenDuration}
					if key != persistence.PublicationLyricsKey(want, "plain") {
						t.Fatalf("unexpected explicit lookup key %q", key)
					}
					if tc.desired != nil {
						t.Fatal("manual authority must bypass the stored provider result")
					}
					return &persistence.PublicationFirstLyricsResult{
						Outcome: lrclib.LookupNoSyncedLyrics, PlainLyrics: &plain, PlainSHA256: plainDigest[:],
					}, nil
				}
				planned, _, ready, err := planExplicitFirstLyrics(ctx, input.InitialLyrics, input.Audio,
					input.Audio.AnalysedMetadata.Tags, true, "plain", persistence.CurrentFirstPublicationIntent{}, read)
				if err != nil || !ready {
					t.Fatalf("first publication lyrics plan: ready=%v, err=%v", ready, err)
				}
				receipt = &planned
			}
			command := &simplePreparationProbeCommand{}
			validator := RealPublicationStageValidator{
				Tools: publicationValidatorTools{}, MetadataReader: metadata.Reader{},
				Probe: func(context.Context, string, sourcefs.RegularFile, publication.AudioContainer) ([]byte, error) {
					return []byte(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"sample_rate":"44100"}]}`), nil
				},
			}
			output := filepath.Join(publicationValidationTempDir(t), "candidate.flac")
			prepared, err := (PublicationSimplePreparation{
				Commands: command, FFmpegPath: "ffmpeg", Validator: validator, Metadata: metadata.Writer{}, MetadataReader: simpleOutputOnlyMetadataReader{allowed: output},
				PreparedLyrics: receipt,
			}).Prepare(ctx, input, inputPath, filepath.Join(t.TempDir(), "temporary"), output)
			if err != nil {
				t.Fatal(err)
			}
			actual, err := (metadata.Reader{}).Read(ctx, output, metadata.ReadRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantText != "" {
				if got := actual.Tags["LYRICS"]; len(got) != 1 || got[0] != tc.wantText {
					t.Fatalf("actual candidate LYRICS=%#v, want %q", got, tc.wantText)
				}
				if prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetEmbedded || prepared.InitialLyrics == nil || prepared.InitialLyrics.Outcome != persistence.PublicationOptionalLyricsExactRoundTrip || prepared.InitialLyrics.Source != tc.wantSource ||
					prepared.LyricsOutcome.Format != tc.wantFormat || prepared.LyricsOutcome.SHA256 != lyricsSHA256(tc.wantText) || prepared.InitialLyrics.SHA256 != prepared.LyricsOutcome.SHA256 {
					t.Fatalf("initial lyrics projection/outcome = %#v / %#v", prepared.InitialLyrics, prepared.LyricsOutcome)
				}
			} else if _, exists := actual.Tags["LYRICS"]; exists {
				t.Fatalf("protected frozen authority unexpectedly acquired lyrics: %#v", actual.Tags["LYRICS"])
			} else if prepared.InitialLyrics == nil || prepared.InitialLyrics.Outcome != persistence.PublicationInitialLyricsNotRequested || prepared.InitialLyrics.Source != "none" {
				t.Fatalf("protected initial lyrics projection = %#v", prepared.InitialLyrics)
			}
			if command.calls != 1 {
				t.Fatalf("transform calls=%d, want 1", command.calls)
			}
			if !containsCommandArgPair(command.args, "-map", "0:2") || !containsCommandArgPair(command.args, "-c:a", "copy") || !containsCommandArgPair(command.args, "-map_metadata", "-1") || !containsCommandArgPair(command.args, "-map_chapters", "-1") {
				t.Fatalf("source-format first audio did not use selected-stream audio copy: %v", command.args)
			}
		})
	}
}

type rejectingInitialLyricsWriter struct {
	calls int
}

func (writer *rejectingInitialLyricsWriter) Write(ctx context.Context, path string, tags map[string][]string, cover *metadata.Cover) (metadata.WriteResult, error) {
	writer.calls++
	if _, present := tags["LYRICS"]; present {
		return metadata.WriteResult{}, errors.New("simulated non-native lyrics write failure")
	}
	return (metadata.Writer{}).Write(ctx, path, tags, cover)
}

func TestSimplePreparationInitialLyricsWriteFailureRetainsMandatoryTags(t *testing.T) {
	ctx := context.Background()
	lyrics := "[00:01.00]provider lyrics\n"
	fixture := newSimplePreparationFixture(t)
	inputPath := fixture.source
	contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	contents, err = flacFixtureWithoutPictures(contents)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(ctx, inputPath, map[string][]string{"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}}, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	_, tools, _ := pinnedToolFixture(t, true)
	lossless, channels, sampleRate := true, 2, 44100
	frozenDuration := 183.456789
	variantID := publicationFixtureDigest(t, inputPath)
	input := persistence.PublicationInputs{
		Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind: "audio", InitialLyrics: &persistence.PublicationInitialLyricsInput{ExpectedMetadataRevision: 7},
		Format: publication.AudioFormatMKA, DesiredTags: map[string][]string{"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}}, Tools: tools,
		Audio: &persistence.PublicationAudioInput{
			WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(), MediaVariantID: variantID, ProbeResultID: uuid.New(),
			ConfiguredRootPath: filepath.Dir(filepath.Dir(inputPath)), InventoryRootPath: filepath.Dir(filepath.Dir(inputPath)),
			RelativePath: "album/track.flac", SizeBytes: info.Size(), MTime: info.ModTime().UTC().Truncate(time.Microsecond),
			AnalysisPolicyVersion: 1, FFProbeVersion: "test",
			AudioFacts:       persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels, SampleRate: &sampleRate, Container: "flac", SupportedSourceContainer: true},
			AnalysedMetadata: &persistence.PublicationAnalysedMetadata{Tags: map[string][]string{"ARTIST": {"Frozen Artist"}, "TITLE": {"Frozen Title"}, "ALBUM": {"Frozen Album"}}, DurationSeconds: &frozenDuration, MetadataResultID: uuid.New(), WinningResultID: uuid.New()},
		},
	}
	command := &simplePreparationProbeCommand{}
	writer := &rejectingInitialLyricsWriter{}
	output := filepath.Join(publicationValidationTempDir(t), "candidate.mka")
	validator := RealPublicationStageValidator{
		Tools: publicationValidatorTools{}, MetadataReader: metadata.Reader{},
		Probe: func(context.Context, string, sourcefs.RegularFile, publication.AudioContainer) ([]byte, error) {
			return []byte(`{"format":{"format_name":"matroska"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"sample_rate":"44100"}]}`), nil
		},
	}
	prepared, err := (PublicationSimplePreparation{
		Commands: command, FFmpegPath: "ffmpeg", Validator: validator, Metadata: writer, MetadataReader: simpleOutputOnlyMetadataReader{allowed: output},
		PreparedLyrics: &persistence.PublicationPreparedLyrics{Source: "lrclib", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics)},
	}).Prepare(ctx, input, inputPath, filepath.Join(t.TempDir(), "temporary"), output)
	if err != nil {
		t.Fatal(err)
	}
	if writer.calls != 2 || command.calls != 2 {
		t.Fatalf("writer calls=%d builds=%d, want two including the bounded rebuild", writer.calls, command.calls)
	}
	actual, err := (metadata.Reader{}).Read(ctx, output, metadata.ReadRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := actual.Tags["TITLE"]; len(got) != 1 || got[0] != "Current Title" {
		t.Fatalf("mandatory TITLE after lyrics fallback = %#v", got)
	}
	if got := actual.Tags["ARTIST"]; len(got) != 1 || got[0] != "Current Artist" {
		t.Fatalf("mandatory ARTIST after lyrics fallback = %#v", got)
	}
	if _, present := actual.Tags["LYRICS"]; present {
		t.Fatalf("failed optional lyrics were retained: %#v", actual.Tags["LYRICS"])
	}
	if prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetAbsent ||
		prepared.InitialLyrics == nil || prepared.InitialLyrics.Outcome != persistence.PublicationOptionalLyricsRebuiltWithoutLyrics ||
		prepared.InitialLyrics.OutcomeWarningCode != "readback_mismatch" {
		t.Fatalf("lyrics failure outcome = %#v / %#v", prepared.LyricsOutcome, prepared.InitialLyrics)
	}
}

func TestSimplePreparationAutomaticLyricsConsumesPreparedReceiptWithoutProbingCurrent(t *testing.T) {
	ctx := context.Background()
	inputPath := filepath.Join(publicationValidationTempDir(t), "current.flac")
	contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	contents, err = flacFixtureWithoutPictures(contents)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	const old = "[00:02.00]stale current lyrics"
	tags := map[string][]string{
		"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}, "GENRE": {"Jazz"}, "LYRICS": {old},
	}
	if _, err := (metadata.Writer{}).Write(ctx, inputPath, tags, nil); err != nil {
		t.Fatal(err)
	}
	cover := audioUpgradeImage(t, "image/jpeg", color.RGBA{R: 220, A: 255})
	if err := taglib.WriteImageOptions(inputPath, cover, 0, "Front Cover", "current", "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	capture, err := (metadata.Reader{}).Read(ctx, inputPath, metadata.ReadRequest{CoverInspection: true})
	if err != nil {
		t.Fatal(err)
	}
	assets, err := ObservePublicationAssets(capture)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	digest := sha256.Sum256(original)
	lyrics := "[00:01.00]prepared current lyrics\n"
	lossless, channels, sampleRate := true, 2, 44100
	input := persistence.PublicationInputs{
		Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind: "rewrite", Format: publication.AudioFormatSource, DesiredTags: persistence.TagsWithoutLyrics(tags),
		Rewrite: &persistence.PublicationRewriteInput{
			CurrentGeneration: uuid.New(), RelativePath: "current.flac",
			Ownership:  persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(digest[:])},
			AudioFacts: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels, SampleRate: &sampleRate, Container: "flac", SupportedSourceContainer: true},
		},
	}
	match := persistence.LyricsMatchForTags(tags, 183.375, lrclib.Metadata{})
	key := persistence.PublicationLyricsKey(match, "synced")
	input.AutomaticLyricsRetry = &persistence.PublicationAutomaticLyricsRetryInput{
		ExpectedMetadataRevision: 3, ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration,
		CurrentAssets: assets, CurrentLookupKey: strings.Repeat("a", 64),
	}
	_, input.Tools, _ = pinnedToolFixture(t, true)
	outputPath := filepath.Join(publicationValidationTempDir(t), "candidate.flac")
	validator := RealPublicationStageValidator{
		Tools: publicationValidatorTools{}, MetadataReader: metadata.Reader{},
		Probe: func(context.Context, string, sourcefs.RegularFile, publication.AudioContainer) ([]byte, error) {
			return []byte(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"sample_rate":"44100"},{"index":1,"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}}]}`), nil
		},
	}
	receipt := persistence.PublicationPreparedLyrics{
		Mode: "synced", Source: "lrclib", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics), LookupKey: key, MeasuredDuration: match.Duration,
	}
	prepare := func(in persistence.PublicationInputs, result persistence.PublicationPreparedLyrics, output string) (PublicationSimplePreparationResult, error) {
		return (PublicationSimplePreparation{
			Commands: simplePreparationUnexpectedCommand{}, Metadata: metadata.Writer{}, Validator: validator,
			MetadataReader: metadata.Reader{}, PreparedLyrics: &result,
		}).Prepare(ctx, in, inputPath, filepath.Join(t.TempDir(), "temporary"), output)
	}
	assertMedia := func(path string) metadata.Capture {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(simpleCoverFLACFrames(t, data), simpleCoverFLACFrames(t, original)) {
			t.Fatalf("changed FLAC frames: %v", err)
		}
		artwork, err := metadata.ReadArtworkSnapshot(ctx, path)
		if err != nil || len(artwork.Images) != 1 || !bytes.Equal(artwork.Images[0].Data, cover) {
			t.Fatalf("changed CURRENT cover: %v", err)
		}
		actual, err := (metadata.Reader{}).Read(ctx, path, metadata.ReadRequest{})
		if err != nil || !equalTags(persistence.TagsWithoutLyrics(actual.Tags), input.DesiredTags) {
			t.Fatalf("changed mandatory tags: %v, %v", actual.Tags, err)
		}
		return actual
	}
	prepared, err := prepare(input, receipt, outputPath)
	if err != nil {
		t.Fatal(err)
	}
	actual := assertMedia(outputPath)
	if got := actual.Tags["LYRICS"]; len(got) != 1 || got[0] != lyrics {
		t.Fatalf("actual LYRICS tag = %#v, want %#v", got, []string{lyrics})
	}
	if prepared.LyricsResolution == nil || prepared.LyricsResolution.Source != "lrclib" || prepared.LyricsResolution.SHA256 != lyricsSHA256(lyrics) {
		t.Fatalf("lyrics resolution = %#v, want prepared receipt", prepared.LyricsResolution)
	}
	if prepared.InitialLyrics == nil || prepared.InitialLyrics.LookupKey != key || prepared.InitialLyrics.Outcome != persistence.PublicationOptionalLyricsExactRoundTrip || prepared.InitialLyrics.Source != "lrclib" || prepared.InitialLyrics.SHA256 != lyricsSHA256(lyrics) {
		t.Fatalf("initial lyrics projection = %#v", prepared.InitialLyrics)
	}
	if prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetEmbedded || prepared.LyricsOutcome.SHA256 != lyricsSHA256(lyrics) {
		t.Fatalf("lyrics outcome = %#v", prepared.LyricsOutcome)
	}

	changed := input.Clone()
	changed.DesiredTags = map[string][]string{"TITLE": {"Current Title"}}
	_, err = prepare(changed, receipt, filepath.Join(publicationValidationTempDir(t), "candidate.flac"))
	if err == nil || !strings.Contains(err.Error(), "current publication metadata changed") {
		t.Fatalf("changed CURRENT metadata error = %v", err)
	}
	miss := persistence.PublicationPreparedLyrics{Mode: "synced", Source: "none", LookupKey: key, MeasuredDuration: match.Duration}
	for _, rejected := range []persistence.PublicationPreparedLyrics{
		{Source: "none"},
		{Source: "none", WarningCode: "lyrics_lookup_failed"},
		{Source: "none", Mode: "synced", LookupKey: input.AutomaticLyricsRetry.CurrentLookupKey, MeasuredDuration: match.Duration},
	} {
		if _, err := prepare(input, rejected, filepath.Join(publicationValidationTempDir(t), "candidate.flac")); err == nil {
			t.Fatalf("unsafe removal accepted for %+v", rejected)
		}
	}
	outputPath = filepath.Join(publicationValidationTempDir(t), "candidate.flac")
	prepared, err = prepare(input, miss, outputPath)
	if err != nil || prepared.InitialLyrics == nil || prepared.InitialLyrics.LookupKey != key ||
		prepared.InitialLyrics.Outcome != persistence.PublicationAutomaticLyricsRetryNoResult {
		t.Fatalf("confirmed miss = %+v, %v", prepared.InitialLyrics, err)
	}
	if got := assertMedia(outputPath).Tags["LYRICS"]; len(got) != 0 {
		t.Fatalf("confirmed miss for a new key retained %v", got)
	}
	if after, err := os.ReadFile(inputPath); err != nil || !bytes.Equal(original, after) {
		t.Fatalf("preparation changed CURRENT: %v", err)
	}
}

func TestSimplePreparationRequiresPreparedLyricsReceipt(t *testing.T) {
	cases := []struct {
		name  string
		input persistence.PublicationInputs
	}{
		{
			name: "initial lyrics",
			input: persistence.PublicationInputs{
				Version: persistence.PublicationInputsVersion, IntentKind: "audio",
				InitialLyrics: &persistence.PublicationInitialLyricsInput{},
				Audio:         &persistence.PublicationAudioInput{},
			},
		},
		{
			name: "automatic lyrics retry",
			input: persistence.PublicationInputs{
				Version: persistence.PublicationInputsVersion, IntentKind: "rewrite",
				AutomaticLyricsRetry: &persistence.PublicationAutomaticLyricsRetryInput{},
				Rewrite:              &persistence.PublicationRewriteInput{},
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := (PublicationSimplePreparation{
				Commands: simplePreparationUnexpectedCommand{}, FFmpegPath: "ffmpeg",
				Validator: RealPublicationStageValidator{}, Metadata: metadata.Writer{},
			}).Prepare(context.Background(), testCase.input,
				filepath.Join(t.TempDir(), "input"), filepath.Join(t.TempDir(), "temporary"), filepath.Join(t.TempDir(), "output"))
			if err == nil || !strings.Contains(err.Error(), "preflight receipt") {
				t.Fatalf("missing preflight receipt error = %v", err)
			}
		})
	}
	stale := persistence.PublicationInputs{
		Version: persistence.PublicationInputsVersion, IntentKind: "audio",
		InitialLyrics: &persistence.PublicationInitialLyricsInput{},
		Audio:         &persistence.PublicationAudioInput{},
	}
	_, err := (PublicationSimplePreparation{
		Commands: simplePreparationUnexpectedCommand{}, FFmpegPath: "ffmpeg",
		Validator: RealPublicationStageValidator{}, Metadata: metadata.Writer{},
		PreparedLyrics: &persistence.PublicationPreparedLyrics{Source: "lrclib", Lyrics: "[00:01.00]text\n", SHA256: "not-the-digest"},
	}).Prepare(context.Background(), stale,
		filepath.Join(t.TempDir(), "input"), filepath.Join(t.TempDir(), "temporary"), filepath.Join(t.TempDir(), "output"))
	if err == nil || !strings.Contains(err.Error(), "preflight receipt") {
		t.Fatalf("mismatched preflight receipt error = %v", err)
	}
}

func containsCommandArgPair(args []string, key, value string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == key && args[index+1] == value {
			return true
		}
	}
	return false
}

type simpleOutputOnlyMetadataReader struct{ allowed string }

func (reader simpleOutputOnlyMetadataReader) Read(ctx context.Context, path string, request metadata.ReadRequest) (metadata.Capture, error) {
	if filepath.Clean(path) != filepath.Clean(reader.allowed) {
		return metadata.Capture{}, errors.New("publication attempted late source metadata extraction")
	}
	return (metadata.Reader{}).Read(ctx, path, request)
}

func TestCopyCurrentPublicationFailureLeavesInputUnchanged(t *testing.T) {
	root := t.TempDir()
	input := filepath.Join(root, "current.mka")
	want := []byte("current publication bytes")
	if err := os.WriteFile(input, want, 0o600); err != nil {
		t.Fatal(err)
	}
	// A destination directory forces candidate-input creation to fail before
	// any command runs, while demonstrating that preparation never mutates the
	// resolved current publication.
	destination := filepath.Join(root, "temporary-input")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := copyCurrentPublication(input, destination); err == nil {
		t.Fatal("expected temporary input creation failure")
	}
	got, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("current publication changed: got %q, want %q", got, want)
	}
}

type sourceRepublishOptionalWriter struct {
	metadata.Writer
	lyricsFallback bool
	coverFailure   bool
	calls          int
}

func (writer *sourceRepublishOptionalWriter) WriteWithOptionalAssets(ctx context.Context, path string, tags map[string][]string, cover *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	writer.calls++
	if writer.coverFailure {
		result, err := (metadata.Writer{}).WriteWithOptionalAssets(ctx, path, tags, nil)
		if err != nil {
			return result, err
		}
		result.CoverStatus = metadata.OptionalCoverWriteFailed
		return result, nil
	}
	result, err := (metadata.Writer{}).WriteWithOptionalAssets(ctx, path, tags, cover)
	if err == nil && writer.lyricsFallback && writer.calls == 1 {
		result.LyricsStatus = metadata.OptionalLyricsAbsent
	}
	return result, err
}

func TestPrepareSourceRepublishBuildsFromSelectedSourceAndHandlesOptionalAssets(t *testing.T) {
	ctx := context.Background()
	fixture := makeRewriteFixture(t)
	currentPath := filepath.Join(fixture.output, "current.flac")
	sourcePath := filepath.Join(t.TempDir(), "selected-source.flac")
	contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	contents, err = flacFixtureWithoutPictures(contents)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{currentPath, sourcePath} {
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	currentTags := map[string][]string{"TITLE": {"CURRENT title"}, "ARTIST": {"CURRENT artist"}, "LYRICS": {"[00:02.00]stale current lyrics"}}
	if _, err := (metadata.Writer{}).Write(ctx, currentPath, currentTags, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(ctx, sourcePath, map[string][]string{"TITLE": {"source title must not win"}, "ARTIST": {"source artist must not win"}}, nil); err != nil {
		t.Fatal(err)
	}
	currentOriginalCover := audioUpgradeImage(t, "image/jpeg", color.RGBA{R: 220, A: 255})
	if err := taglib.WriteImageOptions(currentPath, currentOriginalCover, 0, "Front Cover", "current", "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	currentCapture, err := (metadata.Reader{}).Read(ctx, currentPath, metadata.ReadRequest{CoverInspection: true, LimitSourceCover: false})
	if err != nil {
		t.Fatal(err)
	}
	currentAssets, err := ObservePublicationAssets(currentCapture)
	if err != nil {
		t.Fatal(err)
	}
	currentArtwork, err := metadata.ReadArtworkSnapshot(ctx, currentPath)
	if err != nil {
		t.Fatal(err)
	}
	currentInfo, err := os.Stat(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	currentBytes, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	currentHash := sha256.Sum256(currentBytes)
	currentSize, currentMTime := currentInfo.Size(), currentInfo.ModTime().UnixMicro()
	currentLossless, currentChannels, currentDepth, currentRate := true, 2, 16, 44100
	currentFacts := persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &currentLossless, Channels: &currentChannels, ChannelLayout: "stereo", BitDepth: &currentDepth, SampleRate: &currentRate, Container: "flac", SupportedSourceContainer: true}
	currentWitness := persistence.PublicationCurrentWitness{
		Generation: uuid.New(), RelativePath: "Artist/Album/current.flac",
		Ownership:  persistence.PublicationFileIdentity{SizeBytes: &currentSize, MTime: &currentMTime, SHA256: hex.EncodeToString(currentHash[:])},
		AudioFacts: currentFacts, Assets: currentAssets, Tags: currentCapture.Tags,
		ArtworkInventory: audioUpgradeArtworkWitnesses(currentArtwork.ArtworkInventory()),
	}

	lyrics := "[ar:Selected Artist]\r\n[00:01.00]selected source lyrics\r\n"
	lyricsHash := sha256.Sum256([]byte(lyrics))
	derivative := audioUpgradeImage(t, "image/png", color.RGBA{B: 230, A: 255})
	derivativeHash := sha256.Sum256(derivative)
	originalHash := sha256.Sum256(currentOriginalCover)
	originalCoverSize := int64(len(currentOriginalCover))
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	sourceLossless, sourceChannels, sourceDepth, sourceRate := true, 2, 16, 44100
	_, tools, _ := pinnedToolFixture(t, true)
	metadataResultID, winningResultID := uuid.New(), uuid.New()
	duration := 183.456789
	variantID := publicationFixtureDigest(t, sourcePath)
	input := persistence.PublicationInputs{
		Version: persistence.PublicationSourceRepublishInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind: "audio", Format: publication.AudioFormatSource,
		DesiredTags: map[string][]string{"TITLE": {"Frozen desired title"}, "ARTIST": {"Frozen desired artist"}, "ALBUM": {"Frozen desired album"}}, Tools: tools,
		Audio: &persistence.PublicationAudioInput{
			WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(), MediaVariantID: variantID, ProbeResultID: uuid.New(),
			ConfiguredRootPath: filepath.Dir(sourcePath), InventoryRootPath: filepath.Dir(sourcePath), RelativePath: filepath.Base(sourcePath),
			SizeBytes: sourceInfo.Size(), MTime: sourceInfo.ModTime().UTC().Truncate(time.Microsecond), AnalysisPolicyVersion: 1, FFProbeVersion: "test",
			AudioFacts:       persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &sourceLossless, Channels: &sourceChannels, ChannelLayout: "stereo", BitDepth: &sourceDepth, SampleRate: &sourceRate, Container: "flac", SupportedSourceContainer: true},
			AnalysedMetadata: &persistence.PublicationAnalysedMetadata{Tags: map[string][]string{"ARTIST": {"Selected Artist"}, "TITLE": {"Selected Title"}, "ALBUM": {"Selected Album"}, "LYRICS": {lyrics}}, DurationSeconds: &duration, MetadataResultID: metadataResultID, WinningResultID: winningResultID},
		},
		SourceRepublish: &persistence.PublicationSourceRepublishInput{
			Current: currentWitness, Mode: "ordinary", Association: persistence.PublicationRepublishAssociation{ID: uuid.New(), LocationID: uuid.New(), MediaVariantID: variantID},
			Lyrics:          persistence.PublicationRepublishLyrics{State: "value", Origin: "source", Text: lyrics, SHA256: hex.EncodeToString(lyricsHash[:])},
			LyricsAuthority: persistence.PublicationInitialLyricsInput{ExpectedMetadataRevision: 3},
			Cover:           persistence.PublicationRepublishCover{ReleaseID: uuid.New(), AuthorityRevision: 4, AuthorityMode: "manual", SelectedGeneration: uuid.New(), OriginalSHA256: hex.EncodeToString(originalHash[:]), OriginalMIME: "image/jpeg", OriginalSizeBytes: &originalCoverSize, Derivation: "ready", PNG: derivative, SHA256: hex.EncodeToString(derivativeHash[:]), MIME: "image/png", SizeBytes: int64(len(derivative))},
		},
	}
	input.SourceRepublish.Association.LocationID = input.Audio.LocationID
	input.SourceRepublish.Association.MediaVariantID = input.Audio.MediaVariantID
	probe := func(ctx context.Context, _ string, candidate sourcefs.RegularFile, _ publication.AudioContainer) ([]byte, error) {
		candidatePath := filepath.Join(t.TempDir(), "probe.flac")
		if err := candidate.Borrow(ctx, func(file *os.File) error {
			snapshot, err := os.Create(candidatePath)
			if err != nil {
				return err
			}
			_, err = io.Copy(snapshot, file)
			return errors.Join(err, snapshot.Close())
		}); err != nil {
			return nil, err
		}
		capture, err := (metadata.Reader{}).Read(ctx, candidatePath, metadata.ReadRequest{CoverInspection: true})
		if err != nil {
			return nil, err
		}
		assets, err := ObservePublicationAssets(capture)
		if err != nil {
			return nil, err
		}
		// Report the actual candidate topology: the built artifact only carries
		// the cover when this run's optional cover write was verified.
		streams := `{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"sample_rate":"44100","bits_per_raw_sample":"16"}`
		if assets.Cover.State == persistence.PublicationAssetEmbedded {
			streams += `,{"index":1,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}`
		}
		return []byte(`{"format":{"format_name":"flac"},"streams":[` + streams + `]}`), nil
	}
	commands := &simplePreparationProbeCommand{}
	validator := RealPublicationStageValidator{Tools: publicationValidatorTools{}, MetadataReader: metadata.Reader{}, Probe: probe}
	t.Run("candidate limit applies to initial and fallback builds", func(t *testing.T) {
		preparation := PublicationSimplePreparation{
			Commands: commands, FFmpegPath: "ffmpeg", Metadata: metadata.Writer{},
			Validator: validator, AudioCandidateLimit: 1,
		}
		output := filepath.Join(publicationValidationTempDir(t), "candidate.flac")
		_, err := preparation.PrepareSourceRepublish(ctx, input, sourcePath, t.TempDir(), output)
		if err == nil || !strings.Contains(err.Error(), "exceeds the preparation size limit") {
			t.Fatalf("initial candidate error = %v, want size limit", err)
		}
		_, err = preparation.rebuildSourceRepublishCandidate(ctx, input, sourcePath, output, input.DesiredTags, nil)
		if err == nil || !strings.Contains(err.Error(), "exceeds the preparation size limit") {
			t.Fatalf("rebuilt candidate error = %v, want size limit", err)
		}
	})
	run := func(writer PublicationMetadataWriter, output string) (PublicationSimplePreparationResult, error) {
		return (PublicationSimplePreparation{Commands: commands, FFmpegPath: "ffmpeg", Metadata: writer, Validator: validator}).PrepareSourceRepublish(ctx, input, sourcePath, filepath.Join(t.TempDir(), "temporary"), output)
	}
	readCandidate := func(path string) (metadata.Capture, metadata.ArtworkSnapshot) {
		t.Helper()
		capture, err := (metadata.Reader{}).Read(ctx, path, metadata.ReadRequest{})
		if err != nil {
			t.Fatal(err)
		}
		artwork, err := metadata.ReadArtworkSnapshot(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return capture, artwork
	}
	assertFrozenTagsAndCover := func(capture metadata.Capture, artwork metadata.ArtworkSnapshot, wantLyrics bool) {
		if capture.Tags["TITLE"][0] != "Frozen desired title" || capture.Tags["ARTIST"][0] != "Frozen desired artist" {
			t.Fatalf("prepared selected-source tags = %#v", capture.Tags)
		}
		if wantLyrics {
			if got := capture.Tags["LYRICS"]; len(got) != 1 || got[0] != lyrics {
				t.Fatalf("prepared frozen lyrics = %#v, want exact lyrics", got)
			}
		} else if _, exists := capture.Tags["LYRICS"]; exists {
			t.Fatalf("optional lyrics fallback retained LYRICS: %#v", capture.Tags["LYRICS"])
		}
		if len(artwork.Images) != 1 || !bytes.Equal(artwork.Images[0].Data, derivative) || artwork.Images[0].MIME != "image/png" {
			t.Fatalf("prepared cover = %#v, want exact frozen PNG derivative", artwork.ArtworkInventory())
		}
	}

	// Successful optional-asset embedding proves the frozen text and derivative
	// are used instead of metadata and pictures carried by CURRENT or SOURCE.
	commands.calls = 0
	output := filepath.Join(publicationValidationTempDir(t), "candidate.flac")
	prepared, err := run(metadata.Writer{}, output)
	if err != nil {
		t.Fatal(err)
	}
	capture, artwork := readCandidate(output)
	assertFrozenTagsAndCover(capture, artwork, true)
	if commands.calls != 1 || prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetEmbedded || prepared.SourceRepublishCoverWarning != "" ||
		prepared.SourceRepublishOptionalResult == nil || *prepared.SourceRepublishOptionalResult != (persistence.PublicationSourceRepublishOptionalResult{
		LyricsOutcome: persistence.PublicationSourceRepublishLyricsExactRoundTrip,
		CoverOutcome:  persistence.PublicationSourceRepublishCoverVerified,
	}) {
		t.Fatalf("successful preparation builds=%d lyrics=%#v cover warning=%q", commands.calls, prepared.LyricsOutcome, prepared.SourceRepublishCoverWarning)
	}

	// A simulated lyrics readback fallback must rebuild from the selected source
	// while retaining the successfully written frozen derivative.
	lyricsFallbackWriter := &sourceRepublishOptionalWriter{lyricsFallback: true}
	commands.calls = 0
	output = filepath.Join(publicationValidationTempDir(t), "candidate.flac")
	prepared, err = run(lyricsFallbackWriter, output)
	if err != nil {
		t.Fatal(err)
	}
	if lyricsFallbackWriter.calls != 2 || commands.calls != 2 {
		t.Fatalf("optional writer calls=%d source builds=%d, want 2 each", lyricsFallbackWriter.calls, commands.calls)
	}
	actual, artwork := readCandidate(output)
	assertFrozenTagsAndCover(actual, artwork, false)
	if prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetAbsent || prepared.SourceRepublishCoverWarning != "" ||
		prepared.SourceRepublishOptionalResult == nil || *prepared.SourceRepublishOptionalResult != (persistence.PublicationSourceRepublishOptionalResult{
		LyricsOutcome: persistence.PublicationSourceRepublishLyricsRebuiltWithoutLyrics,
		CoverOutcome:  persistence.PublicationSourceRepublishCoverVerified,
	}) {
		t.Fatalf("optional outcomes after lyrics fallback = lyrics %#v cover warning %q", prepared.LyricsOutcome, prepared.SourceRepublishCoverWarning)
	}

	// Cover write failure is independent: it is accepted only with no cover,
	// while the exact mandatory tags and optional lyrics remain on the candidate.
	coverFailureWriter := &sourceRepublishOptionalWriter{coverFailure: true}
	commands.calls = 0
	output = filepath.Join(publicationValidationTempDir(t), "cover-failure.flac")
	prepared, err = run(coverFailureWriter, output)
	if err != nil {
		t.Fatalf("optional cover failure was not accepted as absent: %v", err)
	}
	actual, err = (metadata.Reader{}).Read(ctx, output, metadata.ReadRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if actual.Tags["TITLE"][0] != "Frozen desired title" || actual.Tags["LYRICS"][0] != lyrics {
		t.Fatalf("cover-failure candidate tags = %#v", actual.Tags)
	}
	artwork, err = metadata.ReadArtworkSnapshot(ctx, output)
	if err != nil {
		t.Fatal(err)
	}
	if len(artwork.Images) != 0 || prepared.SourceRepublishCoverWarning == "" || prepared.LyricsOutcome == nil || prepared.LyricsOutcome.State != persistence.PublicationAssetEmbedded ||
		prepared.SourceRepublishOptionalResult == nil || *prepared.SourceRepublishOptionalResult != (persistence.PublicationSourceRepublishOptionalResult{
		LyricsOutcome: persistence.PublicationSourceRepublishLyricsExactRoundTrip,
		CoverOutcome:  persistence.PublicationSourceRepublishCoverWriteFailed,
	}) {
		t.Fatalf("cover failure accepted with artwork=%d warning=%q lyrics=%#v", len(artwork.Images), prepared.SourceRepublishCoverWarning, prepared.LyricsOutcome)
	}

	// A frozen preparation failure is distinct from a writer failure for a ready derivative.
	input.SourceRepublish.Cover.Derivation = "optional_failure"
	input.SourceRepublish.Cover.PNG = nil
	input.SourceRepublish.Cover.SHA256 = ""
	input.SourceRepublish.Cover.MIME = ""
	input.SourceRepublish.Cover.SizeBytes = 0
	input.SourceRepublish.Cover.Failure = "derivative_failed"
	output = filepath.Join(publicationValidationTempDir(t), "preparation-failure.flac")
	prepared, err = run(metadata.Writer{}, output)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.SourceRepublishOptionalResult == nil || *prepared.SourceRepublishOptionalResult != (persistence.PublicationSourceRepublishOptionalResult{
		LyricsOutcome: persistence.PublicationSourceRepublishLyricsExactRoundTrip,
		CoverOutcome:  persistence.PublicationSourceRepublishCoverPreparationFailed,
	}) {
		t.Fatalf("frozen cover preparation failure receipt = %#v", prepared.SourceRepublishOptionalResult)
	}
}

func publicationFixtureDigest(t *testing.T, path string) domain.MediaVariantID {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func TestPublicationPlainLyricsRoundTrip(t *testing.T) {
	const plain = "Café\r\n歌\n"
	lookup := &publicationLyricsLookupFixture{result: lrclib.LookupResult{
		Outcome: lrclib.LookupNoSyncedLyrics, Track: lrclib.Track{PlainLyrics: plain},
	}}
	resolver := NewPublicationLyricsResolver(nil, lookup)
	for _, mode := range []string{"plain", "any", "synced"} {
		result, err := resolver.ResolveWithEnabled(context.Background(), PublicationLyricsResolutionRequest{
			Metadata: lrclib.Metadata{Artist: "Artist", Title: "Title", Duration: 123}, LyricsMode: mode,
		}, true)
		if err != nil || result.WarningCode != "" {
			t.Fatalf("%s: %+v, %v", mode, result, err)
		}
		if mode == "synced" {
			if result.Source != "none" || result.Lyrics != "" {
				t.Fatal("synced accepted ordinary text")
			}
			continue
		}
		fixture := makeRewriteFixture(t)
		input := fixture.input
		input.DesiredTags = map[string][]string{"TITLE": {"Title"}, "ARTIST": {"Artist"}}
		input.AutomaticLyricsRetry = &persistence.PublicationAutomaticLyricsRetryInput{
			ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration,
			CurrentAssets: persistence.PublicationAssetOutcomes{
				Version: persistence.PublicationAssetOutcomesVersion,
				Cover:   persistence.PublicationCoverOutcome{State: persistence.PublicationAssetAbsent},
				Lyrics:  persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent},
			},
		}
		tags := &lyricsTagRecorder{tags: cloneTagMap(input.DesiredTags)}
		validator := RealPublicationStageValidator{
			Tools: publicationValidatorTools{}, MetadataReader: tags,
			Probe: func(context.Context, string, sourcefs.RegularFile, publication.AudioContainer) ([]byte, error) {
				return []byte(`{"format":{"format_name":"mp3"},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2,"sample_rate":"44100"}]}`), nil
			},
		}
		output := filepath.Join(publicationValidationTempDir(t), "candidate.mp3")
		preparation := PublicationSimplePreparation{
			Commands: simplePreparationUnexpectedCommand{}, Metadata: tags, MetadataReader: tags, Validator: validator,
			PreparedLyrics: &persistence.PublicationPreparedLyrics{
				Source: result.Source, Mode: mode, Lyrics: result.Lyrics, SHA256: result.SHA256,
				LookupKey: result.LookupKey, MeasuredDuration: 123,
			},
		}
		current := filepath.Join(fixture.output, "current.mp3")
		if mode == "plain" {
			rejected := preparation
			writer := &rejectingInitialLyricsWriter{}
			rejected.Metadata = writer
			_, err := rejected.Prepare(t.Context(), input, current, filepath.Join(t.TempDir(), "scratch"), filepath.Join(publicationValidationTempDir(t), "rejected.mp3"))
			if err == nil || writer.calls != 1 {
				t.Fatalf("retry rebuilt without lyrics after write failure: calls=%d, err=%v", writer.calls, err)
			}
		}
		prepared, err := preparation.Prepare(t.Context(), input, current, filepath.Join(t.TempDir(), "scratch"), output)
		if err != nil {
			t.Fatal(err)
		}
		written := tags.tags["LYRICS"]
		if tags.path != output || len(written) != 1 || written[0] != plain ||
			prepared.LyricsOutcome == nil || prepared.LyricsOutcome.Format != "plain" || prepared.LyricsOutcome.SHA256 != lyricsSHA256(plain) ||
			prepared.InitialLyrics == nil || prepared.InitialLyrics.Outcome != persistence.PublicationOptionalLyricsExactRoundTrip {
			t.Fatalf("%s: wrote %q, outcome %+v", mode, written, prepared.LyricsOutcome)
		}
	}
}

// The rewrite fixture contains only marker bytes. Capture the writer's exact
// tags so both candidate readback and stage validation observe the write.
type lyricsTagRecorder struct {
	path string
	tags map[string][]string
}

func (r *lyricsTagRecorder) Write(_ context.Context, path string, tags map[string][]string, _ *metadata.Cover) (metadata.WriteResult, error) {
	r.path, r.tags = path, cloneTagMap(tags)
	return metadata.WriteResult{}, nil
}

func (r *lyricsTagRecorder) Read(_ context.Context, path string, _ metadata.ReadRequest) (metadata.Capture, error) {
	if r.path != "" && path != r.path {
		return metadata.Capture{}, errors.New("unexpected lyrics readback path")
	}
	return metadata.Capture{Tags: cloneTagMap(r.tags), CoverInspection: &metadata.CoverInspection{Observed: true}}, nil
}
