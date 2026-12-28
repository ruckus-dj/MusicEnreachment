package persistence

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// A preview collects the same per-position decisions that a confirmed
// selection writes. No second projection is needed after switching editions.
type catalogSelectionPlan []catalogSelectionStep

type catalogSelectionStep struct {
	epoch, position uuid.UUID
	choice          metadataEdition
	scope           string
	delta           *PublicationMusicBrainzDelta
}

func (plan *catalogSelectionPlan) record(ctx context.Context, tx bun.Tx, step catalogSelectionStep) error {
	if plan == nil {
		return step.apply(ctx, tx)
	}
	*plan = append(*plan, step)
	return nil
}

func (step catalogSelectionStep) apply(ctx context.Context, tx bun.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope IN (?,?)`, step.epoch, step.position, musicbrainzMetadataReconciliationScope, localReviewScope); err != nil {
		return err
	}
	if step.scope != "" {
		return requestPublicationReconciliationWith(ctx, tx, step.epoch, []uuid.UUID{step.position}, []string{step.scope})
	}
	if step.delta != nil {
		return writeMusicBrainzPublicationDelta(ctx, tx, step.epoch, step.position, *step.delta)
	}
	return nil
}

// The switch leaves the local release, position and track in place. A
// recording is applicable only through the exact target recording binding.
func catalogManualFieldsPreserved(first *LibraryFirstPublicationContext, recordingBound bool, desired map[string][]string) bool {
	for _, owner := range []librarymetadata.Envelope{
		first.Metadata.Release.Envelope, first.Metadata.Position.Envelope,
		first.Metadata.Track.Envelope, first.Metadata.Recording.Envelope,
	} {
		for name, field := range owner.Desired {
			if field.Authority != librarymetadata.AuthorityManual {
				continue
			}
			if owner.Scope == librarymetadata.ScopeRecording && !recordingBound {
				return false
			}
			scope := tagProtectionScope(owner.Scope)
			if !publication.MatchesDesiredTag(desired, scope, name, field) {
				return false
			}
			if field.State == librarymetadata.StateValue && strings.HasSuffix(name, "_mbid") && !catalogIdentifierPreserved(first, name, field) {
				return false
			}
		}
	}
	return true
}

func catalogIdentifierPreserved(first *LibraryFirstPublicationContext, name string, field librarymetadata.FieldValue) bool {
	facts := first.providerFacts
	var id *uuid.UUID
	switch name {
	case "release_mbid":
		id = facts.ReleaseID
	case "release_group_mbid":
		id = facts.ReleaseGroupID
	case "release_track_mbid":
		id = facts.ReleaseTrackID
	case "recording_mbid":
		id = facts.RecordingID
	default:
		return false
	}
	return id != nil && field.Value == id.String()
}
