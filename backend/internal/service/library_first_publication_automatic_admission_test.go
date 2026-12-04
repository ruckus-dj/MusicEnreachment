package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestAutomaticFirstSourceChoiceUsesOnlySuitableSingleAudioCandidates(t *testing.T) {
	firstLocation, secondLocation := uuid.New(), uuid.New()
	firstVariant, secondVariant := uuid.New(), uuid.New()
	channels := 2
	lossless := false
	snapshot := &persistence.LibraryFirstPublicationContext{Sources: []persistence.FirstPublicationSource{
		{Selection: persistence.PublicationSourceSelection{LocationID: firstLocation, MediaVariantID: firstVariant}, Selected: true, Quality: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "aac", Lossless: &lossless, Channels: &channels}, ChannelLayout: "stereo", AudioStreamCount: 1},
		{Selection: persistence.PublicationSourceSelection{LocationID: secondLocation, MediaVariantID: secondVariant}, Selected: true, Quality: persistence.PersistedAudioFacts{StreamIndex: 1, Codec: "aac", Lossless: &lossless, Channels: &channels}, ChannelLayout: "stereo", AudioStreamCount: 2, RequiresExplicitStreamSelection: true},
	}}
	choice, err := automaticFirstSourceChoice(snapshot, publication.AudioFormatMKA)
	if err != nil {
		t.Fatalf("automaticFirstSourceChoice() error = %v", err)
	}
	if choice.LocationID != firstLocation || choice.MediaVariantID != firstVariant || choice.StreamIndex != 0 {
		t.Fatalf("selected %#v, want the sole suitable single-stream candidate", choice)
	}
}

func TestAutomaticFirstSourceChoiceUsesEligibleUnselectedSources(t *testing.T) {
	channels := 2
	lossless, lossy := true, false
	bitDepth, sampleRate := 24, 96000
	selected := persistence.FirstPublicationSource{
		Selected: true, Selection: persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: uuid.New()},
		Quality: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "aac", Lossless: &lossy, Channels: &channels}, ChannelLayout: "stereo", AudioStreamCount: 1,
	}
	unselected := persistence.FirstPublicationSource{
		Selected: false, Selection: persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: uuid.New()},
		Quality: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels,
			BitDepth: &bitDepth, SampleRate: &sampleRate}, ChannelLayout: "stereo", AudioStreamCount: 1,
	}
	snapshot := &persistence.LibraryFirstPublicationContext{Sources: []persistence.FirstPublicationSource{selected, unselected}, DefaultSourceBlockers: []string{"selected source root unavailable"}}
	choice, err := automaticFirstSourceChoice(snapshot, publication.AudioFormatMKA)
	if err != nil {
		t.Fatalf("automaticFirstSourceChoice() error = %v", err)
	}
	if choice.LocationID != unselected.Selection.LocationID || choice.MediaVariantID != unselected.Selection.MediaVariantID || choice.StreamIndex != 0 {
		t.Fatalf("automatic choice = %#v, want the eligible unselected source proven better by SelectQuality", choice)
	}
	if !snapshot.Sources[0].Selected || snapshot.Sources[1].Selected {
		t.Fatalf("automatic choice mutated persisted association decisions: %#v", snapshot.Sources)
	}
}

type automaticAdmissionServiceRepository struct {
	firstPreviewRepository
	authoritative *persistence.LibraryFirstPublicationContext
	settings      map[string]string
	installation  *persistence.ToolInstallation
	manualCalls   int
	lastFirst     *persistence.FirstPublicationAdmission
}

type automaticAlbumPrerequisiteFixture struct {
	request  persistence.PublicationAutoAlbumRequest
	inputs   []persistence.AutomaticAlbumPositionInput
	begins   int
	marks    int
	applyID  uuid.UUID
	delivery uuid.UUID
	edition  uuid.UUID
	markErr  error
	onMark   func(uuid.UUID) error
}

func (fixture *automaticAlbumPrerequisiteFixture) BeginAutomaticAlbumPrerequisites(_ context.Context, request persistence.PublicationAutoAlbumRequest, inputs []persistence.AutomaticAlbumPositionInput, _ persistence.RiverInserter) error {
	fixture.begins++
	fixture.request = request
	fixture.inputs = inputs
	return nil
}

func (fixture *automaticAlbumPrerequisiteFixture) MarkAutomaticAlbumCoverReady(_ context.Context, applyID, delivery, edition uuid.UUID, _ persistence.RiverInserter) error {
	fixture.marks++
	fixture.applyID, fixture.delivery, fixture.edition = applyID, delivery, edition
	if fixture.onMark != nil {
		return fixture.onMark(edition)
	}
	return fixture.markErr
}

type automaticAlbumAdmissionRepository struct {
	*automaticAdmissionServiceRepository
	*automaticAlbumPrerequisiteFixture
}

func (repository *automaticAdmissionServiceRepository) AdmitFirstPublicationFromPreview(_ context.Context, first persistence.FirstPublicationAdmission, _ persistence.RiverInserter) (uuid.UUID, error) {
	repository.manualCalls++
	repository.lastFirst = &first
	_, err := first.PrepareFirst(context.Background(), persistence.FirstPublicationAdmissionSnapshot{
		Context: repository.authoritative, Settings: repository.settings,
		Installations: []persistence.ToolInstallation{*repository.installation},
	}, first.PublicationAdmission)
	return uuid.New(), err
}

func automaticAdmissionFixture(t *testing.T) (*automaticAdmissionServiceRepository, firstPreviewSettings, uuid.UUID, uuid.UUID, persistence.PublicationReconciliationDeliveryGuard) {
	t.Helper()
	releaseID, positionID, epoch := uuid.New(), uuid.New(), uuid.New()
	installationID := uuid.New()
	verifiedAt := time.Unix(1, 0).UTC()
	installation := &persistence.ToolInstallation{
		ID: installationID, PackageKind: "ffmpeg", PlatformGOOS: "darwin", PlatformGOARCH: "arm64",
		RelativePath: "ffmpeg", State: "ready", VerifiedAt: &verifiedAt,
		Version:                      "ffmpeg 7.0.0 + ffprobe 7.0.0",
		ExecutableVerificationOutput: json.RawMessage(`{"ffmpeg":"ffmpeg version 7.0.0 verified","ffprobe":"ffprobe version 7.0.0 verified"}`),
	}
	makeSource := func(location, variant uuid.UUID, codec string, lossless bool, streamCount int) persistence.FirstPublicationSource {
		channels := 2
		root, work := uuid.New(), uuid.New()
		sourceRoot := t.TempDir()
		mtime := time.Unix(2, 0).UTC()
		source := persistence.FirstPublicationSource{
			Selection: persistence.PublicationSourceSelection{RootID: root, LocationID: location, WorkID: work, MediaVariantID: variant,
				ConfiguredPath: sourceRoot, InventoryPath: sourceRoot, RelativePath: "track.flac", SizeBytes: 10, MTime: mtime},
			AssociationID: uuid.New(), Selected: true,
			Input: persistence.PublicationAudioInput{RootID: root, LocationID: location, WorkID: work, MediaVariantID: variant,
				ProbeResultID: uuid.New(), ConfiguredRootPath: sourceRoot, InventoryRootPath: sourceRoot, RelativePath: "track.flac", SizeBytes: 10,
				MTime: mtime, AnalysisPolicyVersion: 1, FFProbeVersion: "7.0.0"},
			Quality: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: codec, Lossless: &lossless, Channels: &channels,
				Container: publication.AudioContainerFLAC, SupportedSourceContainer: true},
			ChannelLayout:    "stereo",
			AudioStreamCount: streamCount, RequiresExplicitStreamSelection: streamCount != 1,
		}
		source.Input.AudioFacts = source.Quality
		return source
	}
	first := makeSource(uuid.New(), uuid.New(), "flac", true, 1)
	second := makeSource(uuid.New(), uuid.New(), "aac", false, 1)
	makeSnapshot := func(sources []persistence.FirstPublicationSource) *persistence.LibraryFirstPublicationContext {
		associations := make([]persistence.PublicationSourceAssociation, 0, len(sources))
		for _, source := range sources {
			associations = append(associations, persistence.PublicationSourceAssociation{
				ID: source.AssociationID, TrackID: uuid.New(), MediaVariantID: source.Selection.MediaVariantID,
				Selected: source.Selected, Compatible: true, DecisionMethod: "manual", Metadata: json.RawMessage(`{}`), UpdatedAt: time.Unix(3, 0).UTC(),
			})
		}
		return &persistence.LibraryFirstPublicationContext{
			Library:        &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: epoch},
			TemplateTokens: map[string]string{"ALBUM_PRIMARY_ARTIST": "Artist", "TRACK_NAME": "Track"},
			Tags: publication.TagProjectionInput{Release: publication.ReleaseTags{Title: "Album", Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}},
				Position: publication.PositionTags{Title: "Track", Artist: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}}},
			ReleasePrimaryCredits: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Artist"}}, Sources: sources, SourceAssociations: associations,
		}
	}
	base := makeSnapshot([]persistence.FirstPublicationSource{first, second})
	outputDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(outputDir); err == nil {
		outputDir = resolved
	}
	runtime := firstPreviewSettings{format: "mka", template: "{TRACK_NAME}.{EXT}", output: outputDir, caseSensitive: true, ffmpeg: installationID.String(), fpcalc: uuid.Nil.String()}
	repository := &automaticAdmissionServiceRepository{
		firstPreviewRepository: firstPreviewRepository{snapshot: base}, authoritative: base, installation: installation,
		settings: map[string]string{settings.OutputDirectoryKey: runtime.output, settings.PublicationFormatKey: "mka",
			settings.PublicationPathTemplateKey: runtime.template, settings.OutputCaseSensitiveKey: "true",
			settings.ActiveFFmpegInstallationKey: installationID.String()},
	}
	guard := persistence.PublicationReconciliationDeliveryGuard{OperationID: uuid.New(), PositionID: positionID, OutputEpoch: epoch, ClaimToken: uuid.New(), RiverJobID: 1, RiverAttempt: 1, ApplicationAttempt: 1, DeliveryEpoch: 1}
	return repository, runtime, releaseID, positionID, guard
}

func TestAutomaticAlbumAdmissionEnrollsLyricsBeforeCover(t *testing.T) {
	repository, runtime, releaseID, positionID, guard := automaticAdmissionFixture(t)
	repository.snapshot.EffectiveCover = persistence.EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"}
	repository.authoritative.EffectiveCover = repository.snapshot.EffectiveCover
	repository.snapshot.Sources[0].Selected = true
	repository.snapshot.Sources[1].Selected = false
	for index := range repository.snapshot.SourceAssociations {
		repository.snapshot.SourceAssociations[index].DecisionMethod = "automatic"
		repository.snapshot.SourceAssociations[index].Selected = index == 0
	}
	request := persistence.PublicationAutoAlbumRequest{
		ApplyOperationID: uuid.New(), Delivery: uuid.New(), OutputEpoch: guard.OutputEpoch, ReleaseID: releaseID,
		Scope: []persistence.PublicationAutoAlbumPosition{{PositionID: positionID, WorkIDs: []uuid.UUID{repository.snapshot.Sources[0].Input.WorkID}}},
	}
	edition := uuid.New()
	repository.snapshot.ArtworkEditionMBID = edition
	prerequisites := &automaticAlbumPrerequisiteFixture{}
	acquisition := &artworkPreparationFixture{onReady: func() {
		if prerequisites.begins != 1 || prerequisites.marks != 0 {
			t.Fatalf("during cover: begins=%d marks=%d", prerequisites.begins, prerequisites.marks)
		}
	}}
	service := newLibraryPublications(&automaticAlbumAdmissionRepository{repository, prerequisites}, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationArtwork(acquisition)
	err := service.AdmitAutomaticAlbum(context.Background(), request)
	if acquisition.calls != 1 || len(acquisition.releases) != 1 || acquisition.releases[0] != releaseID {
		t.Fatalf("cover acquisition calls/releases = %d/%v", acquisition.calls, acquisition.releases)
	}
	if !errors.Is(err, ErrAutomaticAlbumPrerequisitesPending) {
		t.Fatalf("automatic album result = %v, want prerequisites pending", err)
	}
	if prerequisites.request.ApplyOperationID != request.ApplyOperationID || prerequisites.request.Delivery != request.Delivery ||
		len(prerequisites.inputs) != 1 || prerequisites.inputs[0].PositionID != positionID ||
		prerequisites.inputs[0].Fingerprint == "" || len(prerequisites.inputs[0].LyricsInput) == 0 ||
		prerequisites.marks != 1 || prerequisites.applyID != request.ApplyOperationID ||
		prerequisites.delivery != request.Delivery || prerequisites.edition != edition || repository.manualCalls != 0 {
		t.Fatalf("prerequisites = %#v, manual calls = %d", prerequisites, repository.manualCalls)
	}

	*prerequisites = automaticAlbumPrerequisiteFixture{}
	acquisition = &artworkPreparationFixture{err: ErrProviderArtworkPending}
	service.WithPublicationArtwork(acquisition)
	err = service.AdmitAutomaticAlbum(t.Context(), request)
	if !errors.Is(err, ErrProviderArtworkPending) || acquisition.calls != 1 {
		t.Fatalf("while artwork is pending: calls=%d, error=%v; want stop before position admission", acquisition.calls, err)
	}
	if prerequisites.begins != 1 || prerequisites.marks != 0 || repository.manualCalls != 0 {
		t.Fatalf("pending cover: begins=%d marks=%d admissions=%d", prerequisites.begins, prerequisites.marks, repository.manualCalls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	acquisition = &artworkPreparationFixture{}
	service.WithPublicationArtwork(acquisition)
	if err := service.AdmitAutomaticAlbum(ctx, request); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled automatic album error = %v", err)
	}
	if acquisition.calls != 0 {
		t.Fatalf("canceled cover acquisition calls = %d, want no provider work", acquisition.calls)
	}
}

type albumCoverPreparationRepository struct {
	firstPreviewRepository
	automaticAlbumPrerequisiteFixture
	snapshots map[uuid.UUID]*persistence.LibraryFirstPublicationContext
}

func (repository *albumCoverPreparationRepository) ReadLibraryFirstPublicationContext(_ context.Context, _, positionID uuid.UUID) (*persistence.LibraryFirstPublicationContext, error) {
	return repository.snapshots[positionID], nil
}

func (repository *albumCoverPreparationRepository) AdmitFirstPublicationFromPreview(context.Context, persistence.FirstPublicationAdmission, persistence.RiverInserter) (uuid.UUID, error) {
	return uuid.Nil, persistence.ErrPublicationAdmissionConflict
}

func TestAutomaticAlbumPreparesCoverFromNextEligiblePosition(t *testing.T) {
	releaseID, epochID := uuid.New(), uuid.New()
	activePosition, eligiblePosition := uuid.New(), uuid.New()
	makeSnapshot := func(positionID uuid.UUID, active bool) *persistence.LibraryFirstPublicationContext {
		workID := uuid.New()
		lossless := true
		channels := 2
		source := persistence.FirstPublicationSource{
			Selection:     persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: uuid.New(), WorkID: workID},
			AssociationID: uuid.New(), Selected: true,
			Input: persistence.PublicationAudioInput{WorkID: workID},
			Quality: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels,
				Container: publication.AudioContainerFLAC, SupportedSourceContainer: true},
			ChannelLayout: "stereo", AudioStreamCount: 1,
		}
		snapshot := &persistence.LibraryFirstPublicationContext{
			Library:        &persistence.LibraryPublicationContext{ReleaseID: releaseID, PositionID: positionID, ActiveEpoch: epochID},
			EffectiveCover: persistence.EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"},
			Sources:        []persistence.FirstPublicationSource{source},
			SourceAssociations: []persistence.PublicationSourceAssociation{{
				ID: source.AssociationID, MediaVariantID: source.Selection.MediaVariantID, Selected: true,
				Compatible: true, DecisionMethod: "automatic",
			}},
		}
		if active {
			snapshot.Library.ActiveAttempt = &persistence.LibraryPublicationOperation{}
		}
		return snapshot
	}
	active, eligible := makeSnapshot(activePosition, true), makeSnapshot(eligiblePosition, false)
	repository := &albumCoverPreparationRepository{snapshots: map[uuid.UUID]*persistence.LibraryFirstPublicationContext{
		activePosition: active, eligiblePosition: eligible,
	}}
	request := persistence.PublicationAutoAlbumRequest{
		OutputEpoch: epochID, ReleaseID: releaseID,
		Scope: []persistence.PublicationAutoAlbumPosition{
			{PositionID: activePosition, WorkIDs: []uuid.UUID{active.Sources[0].Input.WorkID}},
			{PositionID: eligiblePosition, WorkIDs: []uuid.UUID{eligible.Sources[0].Input.WorkID}},
		},
	}
	acquisition := &artworkPreparationFixture{}
	service := newLibraryPublications(repository, firstPreviewSettings{format: "mka"}, libraryPublicationsTestRiver{}, tools.Platform{}).WithPublicationArtwork(acquisition)
	if err := service.AdmitAutomaticAlbum(context.Background(), request); !errors.Is(err, ErrAutomaticAlbumPrerequisitesPending) {
		t.Fatalf("automatic album result = %v", err)
	}
	if acquisition.calls != 1 || len(acquisition.releases) != 1 || acquisition.releases[0] != releaseID {
		t.Fatalf("cover acquisition calls/releases = %d/%v", acquisition.calls, acquisition.releases)
	}
	if len(repository.inputs) != 1 || repository.inputs[0].PositionID != eligiblePosition {
		t.Fatalf("enrolled positions = %#v", repository.inputs)
	}
}

func TestManualFirstAdmissionRemainsOnPublicConfirmationPath(t *testing.T) {
	repository, runtime, releaseID, positionID, guard := automaticAdmissionFixture(t)
	artistMBID := uuid.NewString()
	repository.snapshot.ReleasePrimaryCredits[0].MBID = &artistMBID
	discography := &manualDiscographyFixture{completeErr: errors.New("discography unavailable")}
	service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithArtistDiscography(discography)
	choice, err := automaticFirstSourceChoice(repository.snapshot, publication.AudioFormatMKA)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := buildFirstPublicationPreviewSelected(repository.snapshot, settings.RuntimeSettings{
		PublicationFormat: runtime.format, PublicationPathTemplate: runtime.template, OutputDirectory: runtime.output,
		OutputCaseSensitive: &runtime.caseSensitive, ActiveFFmpegInstallation: runtime.ffmpeg, ActiveFPCalcInstallation: runtime.fpcalc,
	}, []persistence.SourceAnalysisToolSelection{{PackageKind: "ffmpeg", InstallationID: repository.installation.ID, RelativePath: "ffmpeg", Executable: "ffmpeg", Version: "ffmpeg 7.0.0 + ffprobe 7.0.0", VersionBanner: "ffmpeg version 7.0.0 verified"},
		{PackageKind: "ffmpeg", InstallationID: repository.installation.ID, RelativePath: "ffmpeg", Executable: "ffprobe", Version: "ffmpeg 7.0.0 + ffprobe 7.0.0", VersionBanner: "ffprobe version 7.0.0 verified"}}, releaseID, positionID, &choice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finalizeFirstPublicationNamespace(context.Background(), repository.snapshot, runtime.output, runtime.template, &preview); err != nil {
		t.Fatal(err)
	}
	_, err = service.AdmitFirst(context.Background(), releaseID, positionID, FirstPublicationConfirmation{PreviewDigest: preview.ContextDigest, ExpectedEpoch: guard.OutputEpoch, SourceChoice: &choice})
	if err != nil {
		t.Fatalf("manual admission: %v", err)
	}
	if repository.manualCalls != 1 {
		t.Fatalf("manual calls = %d", repository.manualCalls)
	}
	if discography.startCalls != 0 || discography.ensureCalls != 0 {
		t.Fatalf("publication requested discography: start=%d, ensure=%d", discography.startCalls, discography.ensureCalls)
	}
	if repository.lastFirst == nil || repository.lastFirst.SourceSelection == nil || repository.lastFirst.SourceSelection.AssociationID != preview.SelectedSource.AssociationID {
		t.Fatalf("explicit manual source intent = %#v", repository.lastFirst)
	}
}

func TestAutomaticFirstSourceChoiceRequiresUnambiguousQualityWinner(t *testing.T) {
	makeSource := func(channelCount int) persistence.FirstPublicationSource {
		channels := channelCount
		lossless := false
		return persistence.FirstPublicationSource{Selection: persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: uuid.New()}, Selected: true, Quality: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "aac", Lossless: &lossless, Channels: &channels}, ChannelLayout: "stereo", AudioStreamCount: 1}
	}
	snapshot := &persistence.LibraryFirstPublicationContext{Sources: []persistence.FirstPublicationSource{makeSource(2), makeSource(6)}}
	if _, err := automaticFirstSourceChoice(snapshot, publication.AudioFormatMKA); err == nil {
		t.Fatal("automaticFirstSourceChoice() accepted tied quality candidates")
	}
}
