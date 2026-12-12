package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

func mergeFreshAfter(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// The caller holds either the automatic merge's bounded publication scope or
// the manual rematch's locks. Defer without recording a conflict.
func musicBrainzMergePublicationBlocked(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (bool, error) {
	var blocked bool
	if merge.Kind == "artist" {
		// A provider-tag attempt can depend on provider-only artist credits
		// not materialized in local credit rows. Its digest does not expose
		// those artist keys, so defer provider-wide artist binding writes
		// until the retained attempt settles, even for an inactive source.
		err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM track_publication_attempt a
			JOIN provider_source s ON s.id::text=(a.frozen_inputs#>>'{provider_tags,provider_source_id}')
			WHERE s.provider_id=?
		)`, merge.ProviderID).Scan(ctx, &blocked)
		if err != nil || blocked {
			return blocked, err
		}
	}
	err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM release_track p WHERE `+musicBrainzMergeAffectedPositions+` AND (
			EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=p.id)
			OR EXISTS (SELECT 1 FROM matching_local_recheck_publication r
				WHERE (r.position_id=p.id OR r.predecessor_position_id=p.id) AND r.committed_at IS NULL)
			OR EXISTS (SELECT 1 FROM track_source src
				JOIN matching_local_recheck_source held ON held.media_variant_id=src.media_variant_id
				WHERE src.track_id=p.track_id)
		)
	)`, musicBrainzMergeAffectedPositionArgs(merge)...).Scan(ctx, &blocked)
	if err != nil {
		return false, fmt.Errorf("check retained publication authority for MusicBrainz merge: %w", err)
	}
	return blocked, nil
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
