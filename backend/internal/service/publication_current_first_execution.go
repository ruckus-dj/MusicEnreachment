package service

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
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
func (executor *PublicationExecutor) planCurrentFirstExecution(ctx context.Context, scope persistence.CurrentFirstPublicationScope, snapshot persistence.FirstPublicationAdmissionSnapshot, readLyrics persistence.CurrentFirstLyricsReader) (*persistence.CurrentFirstPublicationPlan, error) {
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
	lyrics, lookup, ready, err := currentAutomaticAlbumLyrics(&track, selected, runtime.LRCLIBEnabled)
	if errors.Is(err, ErrAutomaticAlbumCurrentManualLyricsRequired) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lookupKey string
	if lookup != nil {
		lookupKey = lookup.ExactLookupKey()
		result, err := readLyrics(lookupKey)
		if err != nil || result == nil {
			return nil, err
		}
		lyrics, err = result.Prepared()
		if err != nil {
			return nil, err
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
