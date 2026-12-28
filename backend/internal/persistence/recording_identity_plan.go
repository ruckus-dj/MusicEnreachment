package persistence

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const recordingIdentityDomain = "recording_identity/v1"

type recordingIdentityPlan struct {
	scope   recordingIdentityScope
	owners  recordingIdentityOwners
	preview RecordingIdentityPreview
	planner MetadataSourcePlanner
	proof   manualRematchProof
	graph   string
	albums  []recordingIdentityAlbum
	maps    []string
	cards   recordingIdentityCards
	effects string
}

func (repository *LibraryRepository) PreviewRecordingIdentity(ctx context.Context, i RecordingIdentityIntent, proofs RecordingIdentityProofs) (RecordingIdentityPreview, error) {
	if !i.valid() || proofs == nil {
		return RecordingIdentityPreview{}, ErrRecordingIdentityInvalid
	}
	plan := recordingIdentityPlan{planner: repository.catalogMatchPath}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		releases, err := recordingIdentityReleases(ctx, tx, i)
		if err != nil {
			return err
		}
		source, _, err := CatalogMusicBrainzSource(ctx, tx)
		if err != nil {
			return err
		}
		plan.scope = recordingIdentityScope{RecordingIdentityIntent: i, Source: source}
		if err := plan.read(ctx, tx, releases, proofs); err != nil {
			return err
		}
		// A missing card can prevent the projection reader from running.
		// Keep any unproven pending work visible in that preview too.
		for _, p := range plan.preview.Positions {
			if p.Pending && !p.PendingProven {
				plan.at(p, "pending_unverified")
			}
		}
		return nil
	})
	if err != nil {
		return RecordingIdentityPreview{}, err
	}
	return plan.preview, nil
}

func (plan *recordingIdentityPlan) block(code string) {
	plan.at(RecordingIdentityPosition{}, code)
}

func (plan *recordingIdentityPlan) at(p RecordingIdentityPosition, code string) {
	b := RecordingIdentityBlocker{code, p.ReleaseID, p.PositionID}
	if !slices.Contains(plan.preview.Blockers, b) {
		plan.preview.Blockers = append(plan.preview.Blockers, b)
	}
}

func (plan *recordingIdentityPlan) read(ctx context.Context, tx bun.Tx, releases []uuid.UUID, proofs RecordingIdentityProofs) error {
	v := &plan.preview
	*v = RecordingIdentityPreview{
		RecordingIdentityIntent: plan.scope.RecordingIdentityIntent, AffectedReleases: len(releases),
		Positions: []RecordingIdentityPosition{}, Blockers: []RecordingIdentityBlocker{},
	}
	if err := plan.readOwners(ctx, tx); err != nil {
		return err
	}
	ready := len(v.Blockers) == 0
	if ready {
		if err := plan.observe(ctx, tx); err != nil {
			return err
		}
	}
	for _, id := range releases {
		if err := plan.readAlbum(ctx, tx, id); err != nil {
			return err
		}
	}
	v.AffectedPositions = len(v.Positions)
	if !ready {
		return nil
	}
	foreign, err := plan.foreign(ctx, tx)
	if err != nil {
		return err
	}
	if foreign {
		plan.block("foreign_position")
	}
	cards, err := proofs.recordingIdentityCards(ctx, tx, plan.scope)
	if err != nil {
		return err
	}
	plan.cards = cards
	if cards.Blocker != "" {
		plan.block(cards.Blocker)
		return nil
	}
	if !validSHA256(cards.Digest) || strings.TrimSpace(cards.CurrentLabel) == "" || strings.TrimSpace(cards.TargetLabel) == "" {
		plan.block("target_unverified")
		return nil
	}
	v.Current.Label, v.Target.Label = cards.CurrentLabel, cards.TargetLabel
	if err := plan.project(ctx, tx, proofs); err != nil {
		return err
	}
	if len(v.Blockers) != 0 {
		return nil
	}
	v.Complete = true
	s := plan.scope
	v.Token, err = metadataDigest(recordingIdentityDomain, *v, s.Source, plan.owners, plan.graph,
		plan.maps, plan.albums, cards.Digest, plan.effects)
	return err
}

func (plan *recordingIdentityPlan) project(ctx context.Context, tx bun.Tx, proofs RecordingIdentityProofs) error {
	v := &plan.preview
	result, err := proofs.recordingIdentityEffects(ctx, tx, plan.scope, plan.albums, v.Positions)
	if err != nil {
		return err
	}
	plan.effects = result.Digest
	if !validSHA256(result.Digest) || len(result.Positions) != len(v.Positions) {
		plan.block("projection_unverified")
	}
	for j := range v.Positions {
		p := &v.Positions[j]
		r := result.Positions[p.PositionID]
		p.ProviderRecording = r.ProviderRecording
		p.RecordingBoundBefore, p.RecordingBoundAfter = r.RecordingBoundBefore, r.RecordingBoundAfter
		p.PendingProven = r.PendingProven
		if r.Blocker != "" {
			plan.at(*p, r.Blocker)
		}
		if p.Pending && (!p.PendingProven || p.PendingSource == nil) {
			plan.at(*p, "pending_unverified")
		}
		if !p.validBounds(plan.scope.RecordingIdentityIntent) || !r.Effects.Complete ||
			!r.Effects.Before.valid(p.Published) || !r.Effects.After.valid(p.Published) ||
			p.Published && r.Effects.File != "unchanged" || !p.Published && r.Effects.File != "unpublished" {
			plan.at(*p, "projection_unverified")
			continue
		}
		p.Effects = r.Effects
	}
	return nil
}

func (p RecordingIdentityPosition) validBounds(i RecordingIdentityIntent) bool {
	r := p.ProviderRecording
	if r == nil {
		return !p.RecordingBoundBefore && !p.RecordingBoundAfter
	}
	if r.ID == uuid.Nil || strings.TrimSpace(r.Label) == "" || p.Effective == nil ||
		r.Namespace != "local" && r.Namespace != "musicbrainz" {
		return false
	}
	if r.Namespace != i.Provider {
		return p.RecordingBoundBefore == p.RecordingBoundAfter
	}
	return (!p.RecordingBoundBefore || r.ID == i.CurrentID) && (!p.RecordingBoundAfter || r.ID == i.TargetID)
}

func (projection *RecordingIdentityProjection) valid(published bool) bool {
	if projection == nil || projection.Tags == nil || published && projection.RelativePath == nil {
		return false
	}
	for _, values := range projection.Tags {
		if values == nil {
			return false
		}
	}
	return projection.RelativePath == nil || frozenPublicationRelativePath(*projection.RelativePath)
}
