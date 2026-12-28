package persistence

import (
	"bytes"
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
		`provider_id=? AND provider_recording_id=? AND local_recording_id=? AND xmin::text=?`),
		merge.TargetProviderEntityID, merge.ProviderID, merge.OldProviderEntityID, merge.OldOwnerID, merge.oldRecordingVersion)
	if err != nil {
		return "", fmt.Errorf("move MusicBrainz recording binding: %w", err)
	}
	if n != 1 {
		return "", fmt.Errorf("musicbrainz recording binding changed during merge: %w", errMusicBrainzMergeStale)
	}
	return "", notifyProviderLocalBindings(ctx, tx, "recording", merge.OldOwnerID)
}

// The move checks the old row itself. On refusal neither row was moved.
// Compare unchanged rows at write time so a concurrent promotion cannot
// slip between validation and commit. Missing bindings use the graph CAS.
func (merge musicBrainzMergeContext) validateUnmovedRecordings(ctx context.Context, tx bun.Tx, refused bool) error {
	rows := [...]struct {
		id, owner uuid.UUID
		version   string
	}{
		{merge.OldProviderEntityID, merge.OldOwnerID, merge.oldRecordingVersion},
		{merge.TargetProviderEntityID, merge.TargetOwnerID, merge.targetRecordingVersion},
	}
	// Opposite refusals compare the same two tuples. Keep each xmin with
	// its binding and acquire both in provider UUID order in either direction.
	if bytes.Compare(rows[0].id[:], rows[1].id[:]) > 0 {
		rows[0], rows[1] = rows[1], rows[0]
	}
	for _, row := range rows {
		if row.owner == uuid.Nil || (!refused && row.id == merge.OldProviderEntityID) {
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE provider_local_recording SET method=method
			WHERE provider_id=? AND provider_recording_id=? AND local_recording_id=? AND xmin::text=?`,
			merge.ProviderID, row.id, row.owner, row.version)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errMusicBrainzMergeStale
		}
	}
	return nil
}

func musicBrainzRecordingBindingIncompatible(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (bool, error) {
	// Bindings alone are not all the evidence: a local track can be mapped to
	// a provider track even if the recording association was edited manually.
	// Check both provider recordings' mapped positions without coalescing any.
	owner := merge.OldOwnerID
	if owner == uuid.Nil {
		owner = merge.TargetOwnerID
	}
	return recordingBindingIncompatible(ctx, tx, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
		merge.OldMBID, merge.TargetMBID, owner, false)
}

const affectedRecordingPositionsSQL = `WITH affected_recording AS (
		SELECT r.id FROM provider_recording r
		WHERE r.provider_id=? AND (r.id IN (?,?) OR EXISTS (
			SELECT 1 FROM musicbrainz_accepted_alias a
			WHERE a.provider_id=r.provider_id AND a.entity_kind='recording' AND a.old_mbid::text=r.provider_key
			  AND a.target_mbid IN (?::uuid,?::uuid)
		))
	), mapped AS (
		SELECT b.provider_id,b.provider_track_id,r.id,r.recording_id
		FROM provider_local_track b JOIN release_track r ON r.track_id=b.local_track_id
		UNION ALL
		SELECT m.provider_id,m.provider_track_id,r.id,r.recording_id
		FROM metadata_edition_track m JOIN release_track r ON r.id=m.position_id
	), affected_positions AS (
		SELECT position.id,position.recording_id FROM provider_release_track track
		JOIN mapped position ON (position.provider_id,position.provider_track_id)=(track.provider_id,track.id)
		WHERE (? OR track.provider_id=?) AND (
		    track.recording_id IN (SELECT id FROM affected_recording) OR EXISTS (
		        SELECT 1 FROM provider_source_release_track st
		        WHERE st.provider_id=track.provider_id
		         AND st.track_id=track.id AND st.present AND st.recording_id IN (SELECT id FROM affected_recording)
		    )
		)
	)`

func recordingBindingIncompatible(ctx context.Context, tx bun.Tx, provider, oldID, targetID uuid.UUID,
	oldKey, targetKey string, owner uuid.UUID, includeOtherCatalogs bool,
) (bool, error) {
	var incompatible bool
	if err := tx.NewRaw(affectedRecordingPositionsSQL+`
	SELECT EXISTS (
		SELECT 1 FROM affected_positions
		WHERE ?::uuid='00000000-0000-0000-0000-000000000000'::uuid OR recording_id IS DISTINCT FROM ?::uuid
	)`, provider, oldID, targetID, oldKey, targetKey, includeOtherCatalogs, provider, owner, owner).
		Scan(ctx, &incompatible); err != nil {
		return false, fmt.Errorf("check local positions for recording rebind: %w", err)
	}
	return incompatible, nil
}
