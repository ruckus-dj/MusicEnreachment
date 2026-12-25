package service

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type currentSourceRepublishStarter interface {
	StartCurrentSourceRepublish(context.Context, persistence.PublicationDeliveryGuard, bool) (*persistence.CurrentSourceRepublishStart, error)
	CompleteUnchangedCurrentSourceRepublish(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationFileIdentity) (bool, error)
}

type sourceRepublishLyricsPending struct {
	lookup persistence.PublicationLyricsLookupStart
}

func (*sourceRepublishLyricsPending) Error() string {
	return "current source republish lyrics need preparation"
}

func (executor *PublicationExecutor) enqueueSourceRepublishLyrics(ctx context.Context, pending *sourceRepublishLyricsPending) error {
	repository, ok := executor.repository.(interface {
		StartPublicationLyricsLookup(context.Context, persistence.PublicationLyricsLookupStart, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (*persistence.PublicationLyricsLookup, error)
	})
	if !ok || executor.candidateJobs == nil {
		return errors.New("source republish lyrics preparation is unavailable")
	}
	start := pending.lookup
	start.OperationID = uuid.New()
	if _, err := repository.StartPublicationLyricsLookup(ctx, start, executor.candidateJobs,
		publication.LyricsPreparationArgs{OperationID: start.OperationID}, nil); err != nil {
		return err
	}
	// Release the publication slot. The next River delivery rereads the
	// same command against current state and the independently saved result.
	return pending
}

func (executor *PublicationExecutor) planCurrentSourceRepublish(ctx context.Context, snapshot persistence.FirstPublicationAdmissionSnapshot, admitted persistence.PublicationInputs, target string, readLyrics func(string) (*persistence.PublicationLyricsLookup, error)) (*persistence.CurrentSourceRepublishStart, error) {
	command := admitted.SourceRepublish
	track := snapshot.Context
	runtime, err := settings.ParsePublicationPlanningValues(snapshot.Settings)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(runtime.OutputDirectory) || filepath.Clean(runtime.OutputDirectory) != command.OutputRoot ||
		!filepath.IsAbs(runtime.ToolsDirectory) {
		return nil, nil
	}
	var selected *persistence.FirstPublicationSource
	for i := range track.Sources {
		source := &track.Sources[i]
		if source.Selected && source.AssociationID == command.Association.ID &&
			source.Selection.RootID == admitted.Audio.RootID && source.Selection.WorkID == admitted.Audio.WorkID &&
			source.Selection.LocationID == command.Association.LocationID && source.Selection.MediaVariantID == command.Association.MediaVariantID &&
			source.Quality.StreamIndex == admitted.Audio.AudioFacts.StreamIndex {
			selected = source
			break
		}
	}
	if selected == nil {
		return nil, nil
	}
	format := publication.AudioPublicationFormat(runtime.PublicationFormat)
	transform, err := publication.PlanAudioTransform(format, selected.Quality.AudioSourceFacts())
	confirmedTransform, confirmedErr := publication.PlanAudioTransform(admitted.Format, admitted.Audio.AudioFacts.AudioSourceFacts())
	if err != nil || confirmedErr != nil || transform.Extension != confirmedTransform.Extension {
		return nil, nil
	}
	tags := withFirstPublicationTitle(track).Tags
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

	lyricsAuthority := initialLyricsAuthorityInput(track)
	lookup := publicationRepublishLyricsLookup(audio.AnalysedMetadata, runtime.LRCLIBEnabled, runtime.LyricsMode)
	var key string
	var prepared *persistence.PublicationLyricsLookup
	if lookup.Enabled {
		key, err = publicationLyricsLookupKey(track.Library.ReleaseID, track.Library.PositionID, track.Library.Current, selected, lookup)
		if err != nil {
			return nil, err
		}
		prepared, err = readLyrics(key)
		if err != nil {
			return nil, err
		}
	}
	lyrics, err := planFirstPublicationLyrics(ctx, selected, lyricsAuthority, runtime.LRCLIBEnabled, runtime.LyricsMode, track.Library.Current, key, prepared)
	if err != nil {
		return nil, err
	}
	if lyrics.State == firstPublicationLyricsStatePending {
		return nil, &sourceRepublishLyricsPending{lookup: persistence.PublicationLyricsLookupStart{
			LookupKey: key, ReleaseID: track.Library.ReleaseID, PositionID: track.Library.PositionID,
			CurrentGeneration: command.Current.Generation, SourceAuthorityRevision: command.SourceAuthority.Revision,
			AssociationID: command.Association.ID, CanonicalSourceSHA256: append([]byte{}, selected.Selection.MediaVariantID[:]...),
			Lookup: lookup, SourceTags: cloneTagMap(sourceTags),
		}}
	}
	if lyrics.State != "value" && lyrics.State != "absent" {
		return nil, nil
	}
	cover, err := planFirstPublicationCover(ctx, track.EffectiveCoverInput)
	if err != nil || cover.Derivation == "pending" {
		return nil, err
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
	input := admitted.Clone()
	input.Audio, input.Format, input.Tools = audio, format, tools
	input.DesiredTags = cloneDesiredPublicationTags(projection.Tags)
	input.SourceRepublish.LyricsLookup = lookup
	input.SourceRepublish.LyricsAuthority = *lyricsAuthority
	input.SourceRepublish.Lyrics = persistence.PublicationRepublishLyrics{State: "absent", Origin: "none", Instrumental: lyrics.WarningCode == "lyrics_instrumental"}
	if lyrics.State == "value" {
		input.SourceRepublish.Lyrics = persistence.PublicationRepublishLyrics{State: "value", Origin: lyrics.Origin, Text: lyrics.Lyrics, SHA256: lyrics.SHA256}
	}
	input.SourceRepublish.Cover, err = publicationRepublishCoverInput(track.EffectiveCoverInput, cover)
	if err != nil {
		return nil, err
	}
	if err := input.Validate(); err != nil {
		return nil, err
	}
	components := strings.Split(target, "/")
	comparison := FirstPublicationPreview{
		Mode: command.Mode, Transform: &transform,
		SelectedSource: &FirstPublicationPreviewSource{LocationID: selected.Selection.LocationID, MediaVariantID: selected.Selection.MediaVariantID},
		DesiredTags:    projection, CoverPlan: &cover, LyricsPlan: &lyrics,
		PathComponents: components, ResolvedPathComponents: components,
	}
	comparison.CurrentComparison = compareFirstPublicationCurrent(comparison, track.Library.Current, track)
	unchanged := sourceRepublishIsUnchanged(comparison, selected, track.Library.Current, format)
	return &persistence.CurrentSourceRepublishStart{Version: 1, Inputs: input, ToolsRoot: filepath.Clean(runtime.ToolsDirectory), Unchanged: unchanged}, nil
}

func (executor *PublicationExecutor) completeUnchangedSourceRepublish(ctx context.Context, starter currentSourceRepublishStarter,
	guard persistence.PublicationDeliveryGuard, attempt *persistence.TrackPublicationAttempt, root sourcefs.OutputDirectory,
	start *persistence.CurrentSourceRepublishStart,
) (bool, error) {
	witness := start.Inputs.SourceRepublish.Current
	parent, chain, err := openExistingPublicationParent(ctx, root, witness.RelativePath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer closeOutputChain(chain)
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return false, errors.New("source republish target inspection is unavailable")
	}
	name := path.Base(witness.RelativePath)
	file, err := mutation.OpenExistingRegular(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	before, statErr := file.Stat(ctx)
	digest, digestErr := digestRegular(ctx, file)
	if err := errors.Join(statErr, digestErr); err != nil {
		return false, errors.Join(err, file.Close())
	}
	after, verifyErr := verifySimpleSourceRepublishTarget(ctx, mutation, name, file, before, digest)
	if err := errors.Join(verifyErr, file.Close()); err != nil {
		return false, err
	}
	size, mtime := after.Size(), fileversion.NormalizeMTime(after.ModTime()).UnixMicro()
	observed := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest}
	if !samePublicationFileIdentity(observed, witness.Ownership) {
		return false, nil
	}
	release, err := executor.acquirePublicationWriter(ctx, attempt, start.Inputs, nil)
	if err != nil {
		return false, err
	}
	defer release()
	if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
		return false, err
	}
	if err := verifySimplePublicationCandidateProof(ctx, parent, name, observed); err != nil {
		return false, err
	}
	return starter.CompleteUnchangedCurrentSourceRepublish(ctx, guard, observed)
}
