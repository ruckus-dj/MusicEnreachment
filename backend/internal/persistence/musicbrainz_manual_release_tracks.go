package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// musicBrainzManualReleaseTrackPlan is ordered by the local release positions.
// A nil publication generation or source authority revision means no row exists.
type musicBrainzManualReleaseTrackPlan struct {
	PositionID              uuid.UUID       `json:"position_id" bun:"position_id"`
	LocalTrackID            uuid.UUID       `json:"local_track_id" bun:"local_track_id"`
	OldTrackID              *uuid.UUID      `json:"old_track_id" bun:"old_track_id"`
	TargetTrackID           uuid.UUID       `json:"target_track_id" bun:"-"`
	Medium                  int             `json:"medium" bun:"medium"`
	Position                int             `json:"position" bun:"position"`
	MetadataRevision        int64           `json:"metadata_revision" bun:"metadata_revision"`
	CurrentGeneration       *uuid.UUID      `json:"current_generation" bun:"current_generation"`
	SourceAuthorityRevision *uuid.UUID      `json:"source_authority_revision" bun:"source_authority_revision"`
	SourceAssociations      json.RawMessage `json:"source_associations" bun:"source_associations"`
	OldReleaseID            *uuid.UUID      `json:"-" bun:"old_release_id"`
	OldRecordingKey         string          `json:"-" bun:"old_recording_key"`
	LocalRecordingKey       string          `json:"-" bun:"local_recording_key"`
	LocalRecordingID        *uuid.UUID      `json:"-" bun:"local_recording_id"`
	Shared                  bool            `json:"-" bun:"shared"`
}

// Preview plans on a read-only snapshot; confirmation replans under the provider
// and matching fences. The mapping explicitly authorizes every destination,
// including changes in native track identity.
// A nonempty reason means the proposed plan cannot safely be used.
func planMusicBrainzManualReleaseTracks(ctx context.Context, tx bun.Tx,
	sourceID, providerID, oldReleaseID, targetReleaseID, localReleaseID uuid.UUID,
	targetMBID string, mapping map[uuid.UUID]uuid.UUID, mode musicBrainzManualReadMode,
) ([]musicBrainzManualReleaseTrackPlan, string, error) {
	const unverified = "release_positions_unverified"
	var positions []musicBrainzManualReleaseTrackPlan
	if err := tx.NewRaw(`SELECT p.id AS position_id,p.track_id AS local_track_id,
		b.provider_track_id AS old_track_id, old_track.release_id AS old_release_id,
		COALESCE(old_recording.provider_key,'') AS old_recording_key,
		p.recording_id AS local_recording_id,COALESCE(local_recording.provider_key,'') AS local_recording_key,
		p.medium,p.position,p.metadata_revision,pub.generation AS current_generation,
		authority.revision AS source_authority_revision,
		COALESCE((SELECT jsonb_agg(to_jsonb(s) ORDER BY s.id) FROM track_source s WHERE s.track_id=p.track_id),'[]'::jsonb) AS source_associations,
		EXISTS (SELECT 1 FROM release_track other WHERE other.track_id=p.track_id AND other.id<>p.id) AS shared
		FROM release_track p
		LEFT JOIN provider_local_track b ON b.provider_id=? AND b.local_track_id=p.track_id
		LEFT JOIN provider_release_track old_track ON (old_track.provider_id,old_track.id)=(b.provider_id,b.provider_track_id)
		LEFT JOIN provider_recording old_recording ON (old_recording.provider_id,old_recording.id)=(old_track.provider_id,old_track.recording_id)
		LEFT JOIN provider_local_recording r ON r.provider_id=? AND r.local_recording_id=p.recording_id
		LEFT JOIN provider_recording local_recording ON (local_recording.provider_id,local_recording.id)=(r.provider_id,r.provider_recording_id)
		LEFT JOIN track_publication pub ON pub.position_id=p.id
		LEFT JOIN position_source_authority authority ON authority.position_id=p.id
		WHERE p.release_id=? ORDER BY p.medium,p.position,p.id`+mode.lockClause(` FOR UPDATE OF p`),
		providerID, providerID, localReleaseID).Scan(ctx, &positions); err != nil {
		return nil, "", fmt.Errorf("read manual MusicBrainz release positions: %w", err)
	}
	if len(positions) == 0 || len(positions) != len(mapping) {
		return nil, unverified, nil
	}
	var oldBindings int
	if err := tx.NewRaw(`SELECT count(*) FROM provider_local_track b
		JOIN provider_release_track t ON (t.provider_id,t.id)=(b.provider_id,b.provider_track_id)
		WHERE t.provider_id=? AND t.release_id=?`, providerID, oldReleaseID).Scan(ctx, &oldBindings); err != nil {
		return nil, "", fmt.Errorf("count manual MusicBrainz release bindings: %w", err)
	}
	if oldBindings != len(positions) {
		return nil, unverified, nil
	}
	readTracks := readMusicBrainzManualSnapshotTracks
	recordingKeysEqual := musicBrainzSnapshotRecordingKeysEqual
	if mode == musicBrainzManualConfirmation {
		readTracks = func(ctx context.Context, tx bun.Tx, sourceID, providerID, releaseID uuid.UUID, releaseMBID string) (map[[2]int]musicBrainzReleaseMergeProvenTrack, error) {
			return readMusicBrainzReleaseMergeTracks(ctx, tx, nil, sourceID, providerID, releaseID, releaseMBID)
		}
		recordingKeysEqual = func(ctx context.Context, tx bun.Tx, providerID uuid.UUID, keys ...string) (bool, error) {
			return musicBrainzMergedRecordingKeysEqual(ctx, tx, nil, providerID, keys...)
		}
	}
	target, err := readTracks(ctx, tx, sourceID, providerID, targetReleaseID, targetMBID)
	if err != nil {
		return nil, "", err
	}
	if target == nil || len(target) < len(positions) {
		return nil, unverified, nil
	}
	seen := make(map[uuid.UUID]bool, len(positions))
	ids := make([]uuid.UUID, 0, len(positions))
	for i := range positions {
		position := &positions[i]
		if position.Shared {
			return nil, "shared_local_track", nil
		}
		id, ok := mapping[position.PositionID]
		track, proven := target[[2]int{position.Medium, position.Position}]
		if !ok || !proven || id != track.TrackID || seen[id] || position.OldTrackID == nil || position.OldReleaseID == nil || *position.OldReleaseID != oldReleaseID {
			return nil, unverified, nil
		}
		equal, err := recordingKeysEqual(ctx, tx, providerID, position.OldRecordingKey, position.LocalRecordingKey, track.RecordingKey)
		if err != nil {
			return nil, "", err
		}
		if !equal {
			return nil, "local_recording_conflict", nil
		}
		position.TargetTrackID = id
		seen[id] = true
		ids = append(ids, id)
	}
	var occupied bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_local_track
		WHERE provider_id=? AND provider_track_id IN (?))`, providerID, bun.List(ids)).Scan(ctx, &occupied); err != nil {
		return nil, "", fmt.Errorf("check manual MusicBrainz destination tracks: %w", err)
	}
	if occupied {
		return nil, "distinct_local_track_owners", nil
	}
	return positions, "", nil
}

func lockMusicBrainzManualRecordingKeys(ctx context.Context, tx bun.Tx, providerID uuid.UUID, keys []string) error {
	scopes := make([]string, 0, len(keys))
	for _, key := range keys {
		scopes = append(scopes, musicBrainzGraphKey("recording", key))
	}
	// The release scope is already held, so never wait for a recording merge.
	return lockMusicBrainzGraphKeysMode(ctx, tx, providerID, true, true, scopes)
}
