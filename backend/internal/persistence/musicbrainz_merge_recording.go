package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

func moveMusicBrainzRecordingBinding(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
	incompatible, err := musicBrainzRecordingBindingIncompatible(ctx, tx, merge)
	if err != nil {
		return "", err
	}
	if incompatible {
		return "local_recording_conflict", nil
	}
	if merge.OldOwnerID == uuid.Nil {
		return "", nil
	}
	if err := bindingidentity.ProvisionEntity(ctx, tx, "recording", merge.ProviderID, merge.TargetProviderEntityID); err != nil {
		return "", err
	}
	n, err := writeCatalogBinding(ctx, tx, "recording", bindingidentity.MoveProvisionedSQL("recording", "",
		`provider_id=? AND provider_recording_id=? AND local_recording_id=?`),
		merge.TargetProviderEntityID, merge.ProviderID, merge.OldProviderEntityID, merge.OldOwnerID)
	if err != nil {
		return "", fmt.Errorf("move MusicBrainz recording binding: %w", err)
	}
	if n != 1 {
		return "", fmt.Errorf("musicbrainz recording binding changed during merge: %w", errMusicBrainzMergeStale)
	}
	return "", notifyProviderLocalBindings(ctx, tx, "recording", merge.OldOwnerID)
}

func musicBrainzRecordingBindingIncompatible(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (bool, error) {
	// Bindings alone are not all the evidence: a local track can be mapped to
	// a provider track even if the recording association was edited manually.
	// Check both provider recordings' mapped positions without coalescing any.
	owner := merge.OldOwnerID
	if owner == uuid.Nil {
		owner = merge.TargetOwnerID
	}
	var incompatible bool
	if err := tx.NewRaw(`WITH affected_recording AS (
		SELECT r.id FROM provider_recording r
		WHERE r.provider_id=? AND (r.id IN (?,?) OR EXISTS (
			SELECT 1 FROM musicbrainz_accepted_alias a
			WHERE a.provider_id=r.provider_id AND a.entity_kind='recording' AND a.old_mbid::text=r.provider_key
			  AND a.target_mbid IN (?::uuid,?::uuid)
		))
	)
	SELECT EXISTS (
		SELECT 1 FROM provider_release_track track
		JOIN provider_local_track binding
		  ON (binding.provider_id,binding.provider_track_id)=(track.provider_id,track.id)
		JOIN release_track position ON position.track_id=binding.local_track_id
		WHERE track.provider_id=? AND (
		    track.recording_id IN (SELECT id FROM affected_recording) OR EXISTS (
		        SELECT 1 FROM provider_source_release_track st
		        WHERE st.provider_id=track.provider_id
		         AND st.track_id=track.id AND st.present AND st.recording_id IN (SELECT id FROM affected_recording)
		    )
		) AND (?::uuid='00000000-0000-0000-0000-000000000000'::uuid OR position.recording_id IS DISTINCT FROM ?::uuid)
	)`, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID, merge.OldMBID, merge.TargetMBID,
		merge.ProviderID, owner, owner).
		Scan(ctx, &incompatible); err != nil {
		return false, fmt.Errorf("check local positions for MusicBrainz recording rebind: %w", err)
	}
	return incompatible, nil
}
