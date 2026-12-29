package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func (repository *SetupManagerRepository) PreviewMetadataSource(ctx context.Context, intent MetadataSourceIntent) (MetadataSourcePreview, error) {
	var preview MetadataSourcePreview
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		source, _, err := CatalogMusicBrainzSource(ctx, tx)
		if err != nil {
			return err
		}
		preview, _, err = repository.previewMetadataSource(ctx, tx, intent, source, false, uuid.Nil)
		return err
	})
	if err != nil {
		return MetadataSourcePreview{}, fmt.Errorf("preview metadata source: %w", err)
	}
	return preview, nil
}

type MetadataSourceOutput struct {
	Root          string
	CaseSensitive *bool
	Normalization string
	// Affected CURRENT paths. The planner marks those that forced another
	// position to use a suffix, including shorter suffixes already taken.
	Collisions map[string]bool `bun:"-" json:"-"`
}

type MetadataSourcePlanner func(context.Context, MetadataSourceOutput, *LibraryFirstPublicationContext, *PublicationProviderTagRefresh) ([]PublicationNamespaceNode, error)

func (repository *SetupManagerRepository) SetMetadataSourcePlanner(planner MetadataSourcePlanner) {
	repository.metadataPlanner = planner
}

type metadataSourceInputs struct {
	intent      MetadataSourceIntent
	lockLyrics  bool
	lookupTrack uuid.UUID
	planner     MetadataSourcePlanner
	claims      []PublicationNamespaceClaim
	Output      MetadataSourceOutput  `bun:"-"`
	Guards      []MetadataSourceGuard `bun:"-"`
	Epoch       uuid.UUID
	Template    string
	Settings    string
	Review      string
	Work        string
	Active      bool
	AlbumToken  string
	Cards       *string
	Overrides   []uuid.UUID        `bun:"-"`
	Current     []TrackPublication `bun:"-"`
	Projections []any              `bun:"-"`
}

func (inputs *metadataSourceInputs) read(ctx context.Context, tx bun.Tx, release uuid.UUID, source catalogdb.Source) error {
	err := tx.NewRaw(`SELECT n.output_epoch AS epoch,COALESCE(album.matching_review::text,'') AS review,
		(`+activeAlbumReviewSQL+`) AS active,
		(SELECT `+metadataWorkVersionSQL+` FROM local_release owner WHERE owner.id=album.id) AS work,
		COALESCE((SELECT setting_value FROM app_setting WHERE setting_name=?),?) AS template,
		COALESCE((SELECT jsonb_agg(jsonb_build_array(setting_name,setting_value,xmin::text) ORDER BY setting_name)::text
			FROM app_setting WHERE setting_name IN (?,'musicbrainz_config_identity','musicbrainz_base_url','musicbrainz_mode')),'') AS settings,
		COALESCE((SELECT `+albumSnapshotTokenSQL+albumSnapshotFromSQL+` WHERE a.id=album.id GROUP BY a.id,p.epoch),'') AS album_token
		FROM local_release album CROSS JOIN publication_namespace_state n WHERE n.singleton AND album.id=?`,
		appsettings.PublicationPathTemplateKey, *appsettings.DefaultRuntimeSettingsExpected().PublicationPathTemplate,
		appsettings.PublicationPathTemplateKey, localProviderID, release).Scan(ctx, inputs)
	if err != nil {
		return err
	}
	if err := tx.NewRaw(`SELECT
		(SELECT setting_value FROM app_setting WHERE setting_name='output_directory') AS root,
		(SELECT setting_value FROM app_setting WHERE setting_name='output_case_sensitive')::boolean AS case_sensitive,
		(SELECT setting_value FROM app_setting WHERE setting_name='output_unicode_normalization') AS normalization`).Scan(ctx, &inputs.Output); err != nil {
		return err
	}
	if err := tx.NewRaw(`SELECT g.* FROM metadata_source_guard g JOIN release_track r ON r.id=g.position_id
		WHERE r.release_id=? AND g.output_epoch=? ORDER BY g.position_id`, release, inputs.Epoch).Scan(ctx, &inputs.Guards); err != nil {
		return err
	}
	if source.ID != uuid.Nil {
		inputs.Cards, err = albumProjectionRevisions(ctx, tx, source, []uuid.UUID{release})
		if err != nil {
			return err
		}
	}
	if err := tx.NewRaw(`SELECT p.position_id `+albumSnapshotFromSQL+`
		WHERE a.id=? AND (`+matchingManualOverrideSQL+`) ORDER BY p.position_id`, release).Scan(ctx, &inputs.Overrides); err != nil {
		return err
	}
	return tx.NewRaw(`SELECT p.position_id,p.epoch,p.generation,p.source_sha256,p.relative_path,p.actual_audio,p.actual_metadata,
		p.actual_assets,p.cover_embedding,p.initial_lyrics,p.ownership,p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id
		FROM track_publication p JOIN release_track r ON r.id=p.position_id
		WHERE r.release_id=? AND p.epoch=? ORDER BY p.position_id`, release, inputs.Epoch).Scan(ctx, &inputs.Current)
}

func (repository *SetupManagerRepository) previewMetadataSource(ctx context.Context, tx bun.Tx, intent MetadataSourceIntent, source catalogdb.Source, lockLyrics bool, lookupTrack uuid.UUID) (MetadataSourcePreview, []metadataSourceStep, error) {
	var snapshot metadataSourceSnapshot
	state, err := snapshot.read(ctx, tx, intent.ReleaseID)
	if err != nil {
		return MetadataSourcePreview{}, nil, err
	}
	preview := snapshot.simulate(intent, state.Tracks)
	inputs := metadataSourceInputs{planner: repository.metadataPlanner, intent: intent, lockLyrics: lockLyrics, lookupTrack: lookupTrack}
	if err := inputs.read(ctx, tx, intent.ReleaseID, source); err != nil {
		return preview, nil, err
	}
	preview.ActiveReview = inputs.Active
	// A pin can change without changing the effective key. Only the installed
	// tags and path prove that no work remains, even after guard retirement.
	selection := preview.Selection
	repeated := !preview.changesDecision()
	for _, track := range state.Tracks {
		if intent.PositionID != track.ID && (intent.PositionID != uuid.Nil || track.Pinned != nil) {
			continue
		}
		if !repeated && !slices.ContainsFunc(inputs.Current, func(row TrackPublication) bool { return row.PositionID == track.ID }) {
			continue
		}
		if !slices.ContainsFunc(preview.Affected, func(c MetadataSourceChange) bool { return c.PositionID == track.ID }) {
			before := snapshot.state(track.ID, track.Pinned)
			after := before
			if intent.PositionID == track.ID {
				after = selection.After
			}
			preview.Affected = append(preview.Affected, MetadataSourceChange{track.ID, before, after})
		}
	}
	var plan []metadataSourceStep
	if len(preview.Blockers) == 0 && len(preview.Affected) != 0 {
		plan, err = inputs.project(ctx, tx, &preview, source, snapshot, state.Tracks)
		if err != nil {
			return preview, nil, err
		}
	}
	if lookupTrack == uuid.Nil {
		preview.Token, err = metadataDigest("metadata-source-v2", preview, state.Token, source, inputs)
	}
	return preview, plan, err
}

func (inputs *metadataSourceInputs) project(ctx context.Context, tx bun.Tx, preview *MetadataSourcePreview,
	source catalogdb.Source, snapshot metadataSourceSnapshot, tracks []MetadataSourceTrack,
) ([]metadataSourceStep, error) {
	targets := make(map[uuid.UUID]*MetadataSourceKey)
	for _, change := range preview.Affected {
		targets[change.PositionID] = change.After.Effective
	}
	// Position exceptions keep their provider tracks even when the album changes.
	seen := make(map[MetadataSourceKey]bool)
	published := make(map[uuid.UUID]bool)
	for _, row := range inputs.Current {
		published[row.PositionID] = true
	}
	for _, track := range tracks {
		if _, affected := targets[track.ID]; !affected && published[track.ID] && track.Current != nil {
			if key := snapshot.accepted(track.ID, track.Pinned); key != nil {
				seen[*key] = true
			}
		}
	}
	var attempts []uuid.UUID
	if err := tx.NewRaw(`SELECT a.position_id FROM track_publication_attempt a JOIN release_track r ON r.id=a.position_id
		WHERE r.release_id=? AND a.epoch=? ORDER BY a.position_id`, preview.Intent.ReleaseID, inputs.Epoch).Scan(ctx, &attempts); err != nil {
		return nil, err
	}
	for _, id := range attempts {
		if _, affected := targets[id]; affected {
			preview.block(id, "publication_in_progress")
		}
	}
	var plan []metadataSourceStep
	claims, err := readPublicationNamespaceClaims(ctx, tx, inputs.Epoch)
	if err != nil {
		return nil, err
	}
	inputs.claims = claims
	inputs.Output.Collisions = make(map[string]bool)
	for _, row := range inputs.Current {
		if _, affected := targets[row.PositionID]; affected {
			inputs.Output.Collisions[row.RelativePath] = false
		}
	}
	for _, row := range inputs.Current {
		id := row.PositionID
		key, affected := targets[id]
		if !affected {
			continue
		}
		if key == nil || key.ProviderTrackID == uuid.Nil || seen[*key] {
			preview.block(id, "incomplete_coverage")
			continue
		}
		seen[*key] = true
		// A lyrics job rechecks its own CURRENT and projection. Only a
		// complete preview can authorize the album and its combined paths.
		if inputs.lookupTrack != uuid.Nil && inputs.lookupTrack != id {
			continue
		}
		choice := metadataEdition{
			Code: key.Provider, ProviderID: source.ProviderID,
			ProviderReleaseID: key.ProviderReleaseID, ProviderTrackID: key.ProviderTrackID,
		}
		if key.Provider == "local" {
			choice.ProviderID = localProviderID
		}
		first, err := readAlbumSelectionContext(ctx, tx, preview.Intent.ReleaseID, &row, true, choice)
		if catalogConfirmationBusy(err) {
			return nil, err
		}
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, ErrLocalOutputUnconfirmed) {
			preview.block(id, "projection_unavailable")
			continue
		}
		if err != nil {
			return nil, err
		}
		if !matchesMetadataPair(first, choice) || len(first.Blockers) != 0 || first.providerFacts == nil ||
			first.providerFacts.DiscNumber == nil || first.Library.Current.Record.Generation != row.Generation ||
			first.Library.Current.Record.metadataSource() != row.metadataSource() {
			preview.block(id, "projection_unavailable")
			continue
		}
		inputs.Projections = append(inputs.Projections, []any{first.Metadata, first.ArtistMetadataRevisions,
			first.ArtistDisambiguationDigest, first.GenreArtistDigest, first.ProviderGenreDigest, first.PublicationPathTokens()})
		first.NamespaceClaims = claims
		step := metadataSourceStep{
			catalogSelectionStep: catalogSelectionStep{epoch: row.Epoch, position: id, choice: choice},
			approval: MetadataSourceGuard{
				Generation: row.Generation, ProviderID: choice.ProviderID, EditionID: choice.ProviderReleaseID, ProviderTrackID: choice.ProviderTrackID,
			},
		}
		origin := row.metadataSource()
		diff := MetadataSourceFileDiff{PositionID: id, Generation: row.Generation, BeforePath: row.RelativePath, OriginUnknown: !origin.complete()}
		reason, err := inputs.fileDiff(ctx, tx, first, source, *key, &diff, &step)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			preview.block(id, reason)
			continue
		}
		if !metadataOverridesPreserved(inputs.Overrides, diff) {
			preview.block(id, "manual_override")
		}
		if diff.OriginUnknown && !diff.Empty {
			preview.RequiresFullProjection = true
		}
		preview.FileDiff = append(preview.FileDiff, diff)
		// Rechecking an already installed decision must not cancel unrelated
		// refresh work when there is no outstanding switch to revoke.
		if diff.Empty &&
			!slices.ContainsFunc(inputs.Guards, func(g MetadataSourceGuard) bool { return g.PositionID == id }) {
			continue
		}
		plan = append(plan, step)
	}
	// Claims alone cannot simulate removal while the old file is still
	// visible on disk. Check all moves after planning, in either order.
	preview.blockReleasedPaths(inputs.Output.Collisions)
	return plan, nil
}

func (preview *MetadataSourcePreview) blockReleasedPaths(collisions map[string]bool) {
	for _, diff := range preview.FileDiff {
		if diff.BeforePath != diff.AfterPath && collisions[diff.BeforePath] {
			preview.block(diff.PositionID, "path_conflict")
		}
	}
}

// Matching overrides live outside the desired-field envelopes. Without a
// proof for an individual override, keep the installed title and credits.
func metadataOverridesPreserved(overrides []uuid.UUID, diff MetadataSourceFileDiff) bool {
	if !slices.Contains(overrides, diff.PositionID) {
		return true
	}
	for _, scope := range []librarymetadata.Scope{librarymetadata.ScopeRelease, librarymetadata.ScopePosition} {
		for _, field := range []string{"title", "artist_credit"} {
			for _, key := range publication.PublicationTagKeysForField(scope, field) {
				if _, changed := diff.Tags[key]; changed {
					return false
				}
			}
		}
	}
	return true
}

func (inputs *metadataSourceInputs) fileDiff(ctx context.Context, tx bun.Tx, first *LibraryFirstPublicationContext,
	source catalogdb.Source, key MetadataSourceKey, diff *MetadataSourceFileDiff, step *metadataSourceStep,
) (string, error) {
	var projection editionProjection
	catalogSwitch := first.Library.Current.Record.metadataSource().requiresFullProjection(step.choice)
	reason, err := inputs.projectEdition(ctx, tx, first, source, key, diff, step, &projection, catalogSwitch)
	if reason != "" || err != nil {
		return reason, err
	}
	current := first.Library.Current
	if diff.Empty {
		step.scope, step.delta = "", nil
		enabled, _, err := readPublicationLyricsPolicy(ctx, tx)
		diff.Lyrics = retainedMetadataLyrics(current.Metadata.Tags, enabled)
		return "", err
	}
	if step.scope == "" && step.delta == nil {
		return "projection_unavailable", nil
	}
	if err := inputs.projectLyrics(ctx, tx, current, key, projection.tags, diff, step); err != nil {
		return "", err
	}
	step.approval.PlanDigest, err = step.approval.planDigest(projection.revision, step.delta.Digest(), diff.Tags, catalogSwitch)
	return "", err
}

type editionProjection struct {
	tags     map[string][]string
	revision string
	bound    bool
}

// Project a retained file without preparing lyrics or scheduling a rewrite.
func (inputs *metadataSourceInputs) projectEdition(ctx context.Context, tx bun.Tx, first *LibraryFirstPublicationContext,
	source catalogdb.Source, key MetadataSourceKey, diff *MetadataSourceFileDiff, step *metadataSourceStep, output *editionProjection,
	catalogSwitch bool,
) (string, error) {
	current := first.Library.Current
	if current.Audio.Facts.Validate() != nil || current.Record.RelativePath != diff.BeforePath {
		return "current_unconfirmed", nil
	}
	tags := current.Metadata.Tags
	var desired map[string][]string
	var revision string
	var refresh *PublicationProviderTagRefresh
	bound := first.providerFacts.RecordingBound
	switch key.Provider {
	case "local":
		input, projected, err := LocalReviewTagInput(first, inputs.Template)
		if err != nil {
			return "local_output_unconfirmed", nil
		}
		inputs.Projections = append(inputs.Projections, input.AuthorityRevision)
		desired, refresh, revision = projected, input.Refresh, input.AuthorityRevision
		step.approval.Scope = localReviewScope
		step.scope = localReviewScope
	case "musicbrainz":
		if source.ID == uuid.Nil {
			return "source_unavailable", nil
		}
		var provider *PublicationProviderTagContext
		var pending bool
		err := readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, first.Library.ReleaseID, step.position,
			source.Endpoint, source.ConfigurationIdentity, &provider, &pending, step.choice)
		if catalogConfirmationBusy(err) {
			return "", err
		}
		if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
			return "incomplete_coverage", nil
		}
		if err != nil {
			return "", err
		}
		if pending || provider == nil || provider.Source.ID != source.ID || provider.Release.ID != key.ProviderReleaseID ||
			provider.Position.ID != key.ProviderTrackID || !publicationProviderPositionIsExact(*provider) {
			return "incomplete_coverage", nil
		}
		provider.OutputContainer = current.Audio.Facts.Container
		bound = provider.RecordingBound
		protection, err := BuildPublicationProviderTagProtection(provider)
		if err != nil {
			return "manual_fields", nil
		}
		revision = provider.ProjectionDigest
		step.approval.Scope = musicbrainzMetadataReconciliationScope
		refresh = &PublicationProviderTagRefresh{PathTemplate: inputs.Template, CatalogSwitch: catalogSwitch}
		base := first.PublicationPathTokens()
		refresh.AfterPathTokens = BuildMusicBrainzPublicationPathTokens(provider, base, protection.Keys)
		components, err := publication.RenderPathFromTokens(inputs.Template, strings.TrimPrefix(path.Ext(diff.BeforePath), "."), refresh.AfterPathTokens)
		if err != nil {
			return "invalid_target_path", nil
		}
		refresh.TargetRelativePath = strings.Join(components, "/")
		step.delta, err = metadataProjectionDelta(provider, base, tags, protection.Keys, inputs.Template, diff.BeforePath, catalogSwitch)
		if err != nil {
			return "projection_unavailable", nil
		}
		inputs.Projections = append(inputs.Projections, []any{provider.Digest, protection.Keys, refresh.AfterPathTokens, step.delta})
		projection, err := BuildMusicBrainzReconciliationProjection(*provider, tags, catalogSwitch)
		if err != nil {
			return "projection_unavailable", nil
		}
		desired, err = publication.ApplyProviderTagPatch(tags, projection.Tags, protection.Keys)
		if err != nil {
			return "projection_unavailable", nil
		}
		// The queued patch must reproduce the complete reviewed projection,
		// including removals and protected absences.
		applied := tags
		if step.delta != nil {
			applied, err = publication.ApplyProviderTagPatch(tags, step.delta.AfterTags, protection.Keys)
			if err != nil {
				return "projection_unavailable", nil
			}
		}
		if len(metadataTagChanges(applied, desired)) != 0 {
			return "incomplete_projection", nil
		}
	default:
		return "source_unavailable", nil
	}
	if !metadataSourceManualFieldsPreserved(first, bound, tags, desired) {
		return "manual_fields", nil
	}
	diff.Tags = metadataTagChanges(tags, desired)
	if !metadataManagedChanges(tags, desired, diff.Tags) {
		return "protected_tags", nil
	}
	if inputs.planner == nil {
		return "planner_unavailable", nil
	}
	nodes, err := inputs.planner(ctx, inputs.Output, first, refresh)
	if err != nil {
		return "namespace_unconfirmed", ctx.Err()
	}
	// Include stable reservation identities only. New canonical components
	// are random and have no identity until admission.
	manifest := slices.Clone(nodes)
	for i, node := range manifest {
		if !slices.ContainsFunc(first.NamespaceClaims, func(c PublicationNamespaceClaim) bool { return c.CanonicalKey == node.CanonicalKey }) {
			manifest[i].CanonicalKey = ""
		}
	}
	inputs.Projections = append(inputs.Projections, manifest, first.Library.NamespaceManifest)
	diff.AfterPath = metadataPlannedFile(nodes)
	// Independent workers can run in either order. Reject a destination
	// that changes when earlier proposals occupy their planned names.
	if len(inputs.claims) > len(first.NamespaceClaims) {
		first.NamespaceClaims = inputs.claims
		nodes, err = inputs.planner(ctx, inputs.Output, first, refresh)
		if err != nil || metadataPlannedFile(nodes) != diff.AfterPath {
			return "path_conflict", ctx.Err()
		}
	}
	inputs.reserve(nodes, step.position)
	if diff.AfterPath == "" || path.Ext(diff.BeforePath) != path.Ext(diff.AfterPath) {
		return "invalid_target_path", nil
	}
	if key.Provider == "musicbrainz" && diff.AfterPath != diff.BeforePath && (step.delta == nil || len(step.delta.AfterPathTokens) == 0) {
		return "incomplete_projection", nil
	}
	step.approval.TargetPath = diff.AfterPath
	diff.Empty = len(diff.Tags) == 0 && diff.BeforePath == diff.AfterPath
	*output = editionProjection{tags: desired, revision: revision, bound: bound}
	return "", nil
}

func metadataSourceManualFieldsPreserved(first *LibraryFirstPublicationContext, bound bool, current, desired map[string][]string) bool {
	// Lyrics belong to the position and are outside the edition writer's patch.
	position := first.Metadata.Position.Envelope
	field, ok := position.Desired["synced_lyrics"]
	if !ok || field.Authority != librarymetadata.AuthorityManual {
		return catalogManualFieldsPreserved(first, bound, desired)
	}
	lyrics := current["LYRICS"]
	if !slices.Equal(lyrics, desired["LYRICS"]) {
		return false
	}
	switch field.State {
	case librarymetadata.StateValue:
		if len(lyrics) != 1 || field.Value != lyrics[0] {
			return false
		}
	case librarymetadata.StateExplicitEmpty, librarymetadata.StateAbsent:
		if len(lyrics) != 0 {
			return false
		}
	default:
		return false
	}
	copyFirst := *first
	position.Desired = maps.Clone(position.Desired)
	delete(position.Desired, "synced_lyrics")
	copyFirst.Metadata.Position.Envelope = position
	return catalogManualFieldsPreserved(&copyFirst, bound, desired)
}

// Restrict both projections to the edition writer's managed keys. CURRENT
// lyrics and arbitrary user tags have no edition authority.
func metadataManagedChanges(before, after map[string][]string, changes map[string]MetadataTagChange) bool {
	managed := publication.EditionTagPatch(before, after)
	for key := range changes {
		if _, ok := managed[key]; !ok {
			return false
		}
	}
	return true
}

func metadataSourceCurrentTokens(base map[string]string, tags map[string][]string, protected []string) map[string]string {
	tokens := reviewedPathTokens(base, tags, protected)
	// The target edition says nothing about the identity written to CURRENT.
	delete(tokens, "ALBUM_MBID")
	delete(tokens, "ALBUM_MBID_PART")
	if values := tags["MUSICBRAINZ_ALBUMID"]; len(values) == 1 {
		if id, err := uuid.Parse(values[0]); err == nil {
			setReleaseMBIDTemplateTokens(tokens, &id)
		}
	}
	return tokens
}

func omitEmptyPathTokens(delta *PublicationMusicBrainzDelta) {
	// Represent missing values by absence on each side of the path change.
	for _, tokens := range []map[string]string{delta.BeforePathTokens, delta.AfterPathTokens} {
		maps.DeleteFunc(tokens, func(_ string, value string) bool { return value == "" })
	}
}

func metadataProjectionDelta(provider *PublicationProviderTagContext, base map[string]string, tags map[string][]string,
	protected []string, template, current string, catalogSwitch bool,
) (*PublicationMusicBrainzDelta, error) {
	before := musicBrainzPublicationBefore{
		catalogSwitch: catalogSwitch, context: provider, base: base, tags: tags, protected: protected,
		pathTokens: metadataSourceCurrentTokens(base, tags, protected), extension: strings.TrimPrefix(path.Ext(current), "."),
	}
	delta, err := musicBrainzProjectionDelta(provider.Source, template, before, provider)
	if err != nil || delta == nil {
		return delta, err
	}
	// The queue prunes explicit clears of already absent tags. Sign the
	// same delta when another field or the path still needs a rewrite.
	for key, after := range delta.AfterTags {
		if publicationDeltaTagsEqual(tags[key], after) {
			delete(delta.BeforeTags, key)
			delete(delta.AfterTags, key)
		}
	}
	omitEmptyPathTokens(delta)
	if len(delta.AfterTags)+len(delta.AfterPathTokens) == 0 {
		return nil, nil
	}
	return delta, nil
}

func metadataPlannedFile(nodes []PublicationNamespaceNode) string {
	var target string
	for _, node := range nodes {
		if node.NodeKind == "file" {
			if target != "" {
				return ""
			}
			target = node.RelativePath
		}
	}
	return target
}

// Include tentative names in subsequent native plans, without persisting
// reservations or hashing random canonical keys into the preview token.
func (inputs *metadataSourceInputs) reserve(nodes []PublicationNamespaceNode, position uuid.UUID) {
	for _, node := range nodes {
		if slices.ContainsFunc(inputs.claims, func(c PublicationNamespaceClaim) bool { return c.CanonicalKey == node.CanonicalKey }) {
			continue
		}
		claim := PublicationNamespaceClaim{CanonicalKey: node.CanonicalKey, RelativePath: node.RelativePath, NodeKind: node.NodeKind}
		if node.NodeKind == "file" {
			claim.OwnerPositionID = &position
		} else {
			claim.DirectoryScopeKey = &node.DirectoryScope
		}
		inputs.claims = append(inputs.claims, claim)
	}
}
