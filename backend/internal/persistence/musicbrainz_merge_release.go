package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

type musicBrainzReleaseMergeTrack struct {
	providerPositionTrackSource
	RecordingKey         string `bun:"recording_key"`
	RegistryRecordingKey string `bun:"registry_recording_key"`
}

type musicBrainzReleaseMergePosition struct {
	PositionID         uuid.UUID  `bun:"position_id"`
	LocalTrackID       uuid.UUID  `bun:"local_track_id"`
	OldTrackID         *uuid.UUID `bun:"old_track_id"`
	LocalRecordingID   *uuid.UUID `bun:"local_recording_id"`
	LocalRecordingKey  string     `bun:"local_recording_key"`
	Medium             int        `bun:"medium"`
	Position           int        `bun:"position"`
	UsedByOtherEdition bool       `bun:"used_by_other_edition"`
}

type musicBrainzReleaseTrackBindingMove struct {
	ReleaseID, PositionID, LocalTrackID, OldTrackID, TargetTrackID uuid.UUID
	Medium, Position                                               int
	LocalRecordingID                                               *uuid.UUID
	LocalRecordingKey                                              string
}

func moveMusicBrainzReleaseTrackBinding(ctx context.Context, tx bun.Tx, providerID uuid.UUID,
	move musicBrainzReleaseTrackBindingMove, manual bool, batch *metadataEdgeBatch,
) (bool, error) {
	if err := bindingidentity.ProvisionEntity(ctx, tx, "track", providerID, move.TargetTrackID); err != nil {
		return false, err
	}
	n, err := batch.writeCatalogBinding(ctx, tx, "track", bindingidentity.MoveProvisionedSQL("track", `,
		method=CASE WHEN ? THEN 'manual' ELSE method END,
		decision_origin=CASE WHEN ? THEN NULL ELSE decision_origin END`,
		`provider_id=? AND provider_track_id=? AND local_track_id=?
		AND EXISTS (
			SELECT 1 FROM release_track p
			JOIN provider_local_recording b ON b.provider_id=? AND b.local_recording_id=p.recording_id
			JOIN provider_recording r ON (r.provider_id,r.id)=(b.provider_id,b.provider_recording_id)
			WHERE p.id=? AND p.release_id=? AND p.track_id=? AND p.medium=? AND p.position=?
				AND p.recording_id=? AND r.provider_key=?
		)
		AND NOT EXISTS (
			SELECT 1 FROM release_track p WHERE p.track_id=? AND (p.release_id<>? OR (? AND p.id<>?))
		)`),
		move.TargetTrackID, manual, manual, providerID, move.OldTrackID, move.LocalTrackID,
		providerID, move.PositionID, move.ReleaseID, move.LocalTrackID, move.Medium, move.Position,
		move.LocalRecordingID, move.LocalRecordingKey, move.LocalTrackID, move.ReleaseID, manual, move.PositionID)
	if err != nil {
		return false, fmt.Errorf("move MusicBrainz track binding: %w", err)
	}
	return n == 1, nil
}

func moveMusicBrainzReleaseBinding(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
	if merge.OldProviderEntityID == uuid.Nil {
		return "", nil
	}
	moves, reason, err := planMusicBrainzMergedReleaseTracks(ctx, tx, merge.Graph, merge.ProviderSourceID,
		merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID, merge.OldOwnerID, merge.OldMBID, merge.TargetMBID)
	if reason != "" || err != nil || merge.OldOwnerID == uuid.Nil {
		return reason, err
	}
	if err := bindingidentity.ProvisionEntity(ctx, tx, "release", merge.ProviderID, merge.TargetProviderEntityID); err != nil {
		return "", err
	}
	batch := merge.releaseBatch
	n, err := batch.writeCatalogBinding(ctx, tx, "release", bindingidentity.MoveProvisionedSQL("release", "",
		`provider_id=? AND provider_release_id=? AND local_release_id=?`),
		merge.TargetProviderEntityID, merge.ProviderID, merge.OldProviderEntityID, merge.OldOwnerID)
	if err != nil {
		return "", fmt.Errorf("move MusicBrainz release binding: %w", err)
	}
	if n != 1 {
		return "", fmt.Errorf("musicbrainz release binding changed during merge: %w", errMusicBrainzMergeStale)
	}
	for _, move := range moves {
		moved, err := moveMusicBrainzReleaseTrackBinding(ctx, tx, merge.ProviderID, move, false, batch)
		if err != nil {
			return "", err
		}
		if !moved {
			return "", fmt.Errorf("musicbrainz track proof changed during merge: %w", errMusicBrainzMergeStale)
		}
	}
	return "", notifyProviderLocalBindings(ctx, tx, "release", merge.OldOwnerID)
}

// Prove the complete mapping before writing the release binding. The
// caller then moves track bindings in provider UUID order under the savepoint.
func planMusicBrainzMergedReleaseTracks(ctx context.Context, tx bun.Tx,
	graph *musicBrainzGraphCapture,
	sourceID, providerID, oldReleaseID, targetReleaseID, localReleaseID uuid.UUID, oldMBID, targetMBID string,
) ([]musicBrainzReleaseTrackBindingMove, string, error) {
	const unverified = "release_positions_unverified"

	var oldBindings int
	if err := tx.NewRaw(`SELECT count(*) FROM provider_local_track b
		JOIN provider_release_track t ON (t.provider_id,t.id)=(b.provider_id,b.provider_track_id)
		WHERE t.provider_id=? AND t.release_id=?`,
		providerID, oldReleaseID).Scan(ctx, &oldBindings); err != nil {
		return nil, "", fmt.Errorf("count bound MusicBrainz release tracks: %w", err)
	}
	if localReleaseID == uuid.Nil {
		if oldBindings != 0 {
			return nil, unverified, nil
		}
		return nil, "", nil
	}

	var local []musicBrainzReleaseMergePosition
	if err := tx.NewRaw(`SELECT p.id AS position_id,p.track_id AS local_track_id,b.provider_track_id AS old_track_id,
			p.medium,p.position,p.recording_id AS local_recording_id,COALESCE(pr.provider_key,'') AS local_recording_key,
			EXISTS (SELECT 1 FROM release_track other WHERE other.track_id=p.track_id AND other.release_id<>p.release_id) AS used_by_other_edition
		FROM release_track p
		LEFT JOIN provider_local_track b ON b.provider_id=? AND b.local_track_id=p.track_id
		LEFT JOIN provider_local_recording r ON r.provider_id=? AND r.local_recording_id=p.recording_id
		LEFT JOIN provider_recording pr ON (pr.provider_id,pr.id)=(r.provider_id,r.provider_recording_id)
		WHERE p.release_id=? ORDER BY p.medium,p.position,p.id`, providerID, providerID, localReleaseID).Scan(ctx, &local); err != nil {
		return nil, "", fmt.Errorf("read MusicBrainz release merge positions: %w", err)
	}
	if len(local) != oldBindings {
		return nil, unverified, nil
	}
	if len(local) == 0 {
		return nil, "", nil
	}

	old, err := readMusicBrainzReleaseMergeTracks(ctx, tx, graph, sourceID, providerID, oldReleaseID, oldMBID)
	if err != nil {
		return nil, "", err
	}
	target, err := readMusicBrainzReleaseMergeTracks(ctx, tx, graph, sourceID, providerID, targetReleaseID, targetMBID)
	if err != nil {
		return nil, "", err
	}
	if old == nil || target == nil {
		return nil, unverified, nil
	}

	moves := make([]musicBrainzReleaseTrackBindingMove, 0, len(local))
	touched := make(map[uuid.UUID]bool, len(local))
	for _, position := range local {
		if position.UsedByOtherEdition {
			return nil, "shared_local_track", nil
		}
		slot := [2]int{position.Medium, position.Position}
		before, oldPresent := old[slot]
		after, targetPresent := target[slot]
		if position.OldTrackID == nil || !oldPresent || !targetPresent ||
			before.TrackID != *position.OldTrackID || before.NativeKey != after.NativeKey || touched[after.TrackID] {
			return nil, unverified, nil
		}
		if before.RecordingKey != after.RecordingKey || before.RecordingKey != position.LocalRecordingKey {
			equal, err := musicBrainzMergedRecordingKeysEqual(ctx, tx, graph, providerID,
				before.RecordingKey, after.RecordingKey, position.LocalRecordingKey)
			if err != nil {
				return nil, "", err
			}
			if !equal {
				return nil, "local_recording_conflict", nil
			}
		}
		touched[after.TrackID] = true
		moves = append(moves, musicBrainzReleaseTrackBindingMove{
			ReleaseID: localReleaseID, PositionID: position.PositionID, LocalTrackID: position.LocalTrackID,
			OldTrackID: before.TrackID, TargetTrackID: after.TrackID, Medium: position.Medium,
			Position: position.Position, LocalRecordingID: position.LocalRecordingID, LocalRecordingKey: position.LocalRecordingKey,
		})
	}

	targetTrackIDs := make([]uuid.UUID, 0, len(moves))
	for _, move := range moves {
		targetTrackIDs = append(targetTrackIDs, move.TargetTrackID)
	}
	var occupied bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider_local_track WHERE provider_id=? AND provider_track_id IN (?)
	)`, providerID, bun.List(targetTrackIDs)).Scan(ctx, &occupied); err != nil {
		return nil, "", fmt.Errorf("check MusicBrainz merge destination tracks: %w", err)
	}
	if occupied {
		return nil, "distinct_local_track_owners", nil
	}
	slices.SortFunc(moves, func(a, b musicBrainzReleaseTrackBindingMove) int {
		return bytes.Compare(a.OldTrackID[:], b.OldTrackID[:])
	})
	return moves, "", nil
}

type musicBrainzReleaseMergeProvenTrack struct {
	TrackID      uuid.UUID
	NativeKey    string
	RecordingKey string
}

func readMusicBrainzReleaseMergeTracks(ctx context.Context, tx bun.Tx,
	graph *musicBrainzGraphCapture,
	sourceID, providerID, releaseID uuid.UUID, releaseMBID string,
) (map[[2]int]musicBrainzReleaseMergeProvenTrack, error) {
	var entity struct {
		Fields   json.RawMessage `bun:"fields"`
		Evidence json.RawMessage `bun:"field_evidence"`
	}
	err := tx.NewRaw(`SELECT fields,field_evidence FROM provider_source_entity
		WHERE provider_source_id=? AND provider_id=? AND entity_kind='release' AND provider_key=?
		AND complete AND content_revision IS NOT NULL AND last_successful_check_at IS NOT NULL`,
		sourceID, providerID, releaseMBID).Scan(ctx, &entity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read accepted MusicBrainz release evidence: %w", err)
	}
	var tracks []musicBrainzReleaseMergeTrack
	if err := tx.NewRaw(`SELECT s.track_id,s.release_id,s.recording_id,s.medium,s.position,s.authority,s.fetch_order,
			r.provider_key AS recording_key, registry_recording.provider_key AS registry_recording_key
		FROM provider_source_release_track s
		JOIN provider_release_track t ON (t.id,t.release_id,t.provider_id)=(s.track_id,s.release_id,s.provider_id)
		JOIN provider_recording r ON (r.provider_id,r.id)=(s.provider_id,s.recording_id)
		JOIN provider_recording registry_recording ON (registry_recording.provider_id,registry_recording.id)=(t.provider_id,t.recording_id)
		WHERE s.provider_source_id=? AND s.provider_id=? AND s.release_id=? AND s.present`,
		sourceID, providerID, releaseID).Scan(ctx, &tracks); err != nil {
		return nil, fmt.Errorf("read exact MusicBrainz release track witnesses: %w", err)
	}
	result := make(map[[2]int]musicBrainzReleaseMergeProvenTrack, len(tracks))
	seen := make(map[string]bool, len(tracks))
	for _, track := range tracks {
		if track.RecordingKey != track.RegistryRecordingKey {
			equal, err := musicBrainzMergedRecordingKeysEqual(ctx, tx, graph, providerID,
				track.RecordingKey, track.RegistryRecordingKey)
			if err != nil {
				return nil, err
			}
			if !equal {
				return nil, nil
			}
		}
		key, ok := providerPositionNativeTrackKey(entity.Fields, entity.Evidence, track.providerPositionTrackSource, releaseMBID, track.RecordingKey)
		slot := [2]int{track.Medium, track.Position}
		if !ok || seen[key] || result[slot].TrackID != uuid.Nil {
			return nil, nil
		}
		seen[key] = true
		result[slot] = musicBrainzReleaseMergeProvenTrack{track.TrackID, key, track.RecordingKey}
	}
	return result, nil
}

func musicBrainzMergedRecordingKeysEqual(ctx context.Context, tx bun.Tx,
	graph *musicBrainzGraphCapture, providerID uuid.UUID, keys ...string,
) (bool, error) {
	normalized := make([]string, 0, len(keys))
	for _, key := range keys {
		if !providerValidMBID(key) {
			return false, nil
		}
		normalized = append(normalized, strings.ToLower(key))
	}
	// Both automatic acceptance and manual confirmation check the observed
	// recording identities at finalization.
	var err error
	if graph != nil {
		err = graph.observe(ctx, tx, "recording", normalized...)
	}
	if err != nil {
		return false, err
	}
	var same bool
	err = tx.NewRaw(`SELECT count(DISTINCT COALESCE(a.target_mbid::text,k.key))=1
		FROM unnest(ARRAY[?]::text[]) k(key)
		LEFT JOIN musicbrainz_accepted_alias a ON a.provider_id=? AND a.entity_kind='recording' AND a.old_mbid=k.key::uuid`,
		bun.List(normalized), providerID).Scan(ctx, &same)
	if err != nil {
		return false, fmt.Errorf("compare canonical recording identities for MusicBrainz merge: %w", err)
	}
	return same, nil
}
