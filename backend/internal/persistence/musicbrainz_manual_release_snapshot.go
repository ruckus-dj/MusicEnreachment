package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// All observations belong to the same repeatable-read confirmation snapshot.
// Graph revisions are advanced after the binding, receipt and demand writes.
type manualRematchProof struct {
	graph    musicBrainzGraphCapture
	evidence musicBrainzGraphCapture
	layout   musicBrainzMergeCompatibilityScope
}

func (proof *manualRematchProof) observe(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) error {
	proof.graph.providerID = merge.ProviderID
	proof.evidence.sourceID = merge.ProviderSourceID
	for _, capture := range []*musicBrainzGraphCapture{&proof.graph, &proof.evidence} {
		if err := capture.observe(ctx, tx, merge.Kind, merge.OldMBID, merge.TargetMBID); err != nil {
			return err
		}
	}
	var err error
	proof.layout, err = observeMusicBrainzMergeCompatibilityScope(ctx, tx, merge)
	return err
}

func (proof *manualRematchProof) confirm(ctx context.Context, tx bun.Tx, tracks []musicBrainzManualReleaseTrackPlan) error {
	if err := claimManualTrackRevisions(ctx, tx, tracks); err != nil {
		return err
	}
	if err := proof.layout.advance(ctx, tx); err != nil {
		return err
	}
	if err := proof.graph.advance(ctx, tx); err != nil {
		return err
	}
	return proof.evidence.advance(ctx, tx)
}

func claimManualTrackRevisions(ctx context.Context, tx bun.Tx, tracks []musicBrainzManualReleaseTrackPlan) error {
	if len(tracks) > 0 {
		ids := make([]uuid.UUID, len(tracks))
		versions := make([]int64, len(tracks))
		for i, track := range tracks {
			ids[i], versions[i] = track.LocalTrackID, track.InputRevision
		}
		result, err := tx.ExecContext(ctx, `UPDATE manual_track_revision r SET revision=r.revision+1
			FROM unnest(ARRAY[?]::uuid[],ARRAY[?]::bigint[]) AS observed(id,revision)
			WHERE r.track_id=observed.id AND r.revision=observed.revision`, bun.List(ids), bun.List(versions))
		if err != nil {
			return err
		}
		advanced, err := result.RowsAffected()
		if err != nil {
			return err
		}
		// Revision zero is an observed absence, never permission to overwrite
		// a revision created by a concurrent source or metadata writer.
		var missing []uuid.UUID
		for i, revision := range versions {
			if revision == 0 {
				missing = append(missing, ids[i])
			}
		}
		if advanced != int64(len(tracks)-len(missing)) {
			return ErrLibraryReleaseRematchConflict
		}
		if len(missing) > 0 {
			result, err = tx.ExecContext(ctx, `INSERT INTO manual_track_revision(track_id)
				SELECT id FROM local_track WHERE id IN (?) ORDER BY id ON CONFLICT DO NOTHING`, bun.List(missing))
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != int64(len(missing)) {
				return errors.Join(err, ErrLibraryReleaseRematchConflict)
			}
		}
	}
	return nil
}

func validMusicBrainzManualRematch(localID, oldMBID, targetMBID uuid.UUID, freshAfter time.Time) bool {
	return localID != uuid.Nil && oldMBID != uuid.Nil && targetMBID != uuid.Nil &&
		oldMBID != targetMBID && !freshAfter.IsZero()
}

const musicBrainzManualRematchSourceSQL = `SELECT s.id FROM provider_source s JOIN provider p ON p.id=s.provider_id
	JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
	WHERE s.id=? AND s.provider_id=? AND p.code='musicbrainz' AND s.endpoint=? AND s.configuration_identity=?`

const musicBrainzManualRematchOutputEpochSQL = `SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`

// Preview and confirmation read the same source and epoch identities.
// Confirmation holds the output admission gate to keep the epoch stable.
func readMusicBrainzManualRematchScope(ctx context.Context, tx bun.Tx, source AutomaticFallbackProviderSource, localID uuid.UUID) (musicBrainzManualReleaseState, error) {
	state := musicBrainzManualReleaseState{Configuration: source.ConfigurationIdentity, LocalID: localID}
	err := tx.NewRaw(musicBrainzManualRematchSourceSQL, source.ID, source.ProviderID, source.Endpoint, source.ConfigurationIdentity).
		Scan(ctx, &state.SourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return state, ErrLibraryReleaseRematchConflict
	}
	if err != nil {
		return state, fmt.Errorf("read source for manual musicbrainz rematch: %w", err)
	}
	if err := tx.NewRaw(musicBrainzManualRematchOutputEpochSQL).Scan(ctx, &state.OutputEpoch); err != nil {
		return state, fmt.Errorf("read publication namespace for manual musicbrainz rematch: %w", err)
	}
	return state, nil
}

// Keep the evidence and track predicates of readMusicBrainzReleaseMergeTracks,
// but compare witness aliases without its write-side graph and row locks.
func readMusicBrainzManualSnapshotTracks(ctx context.Context, tx bun.Tx,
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
			equal, err := musicBrainzSnapshotRecordingKeysEqual(ctx, tx, providerID, track.RecordingKey, track.RegistryRecordingKey)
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

func musicBrainzSnapshotRecordingKeysEqual(ctx context.Context, tx bun.Tx, providerID uuid.UUID, keys ...string) (bool, error) {
	for _, key := range keys {
		if !providerValidMBID(key) {
			return false, nil
		}
	}
	var same bool
	err := tx.NewRaw(`SELECT count(DISTINCT COALESCE(a.target_mbid::text,k.key))=1
		FROM unnest(ARRAY[?]::text[]) k(key)
		LEFT JOIN musicbrainz_accepted_alias a ON a.provider_id=? AND a.entity_kind='recording' AND a.old_mbid=k.key::uuid`,
		bun.List(keys), providerID).Scan(ctx, &same)
	if err != nil {
		return false, fmt.Errorf("compare canonical recording identities for MusicBrainz merge: %w", err)
	}
	return same, nil
}
