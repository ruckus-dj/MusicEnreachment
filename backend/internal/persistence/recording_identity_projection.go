package persistence

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// A nil view always reads the database. Only the counterfactual side needs
// a view, even when rebuilding the preview after the actual MOVE.
type recordingBindingView struct {
	providerID, localID, entityID uuid.UUID
	key, method                   string
	origin                        *string
}

func (v *recordingBindingView) entity(provider, local uuid.UUID) *uuid.UUID {
	if v == nil || v.providerID != provider || v.localID != local {
		return nil
	}
	return &v.entityID
}

func (s recordingIdentityScope) bindingView(after bool) *recordingBindingView {
	if s.AfterMove == after {
		return nil
	}
	v := &recordingBindingView{
		providerID: s.ProviderID, localID: s.RecordingID,
		entityID: s.TargetEntityID, key: s.TargetKey, method: "manual",
	}
	if !after {
		v.entityID, v.key, v.method = s.OldEntityID, s.OldKey, s.MethodBefore
		if s.OriginBefore != "" {
			v.origin = &s.OriginBefore
		}
	}
	return v
}

// A side has one tentative namespace for the entire recording. Keep the
// installed claims separate so each plan must also work in isolation.
type identityProjectionSide struct {
	view       *recordingBindingView
	installed  []PublicationNamespaceClaim
	claims     []PublicationNamespaceClaim
	collisions map[string]bool
	files      map[string]uuid.UUID
	evidence   []any
}

type identityProjectionPosition struct {
	album   *recordingIdentityAlbum
	row     catalogMatchRow
	current TrackPublication
	guard   MetadataSourceGuard
}

func (*LibraryRepository) recordingIdentityEffects(ctx context.Context, tx bun.Tx, scope recordingIdentityScope,
	albums []recordingIdentityAlbum, positions []RecordingIdentityPosition,
) (recordingIdentityEffects, error) {
	result := recordingIdentityEffects{Positions: make(map[uuid.UUID]recordingIdentityEffect, len(positions))}
	if len(albums) == 0 || len(positions) == 0 {
		return result, nil
	}
	epoch := albums[0].Inputs.Epoch
	// The album fence covers claims. A reservation or abandonment can
	// change their availability without updating the claim itself.
	if scope.Locked && !scope.AfterMove {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE publication_namespace_reservation,
			publication_root_abandonment IN SHARE MODE NOWAIT`); err != nil {
			return result, err
		}
	}
	var evidence []any
	index := make(map[uuid.UUID]*identityProjectionPosition, len(positions))
	for i := range albums {
		album := &albums[i]
		if album.Inputs.Epoch != epoch {
			return result, ErrRecordingIdentityStale
		}
		evidence = append(evidence, album.ReleaseID, album.Inputs.Work, album.Inputs.Guards, album.Inputs.Current)
		for _, row := range album.Rows {
			if row.RecordingID == scope.RecordingID {
				index[row.PositionID] = &identityProjectionPosition{album: album, row: row}
			}
		}
		for _, current := range album.Inputs.Current {
			if item := index[current.PositionID]; item != nil {
				item.current = current
			}
		}
		for _, guard := range album.Inputs.Guards {
			if item := index[guard.PositionID]; item != nil {
				item.guard = guard
			}
		}
	}
	claims, err := readPublicationNamespaceClaims(ctx, tx, epoch)
	if err != nil {
		return result, err
	}
	for _, after := range []bool{false, true} {
		side := identityProjectionSide{
			view: scope.bindingView(after), installed: claims, claims: slices.Clip(claims),
			collisions: make(map[string]bool), files: make(map[string]uuid.UUID),
		}
		for _, p := range positions {
			if p.Current != nil {
				side.collisions[p.Current.RelativePath] = false
			}
		}
		for _, p := range positions {
			item := index[p.PositionID]
			if item == nil || item.album.ReleaseID != p.ReleaseID || p.RecordingID != scope.RecordingID {
				return result, ErrRecordingIdentityStale
			}
			r := result.Positions[p.PositionID]
			if !after {
				r.PendingProven = p.Pending
			}
			if p.Pending {
				if err := item.proveGuard(ctx, tx, scope.Source, &side); err != nil {
					if ctx.Err() != nil || errors.Is(err, ErrMatchingLocalCatalogLocked) || deliverydiagnostic.SQLStateOf(err) != "" {
						return result, err
					}
					r.PendingProven = false
				}
			}
			p.PendingProven = r.PendingProven
			projection, recording, bound, blocker, err := side.project(ctx, tx, scope.Source, item, p)
			if err != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				if errors.Is(err, ErrMatchingLocalCatalogLocked) || deliverydiagnostic.SQLStateOf(err) != "" {
					return result, err
				}
			}
			if r.Blocker == "" {
				r.Blocker = blocker
			}
			if after {
				if !samePairRecording(r.ProviderRecording, recording) && r.Blocker == "" {
					r.Blocker = "binding_changed"
				}
				r.Effects.After, r.RecordingBoundAfter = projection, bound
			} else {
				r.ProviderRecording = recording
				r.Effects.Before, r.RecordingBoundBefore = projection, bound
			}
			result.Positions[p.PositionID] = r
		}
		for _, p := range positions {
			if p.Current == nil || !side.collisions[p.Current.RelativePath] {
				continue
			}
			r := result.Positions[p.PositionID]
			projection := r.Effects.Before
			if after {
				projection = r.Effects.After
			}
			if projection != nil && projection.RelativePath != nil && *projection.RelativePath != p.Current.RelativePath {
				r.Blocker = "path_conflict"
				result.Positions[p.PositionID] = r
			}
		}
		evidence = append(evidence, side.evidence)
	}
	for _, p := range positions {
		r := result.Positions[p.PositionID]
		r.Effects.File = "blocked"
		if r.Blocker != "" {
			r.PendingProven = false
		}
		if r.Blocker == "" && r.Effects.Before.valid(p.Published) && r.Effects.After.valid(p.Published) {
			r.Effects.Complete = true
			r.Effects.File = "unpublished"
			if p.Published {
				r.Effects.File = "unchanged"
			}
		}
		result.Positions[p.PositionID] = r
	}
	result.Digest, err = metadataDigest(recordingIdentityDomain, epoch, claims, evidence)
	return result, err
}

func samePairRecording(a, b *RecordingIdentityRecording) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (item *identityProjectionPosition) proveGuard(ctx context.Context, tx bun.Tx, source catalogdb.Source, side *identityProjectionSide) error {
	inputs := item.album.Inputs
	if !item.row.GuardValid || !item.row.Proven || item.row.Busy || inputs.Active ||
		item.guard.RequestID == uuid.Nil || item.current.Generation == uuid.Nil {
		return ErrPublicationAdmissionConflict
	}
	inputs.claims = side.installed
	return inputs.checkCatalogMatchGuard(ctx, tx, item.album.ReleaseID, item.current, item.guard, source, side.view)
}

func (side *identityProjectionSide) project(ctx context.Context, tx bun.Tx, source catalogdb.Source,
	item *identityProjectionPosition, p RecordingIdentityPosition,
) (*RecordingIdentityProjection, *RecordingIdentityRecording, bool, string, error) {
	choice, err := readMetadataEdition(ctx, tx, p.ReleaseID, p.PositionID)
	if err != nil {
		return nil, nil, false, "missing_snapshot", err
	}
	if choice.Code == "" {
		if p.Effective != nil || p.Published || choice.Disabled {
			return nil, nil, false, "missing_snapshot", nil
		}
	} else if p.Effective == nil || choice.Code != p.Effective.Provider ||
		choice.ProviderReleaseID != p.Effective.EditionID || choice.ProviderTrackID != p.Effective.ProviderTrackID {
		return nil, nil, false, "missing_snapshot", nil
	}
	if choice.Code == "musicbrainz" && (source.ID == uuid.Nil || choice.ProviderID != source.ProviderID) {
		return nil, nil, false, "source_unavailable", nil
	}
	choice.binding = side.view
	inputs := item.album.Inputs
	var library *LibraryPublicationContext
	if err := readLibraryPublicationContextTx(ctx, tx, p.ReleaseID, p.PositionID, &library); err != nil {
		return nil, nil, false, "missing_snapshot", err
	}
	if library.ActiveEpoch != inputs.Epoch || p.Published != (p.Current != nil) ||
		p.Published != (library.Current != nil && library.Current.Record.Epoch == inputs.Epoch) {
		return nil, nil, false, "missing_snapshot", nil
	}
	if !p.Published {
		library.Current = nil
	} else if library.Current.Record.Generation != p.Current.Generation || library.Current.Record.RelativePath != p.Current.RelativePath ||
		p.Current.OutputEpoch != inputs.Epoch || p.Current.Tags == nil {
		return nil, nil, false, "missing_snapshot", nil
	}
	first := &LibraryFirstPublicationContext{Library: library, TemplateTokens: make(map[string]string)}
	var position firstPublicationPosition
	if err := readFirstPublicationTagsForEdition(ctx, tx, first, &position, choice); err != nil {
		return nil, nil, false, "projection_unverified", err
	}
	facts := first.providerFacts
	if position.RecordingID == nil || *position.RecordingID != p.RecordingID || position.TrackID != p.TrackID ||
		facts == nil || len(first.Blockers) != 0 ||
		choice.Code != "" && (facts.DiscNumber == nil || !matchesMetadataPair(first, choice) || facts.PairRecording == nil) {
		return nil, nil, false, "missing_snapshot", nil
	}
	var recording *RecordingIdentityRecording
	if pair := facts.PairRecording; pair != nil {
		recording = &RecordingIdentityRecording{pair.Namespace, pair.ID, pair.Label}
		if strings.TrimSpace(pair.Label) == "" {
			return nil, recording, facts.RecordingBound, "missing_snapshot", nil
		}
	}
	side.evidence = append(side.evidence, p.PositionID, first.Metadata, facts, first.ArtistMetadataRevisions,
		first.ArtistDisambiguationDigest, first.GenreArtistDigest, first.ProviderGenreDigest, first.PublicationPathTokens())
	bound := facts.RecordingBound
	if !p.Published {
		tags, err := publication.ProjectTags(WithFirstPublicationTitle(first).Tags)
		if err != nil {
			return nil, recording, bound, "projection_unverified", err
		}
		if !catalogManualFieldsPreserved(first, bound, tags.Tags) {
			return nil, recording, bound, "manual_conflict", nil
		}
		return identityProjection(first, tags.Tags, nil), recording, bound, "", nil
	}
	first.NamespaceClaims = side.installed
	inputs.claims, inputs.Output.Collisions = side.claims, side.collisions
	key := MetadataSourceKey{choice.Code, choice.ProviderReleaseID, choice.ProviderTrackID}
	step := metadataSourceStep{catalogSelectionStep: catalogSelectionStep{epoch: inputs.Epoch, position: p.PositionID, choice: choice}}
	diff := MetadataSourceFileDiff{PositionID: p.PositionID, Generation: p.Current.Generation, BeforePath: p.Current.RelativePath}
	var projected editionProjection
	catalogSwitch := p.PendingProven && item.current.metadataSource().requiresFullProjection(choice)
	reason, err := inputs.projectEdition(ctx, tx, first, source, key, &diff, &step, &projected, catalogSwitch)
	if reason != "" || err != nil {
		return nil, recording, bound, identityProjectionBlocker(reason), err
	}
	if projected.bound != bound {
		return nil, recording, bound, "binding_changed", nil
	}
	if !metadataOverridesPreserved(inputs.Overrides, diff) {
		return nil, recording, bound, "manual_conflict", nil
	}
	if owner, exists := side.files[diff.AfterPath]; exists && owner != p.PositionID {
		return nil, recording, bound, "path_conflict", nil
	}
	side.files[diff.AfterPath] = p.PositionID
	side.claims = inputs.claims
	side.evidence = append(side.evidence, projected.revision, inputs.Projections)
	return identityProjection(first, projected.tags, &diff.AfterPath), recording, bound, "", nil
}

// An already absent key produces no patch. Keep explicit manual clears
// visible in both projections without altering CURRENT or guard inputs.
func identityProjection(first *LibraryFirstPublicationContext, tags map[string][]string, relativePath *string) *RecordingIdentityProjection {
	for _, owner := range []librarymetadata.Envelope{
		first.Metadata.Release.Envelope, first.Metadata.Position.Envelope,
		first.Metadata.Track.Envelope, first.Metadata.Recording.Envelope,
	} {
		for name, field := range owner.Desired {
			if field.Authority != librarymetadata.AuthorityManual || field.State != librarymetadata.StateExplicitEmpty {
				continue
			}
			for _, key := range publication.PublicationTagKeysForField(tagProtectionScope(owner.Scope), name) {
				if _, exists := tags[key]; !exists {
					tags[key] = []string{}
				}
			}
		}
	}
	return &RecordingIdentityProjection{Tags: tags, RelativePath: relativePath}
}

func identityProjectionBlocker(reason string) string {
	switch reason {
	case "manual_fields", "protected_tags":
		return "manual_conflict"
	case "path_conflict", "namespace_unconfirmed", "invalid_target_path":
		return "path_conflict"
	case "current_unconfirmed", "incomplete_coverage":
		return "missing_snapshot"
	case "source_unavailable":
		return reason
	default:
		return "projection_unverified"
	}
}
