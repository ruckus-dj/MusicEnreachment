package service

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func currentFirstPhysicalSourceReady(ctx context.Context, input *persistence.PublicationAudioInput) (bool, error) {
	if input == nil {
		return false, errors.New("current first publication source witness is unavailable")
	}
	_, err := resolveSimpleAudioSourcePath(ctx, input.ConfiguredRootPath, input.RelativePath, input.SizeBytes, input.MTime)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, sourcefs.ErrNotRegular) || errors.Is(err, sourcefs.ErrLink) ||
		errors.Is(err, errHeldPublicationSourceStamp) {
		return false, nil
	}
	return err == nil, err
}

func currentFirstPublicationNamespace(snapshot *persistence.LibraryFirstPublicationContext, runtime settings.RuntimeSettings, preview FirstPublicationPreview) (*persistence.CurrentFirstPublicationNamespace, error) {
	candidates, err := firstPublicationNamespaceCandidates(snapshot, runtime.PublicationPathTemplate, preview.PathComponents, preview.ReleaseID, preview.PositionID)
	if err != nil {
		return nil, err
	}
	return &persistence.CurrentFirstPublicationNamespace{OutputRoot: filepath.Clean(runtime.OutputDirectory), Rendered: candidates}, nil
}

// planCurrentFirstExecution operates only on the guarded database snapshot.
// The lyrics reader retrieves an exact saved fact in that same transaction.
func (executor *PublicationExecutor) planCurrentFirstExecution(ctx context.Context, scope persistence.CurrentFirstPublicationScope, snapshot persistence.FirstPublicationAdmissionSnapshot, intent persistence.CurrentFirstPublicationIntent, readLyrics persistence.CurrentFirstLyricsReader) (*persistence.CurrentFirstPublicationPlan, error) {
	if scope.ExplicitReleaseID != [16]byte{} {
		return executor.planExplicitFirstExecution(ctx, scope, snapshot, intent, readLyrics)
	}
	if snapshot.Settings[settings.PublicationAutoCompleteAlbumsKey] != "true" {
		return nil, nil
	}
	runtime, err := settings.ParsePublicationPlanningValues(snapshot.Settings)
	if err != nil {
		return nil, err
	}
	format := publication.AudioPublicationFormat(runtime.PublicationFormat)
	library := *snapshot.Context.Library
	// The guarded repository has already proved that our own attempt is
	// CURRENT's only contender. Do not treat it as a new-admission blocker.
	library.ActiveAttempt = nil
	track := *snapshot.Context
	track.Library = &library
	choice, err := currentAutomaticAlbumSourceChoice(&track, format, &scope.Album, scope.PositionID)
	if errors.Is(err, ErrAutomaticAlbumCurrentManualSourceRequired) {
		return nil, persistence.ErrCurrentFirstPublicationManualTakeover
	}
	if errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	selected := firstPublicationSourceForChoice(&track, choice)
	if selected == nil || selected.AssociationID != scope.AssociationID || !selected.Selected {
		if selected != nil && selected.Selected && selected.AssociationID != [16]byte{} && scope.AssociationID != [16]byte{} {
			deliverydiagnostic.ReportInputDifference(ctx, "source_association", true, true, selected.AssociationID != scope.AssociationID)
		}
		return nil, nil
	}
	var installation *persistence.ToolInstallation
	for i := range snapshot.Installations {
		if snapshot.Installations[i].ID.String() == runtime.ActiveFFmpegInstallation {
			installation = &snapshot.Installations[i]
			break
		}
	}
	tools, err := selectedFFmpegPairFromInstallation(installation, executor.platform)
	if err != nil || !filepath.IsAbs(runtime.OutputDirectory) || !filepath.IsAbs(runtime.ToolsDirectory) {
		return nil, nil
	}
	preview, err := buildFirstPublicationPreviewSelected(&track, runtime, tools, scope.Album.ReleaseID, scope.PositionID, &choice)
	if err != nil {
		return nil, err
	}
	if len(preview.Blockers) != 0 || preview.Transform == nil {
		return nil, nil
	}
	namespace, err := currentFirstPublicationNamespace(&track, runtime, preview)
	if err != nil {
		return nil, err
	}
	lyrics, lookup, ready, err := currentAutomaticAlbumLyrics(&track, selected, runtime.LRCLIBEnabled, runtime.LyricsMode)
	if err != nil {
		return nil, err
	}
	var lookupKey string
	if lookup != nil {
		lookupKey = persistence.PublicationLyricsKey(*lookup, runtime.LyricsMode)
		result, err := readLyrics(lookupKey)
		switch {
		case err != nil:
			return nil, err
		case result != nil:
			lyrics, err = result.Prepared(runtime.LyricsMode)
			if err != nil {
				return nil, err
			}
		case scope.Album.ExhaustedLyrics[scope.PositionID] == lookupKey:
			lyrics.WarningCode = "lyrics_lookup_failed"
		default:
			return nil, nil
		}
		ready = true
	}
	if !ready {
		return nil, nil
	}
	return &persistence.CurrentFirstPublicationPlan{
		Namespace: *namespace, ToolsRoot: filepath.Clean(runtime.ToolsDirectory),
		Source: selected.Selection, Lyrics: lyrics, LyricsLookupKey: lookupKey,
		Inputs: persistence.PublicationInputs{
			Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
			IntentKind: "audio", SourceAuthorityMode: "automatic", Format: format,
			Audio: audioInputCopy(&selected.Input), DesiredTags: cloneDesiredPublicationTags(preview.DesiredTags.Tags),
			InitialLyrics: initialLyricsAuthorityInput(&track), Tools: tools,
		},
	}, nil
}

func (executor *PublicationExecutor) planExplicitFirstExecution(ctx context.Context, scope persistence.CurrentFirstPublicationScope, snapshot persistence.FirstPublicationAdmissionSnapshot, intent persistence.CurrentFirstPublicationIntent, readLyrics persistence.CurrentFirstLyricsReader) (*persistence.CurrentFirstPublicationPlan, error) {
	runtime, err := settings.ParsePublicationPlanningValues(snapshot.Settings)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(runtime.OutputDirectory) || filepath.Clean(runtime.OutputDirectory) != scope.Namespace.OutputRoot || !filepath.IsAbs(runtime.ToolsDirectory) {
		return nil, nil
	}
	var selected *persistence.FirstPublicationSource
	for i := range snapshot.Context.Sources {
		source := &snapshot.Context.Sources[i]
		if source.Selected && source.AssociationID == scope.AssociationID &&
			source.Selection.RootID == intent.Audio.RootID && source.Selection.LocationID == intent.Audio.LocationID &&
			source.Selection.MediaVariantID == intent.Audio.MediaVariantID && source.Selection.WorkID == intent.Audio.WorkID &&
			source.Quality.StreamIndex == intent.Audio.AudioFacts.StreamIndex {
			selected = source
			break
		}
	}
	if selected == nil {
		return nil, nil
	}
	format := publication.AudioPublicationFormat(runtime.PublicationFormat)
	transform, err := publication.PlanAudioTransform(format, selected.Quality.AudioSourceFacts())
	confirmedTransform, confirmedErr := publication.PlanAudioTransform(intent.Format, intent.Audio.AudioFacts.AudioSourceFacts())
	if err != nil || confirmedErr != nil || transform.Extension != confirmedTransform.Extension {
		return nil, nil
	}
	var installation *persistence.ToolInstallation
	for i := range snapshot.Installations {
		if snapshot.Installations[i].ID.String() == runtime.ActiveFFmpegInstallation {
			installation = &snapshot.Installations[i]
			break
		}
	}
	tools, err := selectedFFmpegPairFromInstallation(installation, executor.platform)
	if err != nil {
		return nil, nil
	}
	tags := persistence.WithFirstPublicationTitle(snapshot.Context).Tags
	tags.OutputContainer = transform.OutputContainer
	audio := audioInputCopy(&selected.Input)
	var sourceTags map[string][]string
	if audio.AnalysedMetadata != nil {
		sourceTags = audio.AnalysedMetadata.Tags
	}
	projection, err := publication.ProjectSelectedSourceTags(tags, sourceTags, transform.Action)
	if err != nil {
		return nil, err
	}
	authority := initialLyricsAuthorityInput(snapshot.Context)
	lyrics, lookupKey, ready, err := planExplicitFirstLyrics(ctx, authority, audio, sourceTags, runtime.LRCLIBEnabled, runtime.LyricsMode, intent, readLyrics)
	if err != nil || !ready {
		return nil, err
	}
	return &persistence.CurrentFirstPublicationPlan{
		Namespace: scope.Namespace, ToolsRoot: filepath.Clean(runtime.ToolsDirectory),
		Source: selected.Selection, Lyrics: lyrics, LyricsLookupKey: lookupKey,
		Inputs: persistence.PublicationInputs{
			Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
			IntentKind: "audio", SourceAuthorityMode: intent.SourceMode, Format: format, Audio: audio,
			DesiredTags: cloneDesiredPublicationTags(projection.Tags), InitialLyrics: authority, Tools: tools,
		},
	}, nil
}

func planExplicitFirstLyrics(ctx context.Context, authority *persistence.PublicationInitialLyricsInput, audio *persistence.PublicationAudioInput, sourceTags map[string][]string, enabled bool, mode string, intent persistence.CurrentFirstPublicationIntent, readLyrics persistence.CurrentFirstLyricsReader) (persistence.PublicationPreparedLyrics, string, bool, error) {
	empty := persistence.PublicationPreparedLyrics{Source: "none"}
	if field := authority.Desired; field != nil {
		if field.Authority == librarymetadata.AuthorityManual || field.Provenance.Kind == librarymetadata.ProvenanceManual {
			var plan FirstPublicationLyricsPlan
			applyFirstPublicationManualLyrics(&plan, field)
			switch plan.State {
			case "absent":
				return empty, "", true, nil
			case "value":
				return persistence.PublicationPreparedLyrics{Source: "manual", Lyrics: plan.Lyrics, SHA256: plan.SHA256}, "", true, nil
			default:
				return empty, "", false, nil
			}
		}
		if field.State == librarymetadata.StateExplicitEmpty {
			return empty, "", true, nil
		}
	}
	lookup := audio.LyricsLookupMetadata()
	if !enabled || firstPublicationLyricsProviderReason(enabled, lookup) != "" {
		// With provider access disabled this computes only the source-tag result.
		result, err := (*PublicationLyricsResolver)(nil).ResolveWithEnabled(ctx, PublicationLyricsResolutionRequest{
			SelectedSourceTags: sourceTags, Metadata: lookup, LyricsMode: mode,
		}, false)
		if enabled && result.Source == "none" && result.WarningCode == "" {
			result.WarningCode = "lyrics_lookup_metadata_incomplete"
		}
		return persistence.PublicationPreparedLyrics{Mode: mode, Source: result.Source, Lyrics: result.Lyrics, SHA256: result.SHA256, WarningCode: result.WarningCode}, "", err == nil, err
	}
	if text, warning := sourceLyricsForMode(sourceTags, mode); text != "" || warning != "" {
		if text != "" {
			return persistence.PublicationPreparedLyrics{Mode: mode, Source: "source", Lyrics: text, SHA256: lyricsSHA256(text)}, "", true, nil
		}
		empty.WarningCode = "lyrics_source_ambiguous"
		return empty, "", true, nil
	}
	key := persistence.PublicationLyricsKey(lookup, mode)
	result, err := readLyrics(key)
	if err != nil {
		return empty, "", false, err
	}
	if result != nil {
		prepared, err := result.Prepared(mode)
		return prepared, key, err == nil, err
	}
	binding := persistence.PublicationFirstLyricsInputDigest(persistence.PublicationAssetCurrentInput{
		InitialLyrics: authority, Metadata: audio.AnalysedMetadata, LyricsMatch: audio.LyricsMatch, LRCLIBEnabled: enabled, LyricsMode: mode,
	})
	if intent.PreparedLyrics != nil && intent.PreparedLyrics.InputDigest == binding &&
		(intent.PreparedLyrics.Source == "lrclib" || intent.PreparedLyrics.Source == "none") {
		return *intent.PreparedLyrics, key, true, nil
	}
	return empty, "", false, persistence.ErrCurrentFirstPublicationLyricsNeedPreparation
}
