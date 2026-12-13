package persistence

import (
	"context"
	"fmt"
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

// Local rechecks own separate matching receipts and source holds. A generic
// publication attempt only owns its frozen output, not the live bindings.
func musicBrainzMergePublicationBlocked(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (bool, error) {
	var blocked bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM release_track p WHERE `+musicBrainzMergeAffectedPositions+` AND (
			EXISTS (SELECT 1 FROM matching_local_recheck_publication r
				WHERE (r.position_id=p.id OR r.predecessor_position_id=p.id) AND r.committed_at IS NULL)
			OR EXISTS (SELECT 1 FROM track_source src
				JOIN matching_local_recheck_source held ON held.media_variant_id=src.media_variant_id
				WHERE src.track_id=p.track_id)
		)
	)`, musicBrainzMergeAffectedPositionArgs(merge)...).Scan(ctx, &blocked)
	if err != nil {
		return false, fmt.Errorf("check Local recheck authority for MusicBrainz merge: %w", err)
	}
	return blocked, nil
}

func readMusicBrainzMergeBindingPositions(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, error) {
	return readPublicationBindingPositions(ctx, tx, merge.Kind, merge.ProviderID,
		[]uuid.UUID{merge.OldOwnerID, merge.TargetOwnerID},
		[]uuid.UUID{merge.OldProviderEntityID, merge.TargetProviderEntityID})
}

const musicBrainzMergeAffectedPositions = `(
			(?='release' AND (p.release_id IN (?,?) OR EXISTS (
				SELECT 1 FROM provider_local_track b JOIN provider_release_track t
				  ON (t.provider_id,t.id)=(b.provider_id,b.provider_track_id)
				WHERE b.provider_id=? AND b.local_track_id=p.track_id AND (t.release_id IN (?,?)
					OR EXISTS (SELECT 1 FROM provider_release pr JOIN musicbrainz_accepted_alias a
						ON a.provider_id=pr.provider_id AND a.entity_kind='release' AND a.old_mbid::text=pr.provider_key
						WHERE pr.provider_id=t.provider_id AND pr.id=t.release_id AND a.target_mbid IN (?::uuid,?::uuid)))
			)))
			OR (?='recording' AND (p.recording_id IN (?,?) OR EXISTS (
				SELECT 1 FROM provider_local_track b JOIN provider_release_track t
				  ON (t.provider_id,t.id)=(b.provider_id,b.provider_track_id)
				WHERE b.provider_id=? AND b.local_track_id=p.track_id AND (
					t.recording_id IN (?,?) OR EXISTS (SELECT 1 FROM provider_recording pr
						JOIN musicbrainz_accepted_alias a ON a.provider_id=pr.provider_id
							AND a.entity_kind='recording' AND a.old_mbid::text=pr.provider_key
						WHERE pr.provider_id=t.provider_id AND pr.id=t.recording_id AND a.target_mbid IN (?::uuid,?::uuid))
					OR EXISTS (
						SELECT 1 FROM provider_source_release_track st
						WHERE st.provider_id=t.provider_id AND st.track_id=t.id
						  AND st.present AND (st.recording_id IN (?,?) OR EXISTS (
							SELECT 1 FROM provider_recording pr JOIN musicbrainz_accepted_alias a
								ON a.provider_id=pr.provider_id AND a.entity_kind='recording' AND a.old_mbid::text=pr.provider_key
							WHERE pr.provider_id=st.provider_id AND pr.id=st.recording_id AND a.target_mbid IN (?::uuid,?::uuid)))
					)
				)
			)))
			OR (?='artist' AND (
				EXISTS (SELECT 1 FROM release_artist a WHERE a.release_id=p.release_id AND a.artist_id IN (?,?))
				OR EXISTS (SELECT 1 FROM local_release r WHERE r.id=p.release_id AND r.primary_artist_id IN (?,?))
				OR EXISTS (SELECT 1 FROM recording_artist a WHERE a.recording_id=p.recording_id AND a.artist_id IN (?,?))
				OR EXISTS (SELECT 1 FROM track_artist a WHERE a.track_id=p.track_id AND a.artist_id IN (?,?))
			))
		)`

func musicBrainzMergeAffectedPositionArgs(merge musicBrainzMergeContext) []any {
	return []any{
		merge.Kind, merge.OldOwnerID, merge.TargetOwnerID, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
		merge.OldMBID, merge.TargetMBID,
		merge.Kind, merge.OldOwnerID, merge.TargetOwnerID, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
		merge.OldMBID, merge.TargetMBID, merge.OldProviderEntityID, merge.TargetProviderEntityID, merge.OldMBID, merge.TargetMBID,
		merge.Kind, merge.OldOwnerID, merge.TargetOwnerID, merge.OldOwnerID, merge.TargetOwnerID,
		merge.OldOwnerID, merge.TargetOwnerID, merge.OldOwnerID, merge.TargetOwnerID,
	}
}
