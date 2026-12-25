package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/color"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestFirstPublicationPreviewComparesCurrentExactlyAndRemainsBlocked(t *testing.T) {
	generation := uuid.New()
	emptyValues := []string{}
	desired := map[string][]string{
		"ARTIST": {"Artist "}, "TITLE": {"One", "Two"}, "NIL_VALUE": nil,
		"EMPTY_VALUE": emptyValues, "CLEAR_VALUE": {}, "EMPTY_STRING_VALUE": {""},
	}
	current := &persistence.LibraryPublicationCurrent{
		Record:   persistence.TrackPublication{Generation: generation, RelativePath: "Artist/Album.m4a"},
		Metadata: persistence.PublicationCommitMetadata{Tags: map[string][]string{"ARTIST": {"Artist"}, "TITLE": {"Two", "One"}, "EMPTY_VALUE": nil}},
	}
	locationID, variantID := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	current.SourceAuthority = &persistence.CurrentSourceAuthority{Status: "present", Revision: uuid.New(), PublicationEpoch: uuid.New(), PublicationGeneration: generation, SourceLocationID: locationID, MediaVariantID: variantID}
	releaseID, positionID := uuid.New(), uuid.New()
	snapshot := &persistence.LibraryFirstPublicationContext{
		Library:             &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, Current: current},
		EffectiveCoverInput: persistence.PublicationAttemptCoverInput{ReleaseID: releaseID, Revision: 1, Mode: "automatic", State: "absent"},
		TemplateTokens:      map[string]string{"TRACK_NAME": "New Album"},
		Tags: publication.TagProjectionInput{
			Release:  publication.ReleaseTags{Title: "Album", Artist: []librarymetadata.ArtistCredit{{ArtistName: "Artist"}}},
			Position: publication.PositionTags{Title: "Track", Artist: []librarymetadata.ArtistCredit{{ArtistName: "Artist"}}},
		},
	}
	for _, mode := range []string{firstPublicationPreviewModeOrdinary, firstPublicationPreviewModeForced} {
		t.Run(mode, func(t *testing.T) {
			current.SourceAuthority.Status = "present"
			current.SourceAuthority.MediaVariantID = variantID
			service := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{format: "source", template: "{TRACK_NAME}"}, nil, tools.Platform{})
			servicePreview, err := service.PreviewFirstSelectedMode(context.Background(), releaseID, positionID, nil, mode)
			if err != nil || servicePreview.CurrentComparison == nil {
				t.Fatalf("service preview = %#v, error %v", servicePreview, err)
			}
			if mode == firstPublicationPreviewModeOrdinary && !containsString(servicePreview.Blockers, "a current publication exists; this preview is only for first publication") {
				t.Fatalf("ordinary mode lost its first-publication blocker: %#v", servicePreview.Blockers)
			}
			if mode == firstPublicationPreviewModeForced && containsString(servicePreview.Blockers, "a current publication exists; this preview is only for first publication") {
				t.Fatalf("forced mode retained the first-publication-only blocker: %#v", servicePreview.Blockers)
			}
			preview := FirstPublicationPreview{
				Mode: mode, PathComponents: []string{"Artist", "New Album.m4a"},
				ResolvedPathComponents: []string{"Artist", "New Album.m4a"},
				DesiredTags:            publication.TagProjection{Tags: desired},
				SelectedSource:         &FirstPublicationPreviewSource{LocationID: uuid.New(), MediaVariantID: variantID},
			}
			snapshot := &persistence.LibraryFirstPublicationContext{Sources: []persistence.FirstPublicationSource{{
				Selection: persistence.PublicationSourceSelection{LocationID: preview.SelectedSource.LocationID, MediaVariantID: variantID},
			}}}
			preview.CurrentComparison = compareFirstPublicationCurrent(preview, current, snapshot)
			comparison := preview.CurrentComparison
			if comparison.Status != "blocked" || comparison.Generation != generation {
				t.Fatalf("comparison status or CURRENT generation = %#v", comparison)
			}
			if comparison.RenderedMatches || comparison.ResolvedMatches || strings.Join(comparison.RenderedComponents, "/") == current.Record.RelativePath {
				t.Fatalf("changed rendered basename matched CURRENT: %#v", comparison)
			}
			if len(comparison.TagDifferences) != 4 || comparison.TagDifferences[0].Key != "ARTIST" || comparison.TagDifferences[1].Key != "EMPTY_STRING_VALUE" || comparison.TagDifferences[2].Key != "NIL_VALUE" || comparison.TagDifferences[3].Key != "TITLE" {
				t.Fatalf("exact tag differences = %#v", comparison.TagDifferences)
			}
			if values, present := desired["CLEAR_VALUE"]; !present || values == nil || len(values) != 0 {
				t.Fatalf("clear intent was not retained as an explicit empty desired value: %#v", desired)
			}
			if _, present := current.Metadata.Tags["CLEAR_VALUE"]; present {
				t.Fatal("comparison fabricated absent CURRENT metadata for the clear intent")
			}
			if comparison.TagDifferences[1].DesiredPresent != true || comparison.TagDifferences[1].CurrentPresent != false || len(comparison.TagDifferences[1].Desired) != 1 || comparison.TagDifferences[1].Desired[0] != "" {
				t.Fatalf("empty string tag value was not preserved exactly: %#v", comparison.TagDifferences[1])
			}
			if comparison.TagDifferences[2].DesiredPresent != true || comparison.TagDifferences[2].CurrentPresent != false || comparison.TagDifferences[2].Desired != nil || comparison.TagDifferences[2].Current != nil {
				t.Fatalf("nil/absent/empty tag distinctions lost: %#v", comparison.TagDifferences)
			}
			if comparison.AudioStatus != "matches" || comparison.AudioEvidence == nil || comparison.AudioEvidence.SourceAuthorityStatus != "present" || !strings.Contains(comparison.Reason, "typed source replacement") {
				t.Fatalf("comparison safety status = %#v", comparison)
			}
			current.SourceAuthority.MediaVariantID = domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
			if got := compareFirstPublicationCurrent(preview, current, snapshot).AudioStatus; got != "differs" {
				t.Fatalf("different canonical source SHA-256 status = %q, want differs", got)
			}
			current.SourceAuthority.Status = "missing"
			if got := compareFirstPublicationCurrent(preview, current, snapshot).AudioStatus; got != "unavailable" {
				t.Fatalf("missing authority status = %q, want unavailable", got)
			}
			current.SourceAuthority.Status = "stale"
			if got := compareFirstPublicationCurrent(preview, current, snapshot).AudioStatus; got != "unavailable" {
				t.Fatalf("stale authority status = %q, want unavailable", got)
			}
		})
	}
}

func TestSourceRepublishUnchangedEligibilityIsOrdinaryOnlyAndRequiresCompleteEvidence(t *testing.T) {
	locationID, variantID, generation := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New()
	lossless, channels, bitDepth, sampleRate := true, 1, 16, 44100
	// A real FLAC probe reports no stream bitrate, so both sides are absent.
	facts := persistence.PersistedAudioFacts{
		StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels, ChannelLayout: "mono",
		BitDepth: &bitDepth, SampleRate: &sampleRate,
		Container: publication.AudioContainerFLAC, SupportedSourceContainer: true,
	}
	current := &persistence.LibraryPublicationCurrent{Audio: persistence.PublicationCurrentAudio{Facts: facts}}
	selected := &persistence.FirstPublicationSource{Quality: facts, ChannelLayout: facts.ChannelLayout}
	transform, err := publication.PlanAudioTransform(publication.AudioFormatSource, facts.AudioSourceFacts())
	if err != nil {
		t.Fatal(err)
	}
	comparison := &FirstPublicationCurrentComparison{
		Generation: generation,
		AudioEvidence: &FirstPublicationAudioEvidence{
			SourceAuthorityStatus: "present", SourceAuthorityRevision: uuid.New(), SourceAuthorityEpoch: uuid.New(),
			SourceAuthorityGeneration: generation, SourceLocationID: locationID, MediaVariantID: variantID,
			SelectedSourceLocationID: locationID, SelectedMediaVariantID: variantID,
		},
		AudioStatus: "matches", TagDifferences: []FirstPublicationTagDifference{}, CoverStatus: "matches", LyricsStatus: "matches",
		RenderedMatches: true, ResolvedMatches: true,
		RenderedComponents: []string{"Artist", "Album.flac"}, ResolvedComponents: []string{"Artist", "Album.flac"}, CurrentComponents: []string{"Artist", "Album.flac"},
	}
	ordinary := FirstPublicationPreview{Mode: firstPublicationPreviewModeOrdinary, CurrentComparison: comparison, Transform: &transform}
	if !sourceRepublishIsUnchanged(ordinary, selected, current, publication.AudioFormatSource) {
		t.Fatal("complete ordinary CURRENT match was not classified as unchanged")
	}
	// A reported bitrate still has to match exactly on both presence and value.
	sourceBitrate, equalActualBitrate, otherActualBitrate := 128000, 128000, 192000
	selected.Quality.Bitrate = &sourceBitrate
	if sourceRepublishIsUnchanged(ordinary, selected, current, publication.AudioFormatSource) {
		t.Fatal("asymmetric bitrate presence was classified as unchanged")
	}
	current.Audio.Facts.Bitrate = &equalActualBitrate
	if !sourceRepublishIsUnchanged(ordinary, selected, current, publication.AudioFormatSource) {
		t.Fatal("equal reported bitrates were not classified as unchanged")
	}
	current.Audio.Facts.Bitrate = &otherActualBitrate
	if sourceRepublishIsUnchanged(ordinary, selected, current, publication.AudioFormatSource) {
		t.Fatal("unequal reported bitrates were classified as unchanged")
	}
	selected.Quality.Bitrate, current.Audio.Facts.Bitrate = nil, nil
	current.Record = persistence.TrackPublication{Generation: generation, RelativePath: "Artist/Album.flac"}
	current.Metadata.Tags = map[string][]string{}
	current.Assets.Cover.State = persistence.PublicationAssetAbsent
	current.SourceAuthority = &persistence.CurrentSourceAuthority{
		Status: "present", Revision: uuid.New(), PublicationEpoch: uuid.New(), PublicationGeneration: generation,
		SourceLocationID: locationID, MediaVariantID: variantID,
	}
	selected.Selection = persistence.PublicationSourceSelection{LocationID: locationID, MediaVariantID: variantID}
	preview := FirstPublicationPreview{
		Mode: firstPublicationPreviewModeOrdinary, PathComponents: []string{"Artist", "Album.flac"},
		ResolvedPathComponents: []string{"Artist", "Album.flac"},
		SelectedSource:         &FirstPublicationPreviewSource{LocationID: locationID, MediaVariantID: variantID},
		DesiredTags:            publication.TagProjection{Tags: map[string][]string{"ARTIST": {}}},
		LyricsPlan:             &FirstPublicationLyricsPlan{CurrentStatus: "matches"},
		CoverPlan:              &FirstPublicationCoverPlan{Derivation: "absent"},
		Transform:              &transform,
	}
	snapshot := &persistence.LibraryFirstPublicationContext{Sources: []persistence.FirstPublicationSource{*selected}}
	preview.CurrentComparison = compareFirstPublicationCurrent(preview, current, snapshot)
	if len(preview.CurrentComparison.TagDifferences) != 0 || !sourceRepublishIsUnchanged(preview, selected, current, publication.AudioFormatSource) {
		t.Fatalf("actual CURRENT comparison did not recognize the empty clear intent as unchanged: %#v", preview.CurrentComparison)
	}
	forced := ordinary
	forced.Mode = firstPublicationPreviewModeForced
	if sourceRepublishIsUnchanged(forced, selected, current, publication.AudioFormatSource) {
		t.Fatal("forced source republish was suppressed as unchanged")
	}
	changedTransform := ordinary
	changed := transform
	changed.OutputContainer = publication.AudioContainerMKA
	changed.Extension = "mka"
	changedTransform.Transform = &changed
	if sourceRepublishIsUnchanged(changedTransform, selected, current, publication.AudioFormatSource) {
		t.Fatal("changed planned output transform was classified as unchanged")
	}
	comparison.LyricsStatus = "unavailable"
	if sourceRepublishIsUnchanged(ordinary, selected, current, publication.AudioFormatSource) {
		t.Fatal("incomplete CURRENT comparison evidence was classified as unchanged")
	}
}

func TestSourceRepublishUsesFirstPublicationEffectiveTitle(t *testing.T) {
	releaseID, positionID, epoch := uuid.New(), uuid.New(), uuid.New()
	locationID, variantID, associationID := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New()
	lossless := true
	current := &persistence.LibraryPublicationCurrent{
		Record:   persistence.TrackPublication{Generation: uuid.New(), RelativePath: "Artist/Album/Track.mka"},
		Metadata: persistence.PublicationCommitMetadata{Tags: map[string][]string{"TITLE": {"Catalog title"}}},
	}
	baselineTitle := "Catalog title"
	desiredTitle := librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Effective republish title", true)
	snapshot := &persistence.LibraryFirstPublicationContext{
		Library: &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: epoch, Current: current},
		Tags: publication.TagProjectionInput{
			Release:  publication.ReleaseTags{Title: "Album", Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}},
			Position: publication.PositionTags{Title: baselineTitle, Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}},
		},
		FirstPositionTitle: &persistence.FirstPublicationPositionTitle{Baseline: baselineTitle, Desired: &desiredTitle},
		Sources: []persistence.FirstPublicationSource{{
			Selection:        persistence.PublicationSourceSelection{LocationID: locationID, MediaVariantID: variantID},
			AssociationID:    associationID,
			Selected:         true,
			Quality:          persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Container: publication.AudioContainerFLAC, SupportedSourceContainer: true},
			AudioStreamCount: 1,
		}},
		TemplateTokens: map[string]string{"TRACK_NAME": baselineTitle},
	}
	caseSensitive := true
	runtime := settings.RuntimeSettings{
		PublicationFormat: "mka", PublicationPathTemplate: "Track",
		OutputDirectory: t.TempDir(), OutputCaseSensitive: &caseSensitive,
	}
	choice := &FirstPublicationSourceChoice{LocationID: locationID, MediaVariantID: variantID, StreamIndex: 0}
	republish, err := buildFirstPublicationRepublishPreviewSelectedMode(snapshot, runtime, nil, releaseID, positionID, choice, firstPublicationPreviewModeOrdinary)
	if err != nil {
		t.Fatal(err)
	}
	if got := republish.DesiredTags.Tags["TITLE"]; len(got) != 1 || got[0] != "Effective republish title" {
		t.Fatalf("source republish TITLE = %#v, want the first-publication effective title", got)
	}

	firstSnapshot := *snapshot
	firstSnapshot.Library = &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: epoch}
	first, err := buildFirstPublicationPreviewSelectedMode(&firstSnapshot, runtime, nil, releaseID, positionID, choice, firstPublicationPreviewModeOrdinary)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.DesiredTags.Tags, republish.DesiredTags.Tags) {
		t.Fatalf("first publication tags = %#v, source republish tags = %#v", first.DesiredTags.Tags, republish.DesiredTags.Tags)
	}
}

type firstPreviewRepository struct {
	snapshot *persistence.LibraryFirstPublicationContext
	version  string
}

func (repository firstPreviewRepository) ReadLibraryPublicationContext(context.Context, uuid.UUID, uuid.UUID) (*persistence.LibraryPublicationContext, error) {
	return repository.snapshot.Library, nil
}
func (repository firstPreviewRepository) GetInstallation(_ context.Context, id uuid.UUID) (*persistence.ToolInstallation, error) {
	version := repository.version
	if version == "" {
		version = "7.0.0"
	}
	verifiedAt := time.Unix(1, 0).UTC()
	return &persistence.ToolInstallation{
		ID: id, PackageKind: "ffmpeg", PlatformGOOS: "darwin", PlatformGOARCH: "arm64",
		RelativePath: "ffmpeg", State: "ready", VerifiedAt: &verifiedAt,
		Version:                      "ffmpeg " + version + " + ffprobe " + version,
		ExecutableVerificationOutput: json.RawMessage(fmt.Sprintf(`{"ffmpeg":"ffmpeg version %s verified","ffprobe":"ffprobe version %s verified"}`, version, version)),
	}, nil
}
func (firstPreviewRepository) AdmitManualLyricsRewrite(context.Context, persistence.ManualLyricsAdmission, persistence.RiverInserter) (uuid.UUID, error) {
	panic("preview must not admit publication")
}
func (repository firstPreviewRepository) ReadLibraryFirstPublicationContext(context.Context, uuid.UUID, uuid.UUID) (*persistence.LibraryFirstPublicationContext, error) {
	return repository.snapshot, nil
}

type firstPreviewSettings struct {
	format, template, output, unicode, ffmpeg, fpcalc string
	caseSensitive                                     bool
	reads                                             *int
}

func (runtime firstPreviewSettings) ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error) {
	return settings.RuntimeSettings{}, nil
}
func (runtime firstPreviewSettings) ReadPublicationPlanningSettings(context.Context) (settings.RuntimeSettings, error) {
	if runtime.reads != nil {
		*runtime.reads++
	}
	return settings.RuntimeSettings{
		PublicationFormat: runtime.format, PublicationPathTemplate: runtime.template,
		OutputDirectory: runtime.output, OutputCaseSensitive: &runtime.caseSensitive,
		OutputUnicodeNormalization: runtime.unicode, ActiveFFmpegInstallation: runtime.ffmpeg,
		ActiveFPCalcInstallation: runtime.fpcalc, LyricsMode: domain.DefaultLyricsMode,
	}, nil
}

func TestPreviewFirstPlansExactSourceAndRussianPath(t *testing.T) {
	releaseID, positionID, epoch, rootID, locationID, workID, variantID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	artistID := uuid.New()
	lossless, channels, bitDepth := true, 2, 16
	snapshot := &persistence.LibraryFirstPublicationContext{
		Library:        &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: epoch},
		TemplateTokens: map[string]string{"ALBUM_PRIMARY_ARTIST": "Звери", "TRACK_NUMBER": "01", "TRACK_NAME": "Районы/кварталы: концерт"},
		Tags: publication.TagProjectionInput{
			Release:  publication.ReleaseTags{Title: "Дальше", Artist: []librarymetadata.ArtistCredit{{ArtistID: artistID.String(), ArtistName: "Звери"}}},
			Position: publication.PositionTags{Title: "Районы/кварталы: концерт", Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Звери"}}},
		},
		ReleasePrimaryCredits: []librarymetadata.ArtistCredit{{ArtistID: artistID.String(), ArtistName: "Звери"}},
		Sources: []persistence.FirstPublicationSource{{
			Selection: persistence.PublicationSourceSelection{RootID: rootID, LocationID: locationID, WorkID: workID, MediaVariantID: variantID}, Selected: true,
			Quality: persistence.PersistedAudioFacts{StreamIndex: 2, Codec: "flac", Lossless: &lossless, Channels: &channels, BitDepth: &bitDepth, Container: publication.AudioContainerFLAC, SupportedSourceContainer: true},
			Input: persistence.PublicationAudioInput{AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
				Tags:             map[string][]string{"ENCODEDBY": {"source encoder"}, "ENCODING": {"source encoder version"}, "ENCODERSETTINGS": {"source parameters"}},
				MetadataResultID: uuid.New(), WinningResultID: uuid.New(),
			}},
		}},
	}
	settingsReadCount := 0
	service := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{format: "mka", template: "{ALBUM_PRIMARY_ARTIST} - {TRACK_NUMBER} - {TRACK_NAME}.{EXT}", caseSensitive: true, ffmpeg: "7f6ec99d-7d5d-43c2-9392-6db32ed4bd42", reads: &settingsReadCount}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	preview, err := service.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if preview.SelectedSource == nil || preview.SelectedSource.MediaVariantID != variantID || preview.SelectedSource.StreamIndex != 2 {
		t.Fatalf("selected source = %#v", preview.SelectedSource)
	}
	if preview.Transform == nil || preview.Transform.Action != publication.AudioCodecCopy || preview.Transform.Extension != "mka" {
		t.Fatalf("transform = %#v", preview.Transform)
	}
	for key, want := range map[string]string{
		"TITLE":           "Районы/кварталы: концерт",
		"ENCODEDBY":       "source encoder",
		"ENCODING":        "source encoder version",
		"ENCODERSETTINGS": "source parameters",
	} {
		if got := preview.DesiredTags.Tags[key]; len(got) != 1 || got[0] != want {
			t.Fatalf("copied source tag %s = %#v, want %q", key, got, want)
		}
	}

	transcoded, err := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{
		format: "m4a", template: "{ALBUM_PRIMARY_ARTIST}/{TRACK_NUMBER} - {TRACK_NAME}", caseSensitive: true,
		ffmpeg: "7f6ec99d-7d5d-43c2-9392-6db32ed4bd42",
	}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if transcoded.Transform == nil || transcoded.Transform.Action != publication.AudioCodecALAC || len(transcoded.Blockers) != 0 {
		t.Fatalf("expected eligible ALAC transcoding plan, got transform %#v blockers %#v", transcoded.Transform, transcoded.Blockers)
	}
	for _, key := range []string{"ENCODEDBY", "ENCODING", "ENCODERSETTINGS"} {
		if _, exists := transcoded.DesiredTags.Tags[key]; exists {
			t.Fatalf("transcoded preview retained source description %s: %#v", key, transcoded.DesiredTags.Tags)
		}
	}
	want := []string{"Звери - 01 - Районы - кварталы - концерт.mka"}
	if len(preview.PathComponents) != len(want) || preview.PathComponents[0] != want[0] {
		t.Fatalf("path components = %#v", preview.PathComponents)
	}
	if preview.ContextDigest == "" || preview.NativeStatus != "native verification required" || len(preview.Blockers) != 0 {
		t.Fatalf("preview state = digest %q status %q blockers %#v", preview.ContextDigest, preview.NativeStatus, preview.Blockers)
	}
	if settingsReadCount != 1 {
		t.Fatalf("planning settings reads = %d, want one coherent snapshot", settingsReadCount)
	}
	changedToolPreview, err := newLibraryPublications(firstPreviewRepository{snapshot: snapshot, version: "8.0.0"}, firstPreviewSettings{
		format: "mka", template: "{ALBUM_PRIMARY_ARTIST} - {TRACK_NUMBER} - {TRACK_NAME}.{EXT}",
		caseSensitive: true, ffmpeg: "7f6ec99d-7d5d-43c2-9392-6db32ed4bd42",
	}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if changedToolPreview.ContextDigest == preview.ContextDigest {
		t.Fatal("digest did not bind selected FFmpeg executable versions")
	}
	for _, changed := range []firstPreviewSettings{
		{format: "mka", template: "{ALBUM_PRIMARY_ARTIST}/{TRACK_NUMBER} - {TRACK_NAME}", output: "/other", caseSensitive: true},
		{format: "mka", template: "{ALBUM_PRIMARY_ARTIST}/{TRACK_NUMBER} - {TRACK_NAME}", unicode: "NFC", caseSensitive: true},
		{format: "mka", template: "{ALBUM_PRIMARY_ARTIST}/{TRACK_NUMBER} - {TRACK_NAME}", caseSensitive: false},
	} {
		changedPreview, err := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, changed, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).PreviewFirst(context.Background(), releaseID, positionID)
		if err != nil {
			t.Fatal(err)
		}
		if changedPreview.ContextDigest == preview.ContextDigest {
			t.Fatalf("digest did not bind planning settings %#v", changed)
		}
	}
}

func TestPreviewFirstBlocksAmbiguousQualityAndExistingCurrent(t *testing.T) {
	releaseID, positionID, epoch := uuid.New(), uuid.New(), uuid.New()
	known := true
	snapshot := &persistence.LibraryFirstPublicationContext{
		Library:             &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: epoch, Current: &persistence.LibraryPublicationCurrent{}},
		EffectiveCoverInput: persistence.PublicationAttemptCoverInput{ReleaseID: releaseID, Revision: 1, Mode: "automatic", State: "absent"},
		Sources: []persistence.FirstPublicationSource{
			{Selection: persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))}, Selected: true, Quality: persistence.PersistedAudioFacts{Codec: "flac", StreamIndex: 0, Lossless: &known}},
			{Selection: persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))}, Selected: true, Quality: persistence.PersistedAudioFacts{Codec: "flac", StreamIndex: 0, Lossless: &known}},
		},
	}
	service := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{format: "mka", template: "Artist/Track", caseSensitive: true}, nil, tools.Platform{})
	preview, err := service.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if preview.SelectedSource != nil {
		t.Fatalf("ambiguous candidates selected arbitrarily: %#v", preview.SelectedSource)
	}
	if len(preview.Blockers) < 2 {
		t.Fatalf("expected ambiguity and current-publication blockers, got %#v", preview.Blockers)
	}
}

func TestPreviewFirstRequiresAndBindsExplicitSourceStreamChoice(t *testing.T) {
	releaseID, positionID := uuid.New(), uuid.New()
	location1, variant1, location2, variant2 := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	known := true
	settings := firstPreviewSettings{format: "mka", template: "Artist/Track", caseSensitive: true}
	makeService := func(sources []persistence.FirstPublicationSource) *LibraryPublications {
		return newLibraryPublications(firstPreviewRepository{snapshot: &persistence.LibraryFirstPublicationContext{
			Library: &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: uuid.New()}, Sources: sources,
		}}, settings, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	}
	stream := func(location uuid.UUID, variant domain.MediaVariantID, index int, title string) persistence.FirstPublicationSource {
		return persistence.FirstPublicationSource{Selection: persistence.PublicationSourceSelection{LocationID: location, MediaVariantID: variant}, Selected: true,
			Quality: persistence.PersistedAudioFacts{Codec: "flac", StreamIndex: index, Lossless: &known, Container: publication.AudioContainerFLAC, SupportedSourceContainer: true}, StreamTitle: title, StreamLanguage: "eng"}
	}
	// Multiple verified source files are never selected without an explicit choice.
	service := makeService([]persistence.FirstPublicationSource{stream(location1, variant1, 0, "main"), stream(location2, variant2, 0, "alternate")})
	withoutChoice, err := service.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if withoutChoice.SelectedSource != nil || len(withoutChoice.SourceCandidates) != 2 {
		t.Fatalf("implicit multi-source selection: %#v", withoutChoice)
	}
	choice := &FirstPublicationSourceChoice{LocationID: location2, MediaVariantID: variant2, StreamIndex: 0}
	selected, err := service.PreviewFirstSelected(context.Background(), releaseID, positionID, choice)
	if err != nil {
		t.Fatal(err)
	}
	if selected.SelectedSource == nil || selected.SelectedSource.LocationID != location2 || selected.SelectedSource.Title != "alternate" {
		t.Fatalf("selected source = %#v", selected.SelectedSource)
	}
	if selected.ContextDigest == withoutChoice.ContextDigest {
		t.Fatal("selection did not bind digest")
	}
	// Two streams in one file are also separate choices; neither is implicit.
	multiStreamService := makeService([]persistence.FirstPublicationSource{stream(location1, variant1, 0, "English"), stream(location1, variant1, 1, "Commentary")})
	multiStream, err := multiStreamService.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if multiStream.SelectedSource != nil || len(multiStream.SourceCandidates) != 2 {
		t.Fatalf("implicit multistream selection: %#v", multiStream)
	}
	streamChoice := &FirstPublicationSourceChoice{LocationID: location1, MediaVariantID: variant1, StreamIndex: 1}
	selectedStream, err := multiStreamService.PreviewFirstSelected(context.Background(), releaseID, positionID, streamChoice)
	if err != nil {
		t.Fatal(err)
	}
	if selectedStream.SelectedSource == nil || selectedStream.SelectedSource.StreamIndex != 1 {
		t.Fatalf("stream selection = %#v", selectedStream.SelectedSource)
	}
	if _, err := multiStreamService.PreviewFirstSelected(context.Background(), releaseID, positionID, &FirstPublicationSourceChoice{LocationID: location1, MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), StreamIndex: 1}); err == nil {
		t.Fatal("stale/substituted source choice was accepted")
	}
	if _, err := multiStreamService.PreviewFirstSelected(context.Background(), releaseID, positionID, &FirstPublicationSourceChoice{LocationID: location1, MediaVariantID: variant1, StreamIndex: 7}); err == nil {
		t.Fatal("substituted stream index was accepted")
	}
	// A second raw audio stream may be unsupported and therefore absent from
	// SourceCandidates. Its presence still requires explicit user confirmation.
	validOnly := stream(location1, variant1, 2, "supported stream")
	validOnly.RequiresExplicitStreamSelection = true
	validOnly.AudioStreamCount = 2
	validOnly.UnsupportedAudioStreamCount = 1
	unsupportedService := makeService([]persistence.FirstPublicationSource{validOnly})
	implicitSupported, err := unsupportedService.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if implicitSupported.SelectedSource != nil || len(implicitSupported.SourceCandidates) != 1 || !implicitSupported.SourceCandidates[0].RequiresExplicitStreamSelection || implicitSupported.SourceCandidates[0].UnsupportedAudioStreamCount != 1 {
		t.Fatalf("unsupported second stream was hidden by unique eligible stream: %#v", implicitSupported)
	}
	explicitSupported, err := unsupportedService.PreviewFirstSelected(context.Background(), releaseID, positionID, &FirstPublicationSourceChoice{LocationID: location1, MediaVariantID: variant1, StreamIndex: 2})
	if err != nil || explicitSupported.SelectedSource == nil || explicitSupported.SelectedSource.StreamIndex != 2 {
		t.Fatalf("explicit supported stream choice = %#v, %v", explicitSupported.SelectedSource, err)
	}
}

func TestPreviewFirstUsesEligibleUnselectedAssociationAutomatically(t *testing.T) {
	releaseID, positionID, locationID, variantID, associationID := uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New()
	known := true
	source := persistence.FirstPublicationSource{
		Selection:        persistence.PublicationSourceSelection{LocationID: locationID, MediaVariantID: variantID},
		AssociationID:    associationID,
		AudioStreamCount: 1,
		Quality:          persistence.PersistedAudioFacts{Codec: "flac", StreamIndex: 0, Lossless: &known, Container: publication.AudioContainerFLAC, SupportedSourceContainer: true},
	}
	snapshot := &persistence.LibraryFirstPublicationContext{
		Library: &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: uuid.New()},
		Tags: publication.TagProjectionInput{
			Release:  publication.ReleaseTags{Title: "Album", Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}},
			Position: publication.PositionTags{Title: "Track", Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}},
		},
		Sources:               []persistence.FirstPublicationSource{source},
		DefaultSourceBlockers: []string{"one or more selected source roots are unavailable or changed"},
	}
	service := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{format: "mka", template: "Track.{EXT}", caseSensitive: true, ffmpeg: uuid.NewString()}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	preview, err := service.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if preview.SelectedSource == nil || preview.SelectedSource.AssociationID != associationID ||
		preview.SelectedSource.LocationID != locationID || preview.SelectedSource.MediaVariantID != variantID || preview.SelectedSource.StreamIndex != 0 {
		t.Fatalf("eligible unselected association was not chosen automatically: %#v", preview.SelectedSource)
	}
	if len(preview.SourceCandidates) != 1 || preview.SourceCandidates[0].AssociationID != associationID || preview.SourceCandidates[0].Selected {
		t.Fatalf("automatic selection changed the persisted association decision: %#v", preview.SourceCandidates)
	}
	if len(preview.Blockers) != 0 {
		t.Fatalf("automatic eligible selection retained stale blockers: %#v", preview.Blockers)
	}
	if snapshot.Sources[0].Selected {
		t.Fatal("automatic preview mutated the persisted association decision")
	}
	choice := &FirstPublicationSourceChoice{LocationID: locationID, MediaVariantID: variantID, StreamIndex: 0}
	explicit, err := service.PreviewFirstSelected(context.Background(), releaseID, positionID, choice)
	if err != nil || explicit.SelectedSource == nil || explicit.SelectedSource.AssociationID != associationID || len(explicit.Blockers) != 0 {
		t.Fatalf("explicit eligible association choice = %#v, blockers=%v, %v", explicit.SelectedSource, explicit.Blockers, err)
	}
	if explicit.ContextDigest != preview.ContextDigest {
		t.Fatalf("automatic and explicit preview digests differ: %q != %q", preview.ContextDigest, explicit.ContextDigest)
	}
	if snapshot.Sources[0].Selected {
		t.Fatal("explicit preview mutated the persisted association decision")
	}
}

func TestFirstPublicationPreviewDigestMatchesAdmissionBuilderForCoverStates(t *testing.T) {
	releaseID, positionID := uuid.New(), uuid.New()
	caseSensitive := true
	runtime := settings.RuntimeSettings{
		PublicationFormat: "mka", PublicationPathTemplate: "Track",
		OutputDirectory: t.TempDir(), OutputCaseSensitive: &caseSensitive,
	}
	makeInput := func(state string, data []byte) persistence.PublicationAttemptCoverInput {
		input := persistence.PublicationAttemptCoverInput{ReleaseID: releaseID, Revision: 1, Mode: "automatic", State: state}
		if state == "value" {
			mime := "image/png"
			digest := sha256.Sum256(data)
			size := int64(len(data))
			generation := uuid.New()
			input.Generation, input.Bytes, input.MIME, input.SHA256, input.Size = &generation, data, &mime, digest[:], &size
			input.TransformVersion = persistence.PublicationCoverTransformVersion
			input.Derivative = publicationCoverDerivativeFixture(data)
		}
		return input
	}
	for _, state := range []string{"absent", "value"} {
		t.Run(state, func(t *testing.T) {
			input := makeInput(state, releaseCoverPNG(t))
			snapshot := &persistence.LibraryFirstPublicationContext{
				Library:             &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: uuid.New()},
				EffectiveCover:      persistence.EffectiveReleaseCoverSummary{Revision: input.Revision, Mode: input.Mode, State: input.State, Generation: input.Generation},
				EffectiveCoverInput: input,
				TemplateTokens:      map[string]string{"TRACK_NAME": "Track"},
			}
			service := newLibraryPublications(firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{format: "mka", template: "Track", caseSensitive: true}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
			preview, err := service.previewFirstCaptured(context.Background(), snapshot, runtime, nil, releaseID, positionID, nil, firstPublicationPreviewModeOrdinary)
			if err != nil {
				t.Fatal(err)
			}
			admission, err := buildFirstPublicationPreviewSelected(snapshot, runtime, nil, releaseID, positionID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if preview.CoverPlan == nil {
				t.Fatal("first publication preview omitted informational cover facts")
			}
			if preview.ContextDigest != admission.ContextDigest {
				t.Fatalf("preview digest %s does not match admission builder %s", preview.ContextDigest, admission.ContextDigest)
			}
			if state == "value" {
				// The informational FIRST cover derivative must not enter the
				// preview digest. A different selected image with the same
				// effective authority summary must keep the same digest.
				changed := *snapshot
				changed.EffectiveCoverInput = makeInput(state, releaseCoverPNGFilled(t, color.Black))
				changedPreview, err := service.previewFirstCaptured(context.Background(), &changed, runtime, nil, releaseID, positionID, nil, firstPublicationPreviewModeOrdinary)
				if err != nil {
					t.Fatal(err)
				}
				if changedPreview.CoverPlan == nil || changedPreview.CoverPlan.Derivative == nil || preview.CoverPlan.Derivative == nil ||
					changedPreview.CoverPlan.Derivative.SHA256 == preview.CoverPlan.Derivative.SHA256 {
					t.Fatal("changed cover derivative was not planned")
				}
				if changedPreview.ContextDigest != preview.ContextDigest {
					t.Fatal("FIRST cover derivative changed the preview digest")
				}
			}
		})
	}
}

func TestPreviewFirstShowsCoverFactsWithoutAcquiringThem(t *testing.T) {
	releaseID, positionID := uuid.New(), uuid.New()
	snapshot := &persistence.LibraryFirstPublicationContext{
		Library:             &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: uuid.New()},
		EffectiveCoverInput: persistence.PublicationAttemptCoverInput{ReleaseID: releaseID, Revision: 1, Mode: "automatic", State: "absent"},
		TemplateTokens:      map[string]string{},
	}
	acquisition := &artworkPreparationFixture{}
	service := newLibraryPublications(
		firstPreviewRepository{snapshot: snapshot}, firstPreviewSettings{format: "mka", template: "Track"}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"},
	).WithPublicationArtwork(acquisition)
	preview, err := service.PreviewFirst(context.Background(), releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	if preview.CoverPlan == nil || preview.CoverPlan.Derivation != "absent" || preview.CoverPlan.ReleaseID != releaseID.String() {
		t.Fatalf("first publication cover plan = %#v", preview.CoverPlan)
	}
	if acquisition.calls != 0 {
		t.Fatalf("read-only preview performed %d cover acquisitions", acquisition.calls)
	}
}

func TestPreviewFirstDoesNotRequirePrimaryArtistTokens(t *testing.T) {
	releaseID, positionID := uuid.New(), uuid.New()
	first, second := uuid.New(), uuid.New()
	base := &persistence.LibraryFirstPublicationContext{
		Library: &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: uuid.New()},
		ReleasePrimaryCredits: []librarymetadata.ArtistCredit{
			{ArtistID: first.String(), ArtistName: "One", CreditName: "One", JoinPhrase: " & "},
			{ArtistID: second.String(), ArtistName: "Two", CreditName: "Two"},
		},
	}
	run := func(template string) FirstPublicationPreview {
		t.Helper()
		preview, err := newLibraryPublications(
			firstPreviewRepository{snapshot: base}, firstPreviewSettings{format: "mka", template: template}, nil, tools.Platform{GOOS: "darwin", GOARCH: "arm64"},
		).PreviewFirst(context.Background(), releaseID, positionID)
		if err != nil {
			t.Fatal(err)
		}
		return preview
	}
	withoutPrimary := run("{ALBUM_ARTIST}/Album")
	if len(withoutPrimary.PathComponents) != 2 || withoutPrimary.PathComponents[0] != "One & Two" {
		t.Fatalf("full-credit template path = %#v", withoutPrimary.PathComponents)
	}
	if strings.Contains(strings.Join(withoutPrimary.Blockers, " "), "primary artist selection required") {
		t.Fatalf("unused ambiguous primary artist blocked preview: %#v", withoutPrimary.Blockers)
	}
	customTemplate := "{ALBUM_PRIMARY_ARTIST | ALBUM_ARTIST}/Album"
	if got := run(customTemplate).PathComponents; len(got) != 2 || got[0] != "One & Two" {
		t.Fatalf("requested ambiguous primary artist did not use template fallback: %#v", got)
	}
	base.SelectedReleasePrimaryArtistID = &second
	if got := run(customTemplate).PathComponents; len(got) != 2 || got[0] != "Two" {
		t.Fatalf("custom template did not use optional primary artist selection: %#v", got)
	}
	base.SelectedReleasePrimaryArtistID = nil
	base.ReleasePrimaryCredits = base.ReleasePrimaryCredits[:1]
	base.ReleasePrimaryCredits[0].JoinPhrase = ""
	base.TemplateTokens = map[string]string{}
	single := run("{ALBUM_PRIMARY_ARTIST}/{ALBUM_PRIMARY_ARTIST_ID}")
	if len(single.PathComponents) != 2 || single.PathComponents[0] != "One" || single.PathComponents[1] != first.String() {
		t.Fatalf("single-credit primary artist was not resolved lazily: %#v", single.PathComponents)
	}
}
