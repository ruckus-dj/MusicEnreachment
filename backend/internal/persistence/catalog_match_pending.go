package persistence

import (
	"context"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func (repository *LibraryRepository) SetCatalogMatchPlanner(planner MetadataSourcePlanner) {
	repository.catalogMatchPath = planner
}

// Rebuild the worker's inputs from the accepted edition, independently of
// both the live binding and the proposed match. Only the guard owns lyrics,
// even after the temporary lookup has been cleaned up.
func (inputs *metadataSourceInputs) checkCatalogMatchGuard(ctx context.Context, tx bun.Tx, release uuid.UUID,
	row TrackPublication, guard MetadataSourceGuard, source catalogdb.Source, view *recordingBindingView,
) error {
	choice, err := readMetadataEdition(ctx, tx, release, row.PositionID)
	if err != nil {
		return err
	}
	if inputs.planner == nil || !guard.metadataSource().matches(choice) {
		return ErrPublicationAdmissionConflict
	}
	choice.binding = view
	first, err := readAlbumSelectionContext(ctx, tx, release, &row, true, choice)
	if err != nil {
		return err
	}
	if !matchesMetadataPair(first, choice) || len(first.Blockers) != 0 || first.providerFacts == nil ||
		first.providerFacts.DiscNumber == nil || first.Library.Current.Record.Generation != row.Generation ||
		first.Library.Current.Audio.Facts.Validate() != nil {
		return ErrPublicationAdmissionConflict
	}
	file := first.Library.Current
	var provider PublicationProviderTagInput
	var desired map[string][]string
	switch choice.Code {
	case "local":
		provider, desired, err = LocalReviewTagInput(first, inputs.Template)
	case "musicbrainz":
		provider, desired, err = catalogMatchSwitchInput(ctx, tx, first, source, inputs.Template, guard.TargetPath, choice)
	default:
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	if inputs.claims == nil {
		inputs.claims, err = readPublicationNamespaceClaims(ctx, tx, inputs.Epoch)
		if err != nil {
			return err
		}
	}
	first.NamespaceClaims = inputs.claims
	output := inputs.Output
	output.Collisions = map[string]bool{row.RelativePath: false}
	nodes, err := inputs.planner(ctx, output, first, provider.Refresh)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrPublicationAdmissionConflict
	}
	target := metadataPlannedFile(nodes)
	if target != guard.TargetPath || !frozenPublicationRelativePath(target) || path.Ext(target) != path.Ext(row.RelativePath) ||
		target != row.RelativePath && output.Collisions[row.RelativePath] {
		return ErrPublicationAdmissionConflict
	}
	provider.Refresh.TargetRelativePath = target
	provider.Refresh.MetadataRequestID = guard.RequestID
	provider.CheckLyrics = true
	provider.Current = PublicationCurrentWitness{
		Generation: row.Generation, RelativePath: row.RelativePath, Tags: file.Metadata.Tags,
		Assets: file.Assets, Ownership: file.Ownership.Identity, AudioFacts: file.Audio.Facts,
	}
	input := PublicationInputs{
		ProviderTags: &provider, DesiredTags: desired,
		Rewrite: &PublicationRewriteInput{CurrentGeneration: row.Generation, RelativePath: row.RelativePath,
			Ownership: file.Ownership.Identity, AudioFacts: file.Audio.Facts},
	}
	return checkMetadataGuardForEdition(ctx, tx, row.Epoch, row.PositionID, release, input, false, &choice)
}

func catalogMatchSwitchInput(ctx context.Context, tx bun.Tx, first *LibraryFirstPublicationContext,
	source catalogdb.Source, template, target string, choice metadataEdition,
) (PublicationProviderTagInput, map[string][]string, error) {
	var input PublicationProviderTagInput
	var provider *PublicationProviderTagContext
	var pending bool
	library := first.Library
	if source.ID == uuid.Nil {
		return input, nil, ErrPublicationAdmissionConflict
	}
	if err := readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, library.ReleaseID, library.PositionID,
		source.Endpoint, source.ConfigurationIdentity, &provider, &pending, choice); err != nil {
		return input, nil, err
	}
	if pending || provider == nil || provider.Source.ID != source.ID || !publicationProviderPositionIsExact(*provider) {
		return input, nil, ErrPublicationAdmissionConflict
	}
	file := library.Current
	provider.OutputContainer = file.Audio.Facts.Container
	protection, err := BuildPublicationProviderTagProtection(provider)
	if err != nil {
		return input, nil, ErrPublicationAdmissionConflict
	}
	base := first.PublicationPathTokens()
	current := file.Record.RelativePath
	// checkMetadataGuard compares this independently derived digest with
	// the entire queued delta as well as the approved plan.
	delta, err := metadataProjectionDelta(provider, base, file.Metadata.Tags, protection.Keys, template, current,
		file.Record.metadataSource().requiresFullProjection(choice))
	if err != nil || delta == nil || target != current && len(delta.AfterPathTokens) == 0 {
		return input, nil, ErrPublicationAdmissionConflict
	}
	tokens := BuildMusicBrainzPublicationPathTokens(provider, base, protection.Keys)
	components, err := publication.RenderPathFromTokens(template, strings.TrimPrefix(path.Ext(current), "."), tokens)
	if err != nil {
		return input, nil, ErrPublicationAdmissionConflict
	}
	input.MetadataSource = provider.MetadataSource()
	input.AuthorityRevision = provider.ProjectionDigest
	input.Refresh = &PublicationProviderTagRefresh{
		CatalogSwitch: delta.CatalogSwitch, TrackKey: delta.TrackKey, ReleaseKey: delta.ReleaseKey, DeltaDigest: delta.Digest(),
		PathTemplate: template, AfterPathTokens: tokens, TargetRelativePath: strings.Join(components, "/"),
	}
	desired, err := publication.ApplyProviderTagPatch(file.Metadata.Tags, delta.AfterTags, protection.Keys)
	if err != nil {
		return input, nil, ErrPublicationAdmissionConflict
	}
	return input, desired, nil
}
