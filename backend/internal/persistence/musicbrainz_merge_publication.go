package persistence

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func mergeFreshAfter(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func readMusicBrainzMergeBindingPositions(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, error) {
	positions, err := readPublicationBindingPositions(ctx, tx, merge.Kind, merge.ProviderID,
		[]uuid.UUID{merge.OldOwnerID, merge.TargetOwnerID},
		[]uuid.UUID{merge.OldProviderEntityID, merge.TargetProviderEntityID})
	if err != nil {
		return nil, err
	}
	if merge.Kind == "recording" {
		// A mapped predecessor can be visible only in a secondary source
		// and its position need not carry either local recording owner.
		var mapped []uuid.UUID
		err = tx.NewRaw(affectedRecordingPositionsSQL+`
			SELECT DISTINCT id FROM affected_positions ORDER BY id`,
			merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
			merge.OldMBID, merge.TargetMBID, false, merge.ProviderID).Scan(ctx, &mapped)
		return append(positions, mapped...), err
	}
	if merge.Kind != "release" {
		return positions, err
	}
	// The ordinary binding reader deliberately excludes saved decisions.
	// Only effective positions on the retiring edition change metadata.
	var accepted []uuid.UUID
	err = tx.NewRaw(`SELECT r.id FROM metadata_edition e JOIN release_track r ON r.release_id=e.release_id
			AND (e.position_id IS NULL OR e.position_id=r.id)
		CROSS JOIN LATERAL (SELECT r.release_id,r.id AS position_id,true AS include_saved) target
		JOIN LATERAL (`+acceptedMetadataPairSQL+`) choice ON true
		WHERE e.provider_id=? AND e.provider_release_id=? AND choice.decision_id=e.decision_id ORDER BY r.id`,
		merge.ProviderID, merge.OldProviderEntityID).Scan(ctx, &accepted)
	return append(positions, accepted...), err
}
