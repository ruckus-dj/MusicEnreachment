package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type reconciliationProviderRepository interface {
	matchingRecheckPublicationRepository
	ReadPublicationProviderTagContextForPosition(context.Context, uuid.UUID, uuid.UUID, string, string) (*persistence.PublicationProviderTagContext, error)
	ReadLibraryFirstPublicationContext(context.Context, uuid.UUID, uuid.UUID) (*persistence.LibraryFirstPublicationContext, error)
	AdmitPublicationProviderTagsFromReconciliation(context.Context, persistence.PublicationAdmission, persistence.PendingPublicationUpdate, persistence.RiverInserter) (uuid.UUID, error)
}

func (service *LibraryPublications) reconcileProviderTags(
	ctx context.Context, guard persistence.PendingPublicationUpdate, facts *persistence.PublicationReconciliationSnapshot,
) (bool, error) {
	releaseID, delta, config := facts.ReleaseID, facts.ProviderDelta, facts.MusicBrainz
	repository, ok := service.repository.(reconciliationProviderRepository)
	if !ok || service.coordinator == nil {
		return false, errors.New("provider reconciliation dependencies are unavailable")
	}
	planningReader, ok := service.settings.(firstPublicationFormatSettings)
	if !ok {
		return false, errors.New("provider reconciliation planning settings are unavailable")
	}
	// Planning may inspect the CURRENT file and the destination namespace, but
	// does not write either. Fence the owned CURRENT against its native writers
	// and reset. Admission revalidates the provider delta, CURRENT, pending
	// generation and destination reservation in one transaction.
	resources := append(publicationWriterResources(guard.OutputEpoch, guard.PositionID, ""),
		publication.ResourceLock{Key: OutputResetResource, Mode: publication.Shared})
	unlock, err := service.coordinator.Acquire(ctx, resources)
	if err != nil {
		return false, err
	}
	defer unlock()
	approval := facts.MetadataGuard
	if facts.LocalReview {
		first, err := repository.ReadLibraryFirstPublicationContext(ctx, releaseID, guard.PositionID)
		if err != nil {
			return false, err
		}
		if first == nil || first.Library == nil || first.Library.ActiveEpoch != guard.OutputEpoch ||
			first.Library.ActiveAttempt != nil || first.Library.Current == nil {
			return false, persistence.ErrPublicationAdmissionConflict
		}
		runtime, err := planningReader.ReadPublicationPlanningSettings(ctx)
		if err != nil {
			return false, err
		}
		provider, desired, err := persistence.LocalReviewTagInput(first, runtime.PublicationPathTemplate)
		if err != nil {
			return false, err
		}
		current := first.Library.Current.Record.RelativePath
		nodes, err := planReviewedLocalPath(ctx, first, runtime.OutputDirectory, provider.Refresh)
		if err != nil {
			return false, err
		}
		provider.Refresh.TargetRelativePath = reconciliationNamespaceFile(nodes)
		if approval != nil {
			provider.CheckLyrics = true
			provider.Current.Assets = first.Library.Current.Assets
			provider.Refresh.MetadataRequestID = approval.RequestID
			provider.Current.Generation, provider.Current.Tags = first.Library.Current.Record.Generation, first.Library.Current.Metadata.Tags
			if !approval.Matches(guard.OutputEpoch, guard.PositionID, &provider, desired) {
				return false, persistence.ErrPublicationAdmissionConflict
			}
		}
		if provider.Refresh.TargetRelativePath == current {
			if len(provider.Patch) == 0 {
				return false, nil
			}
			nodes = nil
		}
		var plan *persistence.PublicationNamespacePlan
		if len(nodes) != 0 {
			plan = persistence.CapturePublicationNamespacePlan(nodes, first.NamespaceClaims)
		}
		return service.admitReconciledTags(ctx, repository, planningReader, first.Library, guard, provider, desired, nodes, plan)
	}
	snapshot, err := repository.ReadLibraryPublicationContext(ctx, releaseID, guard.PositionID)
	if err != nil {
		return false, err
	}
	if snapshot == nil || snapshot.ReleaseID != releaseID || snapshot.PositionID != guard.PositionID ||
		snapshot.ActiveAttempt != nil || snapshot.Current == nil || snapshot.ActiveEpoch != guard.OutputEpoch ||
		snapshot.Current.Record.Epoch != guard.OutputEpoch {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	if delta.Endpoint != musicBrainzEndpoint(config) || delta.ConfigurationIdentity != config.Identity {
		return false, nil
	}
	provider, err := repository.ReadPublicationProviderTagContextForPosition(ctx, releaseID, guard.PositionID, delta.Endpoint, delta.ConfigurationIdentity)
	if err != nil {
		if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			return false, nil
		}
		return false, err
	}
	if provider == nil || provider.ReleaseOwner.ID != releaseID || provider.PositionOwner.Owner.ID != guard.PositionID ||
		provider.Source.ID != delta.ProviderSourceID || provider.Digest == "" ||
		provider.Release.ProviderKey != delta.ReleaseKey || provider.Position.ID.String() != delta.TrackKey {
		return false, nil
	}
	provider.OutputContainer = snapshot.Current.Audio.Facts.Container
	protection, err := persistence.BuildPublicationProviderTagProtection(provider)
	if err != nil {
		return false, err
	}
	projection, err := persistence.BuildMusicBrainzReconciliationProjection(*provider, snapshot.Current.Metadata.Tags, delta.CatalogSwitch)
	if err != nil {
		return false, err
	}
	patch, desired, err := reconciliationProviderPatch(delta, projection.Tags, snapshot.Current.Metadata.Tags, protection.Keys)
	if err != nil {
		return false, err
	}
	target := snapshot.Current.Record.RelativePath
	var namespace []persistence.PublicationNamespaceNode
	var namespacePlan *persistence.PublicationNamespacePlan
	pathTemplate := ""
	if approval != nil || !reflect.DeepEqual(delta.BeforePathTokens, delta.AfterPathTokens) {
		settings, err := planningReader.ReadPublicationPlanningSettings(ctx)
		if err != nil {
			return false, err
		}
		first, err := repository.ReadLibraryFirstPublicationContext(ctx, releaseID, guard.PositionID)
		if err != nil {
			return false, err
		}
		if first == nil || approval != nil && (first.Library == nil || first.Library.Current == nil ||
			first.Library.Current.Record.Generation != snapshot.Current.Record.Generation) {
			return false, persistence.ErrPublicationAdmissionConflict
		}
		if approval != nil {
			tokens := persistence.BuildMusicBrainzPublicationPathTokens(provider, first.PublicationPathTokens(), protection.Keys)
			components, err := publication.RenderPathFromTokens(settings.PublicationPathTemplate, strings.TrimPrefix(path.Ext(target), "."), tokens)
			if err != nil {
				return false, err
			}
			namespace, err = planReviewedLocalPath(ctx, first, settings.OutputDirectory, &persistence.PublicationProviderTagRefresh{
				PathTemplate: settings.PublicationPathTemplate, AfterPathTokens: tokens, TargetRelativePath: strings.Join(components, "/"),
			})
			if err != nil {
				return false, err
			}
			target = reconciliationNamespaceFile(namespace)
			if target == snapshot.Current.Record.RelativePath {
				namespace = nil
			} else {
				namespacePlan = persistence.CapturePublicationNamespacePlan(namespace, first.NamespaceClaims)
			}
		} else if settings.PublicationPathTemplate == delta.PathTemplate {
			liveTokens := persistence.BuildMusicBrainzPublicationPathTokens(provider, first.PublicationPathTokens(), protection.Keys)
			target, namespace, err = planReconciliationProviderPath(ctx, first, settings.OutputDirectory, settings.PublicationPathTemplate, snapshot, delta, liveTokens)
			if err != nil {
				return false, err
			}
			if len(namespace) != 0 {
				namespacePlan = persistence.CapturePublicationNamespacePlan(namespace, first.NamespaceClaims)
			}
		}
		if target != snapshot.Current.Record.RelativePath {
			pathTemplate = settings.PublicationPathTemplate
		}
	}
	if approval == nil && reflect.DeepEqual(desired, snapshot.Current.Metadata.Tags) && target == snapshot.Current.Record.RelativePath {
		return false, nil
	}
	genreArtistDigest, err := provider.RefreshGenreArtistDigest(patch)
	if err != nil {
		return false, err
	}
	projection.Tags = patch
	refresh := &persistence.PublicationProviderTagRefresh{
		CatalogSwitch: delta.CatalogSwitch, TargetRelativePath: target,
		DeltaDigest: delta.Digest(), GenreArtistDigest: genreArtistDigest,
		ReleaseKey: delta.ReleaseKey, TrackKey: delta.TrackKey, PathTemplate: pathTemplate,
	}
	if target != snapshot.Current.Record.RelativePath {
		refresh.AfterPathTokens = delta.AfterPathTokens
	}
	input := musicBrainzRewriteInput(provider, projection, protection, refresh)
	if approval != nil {
		input.AuthorityRevision = provider.ProjectionDigest
		input.CheckLyrics = true
		input.Current.Assets = snapshot.Current.Assets
		refresh.MetadataRequestID = approval.RequestID
		input.Current.Generation, input.Current.Tags = snapshot.Current.Record.Generation, snapshot.Current.Metadata.Tags
		if !approval.Matches(guard.OutputEpoch, guard.PositionID, &input, desired) {
			return false, persistence.ErrPublicationAdmissionConflict
		}
	}
	return service.admitReconciledTags(ctx, repository, planningReader, snapshot, guard, input, desired, namespace, namespacePlan)
}

func (service *LibraryPublications) admitReconciledTags(ctx context.Context, repository reconciliationProviderRepository,
	planningReader firstPublicationFormatSettings, snapshot *persistence.LibraryPublicationContext, guard persistence.PendingPublicationUpdate,
	provider persistence.PublicationProviderTagInput, desired map[string][]string, namespace []persistence.PublicationNamespaceNode,
	namespacePlan *persistence.PublicationNamespacePlan,
) (bool, error) {
	if service.commands == nil || service.river == nil {
		return false, errors.New("provider reconciliation admission dependencies are unavailable")
	}
	prepared, err := service.prepareProviderTagRewrite(ctx, repository, planningReader, snapshot, provider, desired, namespace)
	if err != nil {
		return false, err
	}
	if prepared == nil || prepared.Admission == nil {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	prepared.Admission.NamespacePlan = namespacePlan
	id, err := repository.AdmitPublicationProviderTagsFromReconciliation(ctx, *prepared.Admission, guard, service.river)
	if err != nil {
		return false, err
	}
	if id == uuid.Nil {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	return true, nil
}

// PlanMetadataSourcePath verifies the exact owned bytes behind actual_metadata.
// Neither preview nor confirm may create scratch entries in the output tree.
func PlanMetadataSourcePath(ctx context.Context, output persistence.MetadataSourceOutput, first *persistence.LibraryFirstPublicationContext,
	refresh *persistence.PublicationProviderTagRefresh,
) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	if first == nil || first.Library == nil || first.Library.Current == nil || refresh == nil || output.Root == "" {
		return nil, persistence.ErrPublicationAdmissionConflict
	}
	current := first.Library.Current
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, output.Root)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	parent, chain, err := openExistingPublicationParent(ctx, root, current.Record.RelativePath)
	if err != nil {
		return nil, err
	}
	defer closeOutputChain(chain)
	if occupied, err := publicationNamespaceDiskOccupied(ctx, parent, path.Base(current.Record.RelativePath), true); err != nil || occupied {
		return nil, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	if err := verifySimplePublicationCandidateProof(ctx, parent, path.Base(current.Record.RelativePath), current.Ownership.Identity); err != nil {
		return nil, err
	}
	nodes, err := planReviewedPath(ctx, first, output.Root, refresh, &output)
	if err != nil {
		return nil, err
	}
	if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
		return nil, err
	}
	return nodes, root.Verify(ctx)
}

// No scratch probes. A hit and a miss prove different names. Two exact
// directory entries also prove distinction. Neither configured root rules nor
// Unicode folding prove equivalence for absent siblings in an arbitrary child.
func readOnlyNamespaceComparator(openParent func(string) (sourcefs.OutputDirectory, error)) publication.NativeComponentComparator {
	return func(ctx context.Context, relative, a, b string) (bool, error) {
		if !safeNamespaceProbeComponent(a) || !safeNamespaceProbeComponent(b) || len(a) > 255 || len(b) > 255 {
			return false, sourcefs.ErrInvalidPath
		}
		parent, err := openParent(relative)
		// Probe representability at the closest pinned ancestor. Its lookup
		// cannot establish equivalence of distinct names in a future child.
		for errors.Is(err, fs.ErrNotExist) && a == b && relative != "" {
			relative = path.Dir(relative)
			if relative == "." {
				relative = ""
			}
			parent, err = openParent(relative)
		}
		if err != nil {
			return false, err
		}
		left, err := sourcefs.NativeComponentOccupied(ctx, parent, a)
		if err != nil || a == b {
			return a == b, err
		}
		right, err := sourcefs.NativeComponentOccupied(ctx, parent, b)
		if err != nil || left != right {
			return false, err
		}
		if reader, ok := parent.(sourcefs.OutputDirectoryReader); ok && left {
			entries, err := reader.ReadDir(ctx)
			if err != nil {
				return false, err
			}
			var foundA, foundB bool
			for _, entry := range entries {
				foundA = foundA || entry.Name == a
				foundB = foundB || entry.Name == b
			}
			if foundA && foundB {
				return false, nil
			}
		}
		return false, persistence.ErrPublicationAdmissionConflict
	}
}

func planReviewedLocalPath(ctx context.Context, first *persistence.LibraryFirstPublicationContext, root string, refresh *persistence.PublicationProviderTagRefresh) ([]persistence.PublicationNamespaceNode, error) {
	return planReviewedPath(ctx, first, root, refresh, nil)
}

func planReviewedPath(ctx context.Context, first *persistence.LibraryFirstPublicationContext, root string, refresh *persistence.PublicationProviderTagRefresh, preview *persistence.MetadataSourceOutput) ([]persistence.PublicationNamespaceNode, error) {
	if refresh == nil || first == nil || first.Library == nil || first.Library.Current == nil {
		return nil, persistence.ErrPublicationAdmissionConflict
	}
	snapshot := first.Library
	current := snapshot.Current.Record.RelativePath
	claim := currentPublicationNamespaceClaim(snapshot, current)
	if claim == uuid.Nil {
		return nil, persistence.ErrPublicationAdmissionConflict
	}
	target := refresh.TargetRelativePath
	candidates, err := firstPublicationNamespaceCandidatesFromTokens(refresh.AfterPathTokens, refresh.PathTemplate, strings.Split(target, "/"), snapshot.ReleaseID, snapshot.PositionID)
	if err != nil {
		return nil, err
	}
	return planNativePublicationPath(ctx, root, snapshot.PositionID, candidates, first.NamespaceClaims, false, true, current, &claim, nil, preview)
}

func planReconciliationProviderPath(
	ctx context.Context,
	first *persistence.LibraryFirstPublicationContext,
	root, template string,
	snapshot *persistence.LibraryPublicationContext,
	delta *persistence.PublicationMusicBrainzDelta,
	liveTokens map[string]string,
) (string, []persistence.PublicationNamespaceNode, error) {
	current := snapshot.Current.Record.RelativePath
	extension := strings.TrimPrefix(path.Ext(current), ".")
	claim := currentPublicationNamespaceClaim(snapshot, current)
	if claim == uuid.Nil || extension == "" {
		return "", nil, persistence.ErrPublicationAdmissionConflict
	}
	baseTokens := first.PublicationPathTokens()
	// Provider path facts cannot grant authority over a different local credit
	// identity, even when the stale identity was identical on both sides of the
	// provider refresh.
	for _, key := range []string{"ALBUM_ARTIST_ID", "TRACK_ARTIST_ID", "ALBUM_PRIMARY_ARTIST_ID", "TRACK_PRIMARY_ARTIST_ID"} {
		if value, captured := delta.AfterPathTokens[key]; captured && value != baseTokens[key] {
			return current, nil, nil
		}
	}
	for key, after := range delta.AfterPathTokens {
		before, existed := delta.BeforePathTokens[key]
		if existed && before == after {
			continue
		}
		value, present := liveTokens[key]
		if value != after || !present && after != "" {
			return current, nil, nil
		}
	}
	for key := range delta.BeforePathTokens {
		if _, present := delta.AfterPathTokens[key]; !present {
			return current, nil, nil
		}
	}
	candidates := func(changes map[string]string) ([]publication.NamespaceCandidate, error) {
		tokens := maps.Clone(baseTokens)
		for key, value := range changes {
			tokens[key] = value
		}
		components, err := publication.RenderPathFromTokens(template, extension, tokens)
		if err != nil {
			return nil, err
		}
		return firstPublicationNamespaceCandidatesFromTokens(tokens, template, components, snapshot.ReleaseID, snapshot.PositionID)
	}
	beforeCandidates, err := candidates(delta.BeforePathTokens)
	if err != nil {
		return "", nil, err
	}
	afterCandidates, afterErr := candidates(delta.AfterPathTokens)
	// Identical candidates prove there is no path work even if CURRENT differs
	// from the raw rendering (for example, because of collision resolution).
	if afterErr == nil && reflect.DeepEqual(beforeCandidates, afterCandidates) {
		return current, nil, nil
	}
	before, err := planCurrentComparisonNamespace(ctx, root, snapshot.PositionID, beforeCandidates, first.NamespaceClaims, current, &claim)
	if err != nil {
		return "", nil, err
	}
	if reconciliationNamespaceFile(before) != current {
		return current, nil, nil
	}
	if afterErr != nil {
		return "", nil, afterErr
	}
	var after []persistence.PublicationNamespaceNode
	if afterCandidates[len(afterCandidates)-1].RelativePath == current {
		after, err = planCurrentComparisonNamespace(ctx, root, snapshot.PositionID, afterCandidates, first.NamespaceClaims, current, &claim)
	} else {
		after, err = planReconciliationProviderMove(ctx, root, snapshot.PositionID, afterCandidates, first.NamespaceClaims)
	}
	if err != nil {
		return "", nil, err
	}
	target := reconciliationNamespaceFile(after)
	if target == "" {
		return "", nil, persistence.ErrPublicationAdmissionConflict
	}
	return target, after, nil
}

func planReconciliationProviderMove(
	ctx context.Context,
	root string,
	positionID uuid.UUID,
	candidates []publication.NamespaceCandidate,
	existing []persistence.PublicationNamespaceClaim,
) ([]persistence.PublicationNamespaceNode, error) {
	// Do not let first-publication planning reuse an older same-position
	// filename: a refresh moves only to the newly rendered target (or its
	// normal collision suffix). The existing claims still occupy their names.
	claims := append([]persistence.PublicationNamespaceClaim(nil), existing...)
	otherOwner := uuid.New()
	for otherOwner == positionID {
		otherOwner = uuid.New()
	}
	for i := range claims {
		if claims[i].NodeKind == "file" && claims[i].OwnerPositionID != nil && *claims[i].OwnerPositionID == positionID {
			claims[i].OwnerPositionID = &otherOwner
		}
	}
	return planFirstPublicationNamespace(ctx, root, positionID, candidates, claims)
}

func reconciliationNamespaceFile(nodes []persistence.PublicationNamespaceNode) string {
	var result string
	for _, node := range nodes {
		if node.NodeKind == "file" {
			if result != "" {
				return ""
			}
			result = node.RelativePath
		}
	}
	return result
}

// reconciliationProviderPatch limits the live projection to fields changed by
// this delivery. Omission is not a request to delete a tag. A newer live
// authority must not be overwritten by the older delivery either.
func reconciliationProviderPatch(
	delta *persistence.PublicationMusicBrainzDelta,
	live, current map[string][]string,
	protected []string,
) (map[string][]string, map[string][]string, error) {
	if delta == nil {
		return nil, nil, fmt.Errorf("provider reconciliation delta is missing")
	}
	patch := make(map[string][]string)
	protectedSet := make(map[string]bool, len(protected))
	for _, key := range protected {
		protectedSet[key] = true
	}
	for key, after := range delta.AfterTags {
		before, existed := delta.BeforeTags[key]
		if existed && reflect.DeepEqual(before, after) {
			continue
		}
		liveValue, present := live[key]
		if !present || !reflect.DeepEqual(liveValue, after) {
			continue
		}
		if len(current[key]) == 0 && len(after) == 0 {
			continue
		}
		if protectedSet[key] || protectedSet["MUSICBRAINZ_PERFORMERID"] &&
			(strings.HasPrefix(key, "PERFORMER:") || strings.HasPrefix(key, "MUSICBRAINZ_PERFORMERID:")) {
			continue
		}
		patch[key] = append([]string{}, liveValue...)
	}
	desired, err := publication.ApplyProviderTagPatch(current, patch, protected)
	if err != nil {
		return nil, nil, err
	}
	return patch, desired, nil
}
