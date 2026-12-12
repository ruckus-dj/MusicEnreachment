package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

func musicBrainzMergeLockError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01") {
		return fmt.Errorf("%w: %w", errMusicBrainzMergeStale, err)
	}
	return err
}

// Provider-only artist credits cannot be enumerated from a frozen tag digest.
// Artist bindings are provider-wide. Take the same provider lock at tag
// admission, before validating that digest, regardless of its source.
// Neither side waits: a bridged admission can already hold position locks.
func tryMusicBrainzArtistTagFence(ctx context.Context, tx bun.Tx, providerID uuid.UUID, shared bool) (bool, error) {
	function := "pg_try_advisory_xact_lock"
	if shared {
		function = "pg_try_advisory_xact_lock_shared"
	}
	var locked bool
	err := tx.NewRaw(`SELECT `+function+`(hashtextextended('musicbrainz-artist-tags-provider:' || ?,0))`, providerID.String()).Scan(ctx, &locked)
	return locked, err
}

// Lock each edge from the protected graph outward before discovering its
// children in a new READ COMMITTED statement. FOR UPDATE on a parent excludes
// absent FK children; the locks on existing children also prevent removal and
// retargeting. Use NOWAIT because matching, publication and provider refresh
// can already hold some of the rows in the opposite order.
func lockMusicBrainzMergePublicationScope(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) error {
	// Flattening an inbound alias must not wait on a release proof or a
	// provider refresh already holding the edge. The terminal graph keys
	// prevent other merges from adding an inbound alias while we discover it.
	var predecessors []string
	if err := tx.NewRaw(`SELECT old_mbid::text FROM musicbrainz_accepted_alias
		WHERE provider_id=? AND entity_kind=? AND target_mbid IN (?::uuid,?::uuid)
		ORDER BY old_mbid FOR UPDATE NOWAIT`, merge.ProviderID, merge.Kind, merge.OldMBID, merge.TargetMBID).Scan(ctx, &predecessors); err != nil {
		return fmt.Errorf("fence inbound MusicBrainz aliases: %w", err)
	}
	// Flattening writes every predecessor's graph edge, even if it has no
	// registry row yet. Do not wait on these secondary keys.
	keys := make([]string, 0, len(predecessors))
	for _, predecessor := range predecessors {
		keys = append(keys, musicBrainzGraphKey(merge.Kind, predecessor))
	}
	if err := lockMusicBrainzGraphKeysMode(ctx, tx, merge.ProviderID, false, true, keys); err != nil {
		return err
	}
	var boundTracks []uuid.UUID
	var err error
	if merge.Kind == "artist" {
		boundTracks, err = lockMusicBrainzMergeArtistEdges(ctx, tx, merge)
	} else {
		boundTracks, err = lockMusicBrainzMergeProviderEdges(ctx, tx, merge)
	}
	if err != nil {
		return fmt.Errorf("fence affected MusicBrainz edges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_track WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE NOWAIT`,
		uuidArray(boundTracks)); err != nil {
		return fmt.Errorf("fence new affected MusicBrainz positions: %w", err)
	}

	// Generic publication admission locks its position; a matching bridge
	// also locks its predecessor position before creating the receipt.
	var positions []struct {
		ID          uuid.UUID
		TrackID     uuid.UUID
		RecordingID *uuid.UUID
	}
	if err := tx.NewRaw(`SELECT p.id,p.track_id,p.recording_id FROM release_track p WHERE `+musicBrainzMergeAffectedPositions+
		` ORDER BY p.id FOR UPDATE NOWAIT`, musicBrainzMergeAffectedPositionArgs(merge)...).Scan(ctx, &positions); err != nil {
		return fmt.Errorf("fence affected MusicBrainz positions: %w", err)
	}
	var positionIDs, tracks, recordings []uuid.UUID
	for _, position := range positions {
		positionIDs = append(positionIDs, position.ID)
		tracks = append(tracks, position.TrackID)
		if position.RecordingID != nil {
			recordings = append(recordings, *position.RecordingID)
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_track WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE NOWAIT`,
		uuidArray(tracks)); err != nil {
		return fmt.Errorf("fence new MusicBrainz track sources: %w", err)
	}
	if merge.Kind == "release" {
		// Moving a release binding also proves that the track is not shared
		// with another edition and reads its local recording binding.
		for _, sql := range []struct {
			query string
			args  []any
		}{
			{`SELECT id FROM release_track WHERE track_id=ANY(?::uuid[]) ORDER BY id FOR SHARE NOWAIT`, []any{uuidArray(tracks)}},
			{`SELECT id FROM local_recording WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE NOWAIT`, []any{uuidArray(recordings)}},
			{`SELECT local_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=ANY(?::uuid[])
				ORDER BY local_recording_id FOR SHARE NOWAIT`, []any{merge.ProviderID, uuidArray(recordings)}},
		} {
			if _, err := tx.ExecContext(ctx, sql.query, sql.args...); err != nil {
				return fmt.Errorf("fence release position compatibility: %w", err)
			}
		}
	}
	if len(tracks) > 0 {
		var variants []uuid.UUID
		if err := tx.NewRaw(`SELECT media_variant_id FROM track_source WHERE track_id=ANY(?::uuid[])
			ORDER BY id FOR SHARE NOWAIT`, uuidArray(tracks)).Scan(ctx, &variants); err != nil {
			return fmt.Errorf("fence affected MusicBrainz track associations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT id FROM media_variant WHERE id=ANY(?::uuid[])
			ORDER BY source_sha256 NULLS LAST,id FOR UPDATE NOWAIT`, uuidArray(variants)); err != nil {
			return fmt.Errorf("fence new Local recheck holds on affected variants: %w", err)
		}
	}

	// Refuse any scope expansion before the retained-authority and binding
	// checks. In particular, never accept on a position we didn't lock.
	var expanded bool
	args := append(musicBrainzMergeAffectedPositionArgs(merge), uuidArray(positionIDs))
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM release_track p WHERE `+musicBrainzMergeAffectedPositions+
		` AND NOT (p.id=ANY(?::uuid[])))`, args...).Scan(ctx, &expanded); err != nil {
		return fmt.Errorf("recheck MusicBrainz publication scope: %w", err)
	}
	if expanded {
		return fmt.Errorf("MusicBrainz publication scope expanded: %w", errMusicBrainzMergeStale)
	}
	return nil
}

func lockMusicBrainzMergeProviderEdges(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, error) {
	registry := "provider_release"
	local := "local_release"
	if merge.Kind == "recording" {
		registry = "provider_recording"
		local = "local_recording"
	}
	var ids []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM `+registry+` r WHERE provider_id=? AND (id IN (?,?) OR EXISTS (
		SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=r.provider_id AND a.entity_kind=?
		AND a.old_mbid::text=r.provider_key AND a.target_mbid IN (?::uuid,?::uuid)))
		ORDER BY id FOR UPDATE NOWAIT`, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
		merge.Kind, merge.OldMBID, merge.TargetMBID).Scan(ctx, &ids); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM `+local+` WHERE id IN (?,?) ORDER BY id FOR UPDATE NOWAIT`,
		merge.OldOwnerID, merge.TargetOwnerID); err != nil {
		return nil, err
	}

	var sourceTracks, providerTracks []uuid.UUID
	trackQuery := `SELECT id FROM provider_release_track WHERE provider_id=? AND release_id=ANY(?::uuid[])`
	trackArgs := []any{merge.ProviderID, uuidArray(ids)}
	if merge.Kind == "recording" {
		// Track bindings are provider-wide. Any source can project a
		// predecessor recording onto a track with a different registry ID.
		if err := tx.NewRaw(`SELECT track_id FROM provider_source_release_track
			WHERE provider_id=? AND recording_id=ANY(?::uuid[])
			ORDER BY provider_source_id,track_id FOR UPDATE NOWAIT`, merge.ProviderID, uuidArray(ids)).Scan(ctx, &sourceTracks); err != nil {
			return nil, err
		}
		trackQuery = `SELECT id FROM provider_release_track WHERE provider_id=? AND (recording_id=ANY(?::uuid[]) OR id=ANY(?::uuid[]))`
		trackArgs = append(trackArgs, uuidArray(sourceTracks))
	}
	if err := tx.NewRaw(trackQuery+` ORDER BY id FOR UPDATE NOWAIT`, trackArgs...).Scan(ctx, &providerTracks); err != nil {
		return nil, err
	}
	if merge.Kind == "release" {
		if _, err := tx.ExecContext(ctx, `SELECT track_id FROM provider_source_release_track
			WHERE provider_source_id=? AND provider_id=? AND release_id IN (?,?)
			ORDER BY track_id FOR UPDATE NOWAIT`, merge.ProviderSourceID, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID); err != nil {
			return nil, err
		}
	}
	var boundTracks []uuid.UUID
	err := tx.NewRaw(`SELECT local_track_id FROM provider_local_track WHERE provider_id=? AND provider_track_id=ANY(?::uuid[])
		ORDER BY provider_track_id FOR UPDATE NOWAIT`, merge.ProviderID, uuidArray(providerTracks)).Scan(ctx, &boundTracks)
	return boundTracks, err
}

func lockMusicBrainzMergeArtistEdges(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, error) {
	locked, err := tryMusicBrainzArtistTagFence(ctx, tx, merge.ProviderID, false)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("provider tag admission in progress: %w", errMusicBrainzMergeStale)
	}
	owners := []any{merge.OldOwnerID, merge.TargetOwnerID}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_artist WHERE id IN (?,?) ORDER BY id FOR UPDATE NOWAIT`, owners...); err != nil {
		return nil, err
	}
	var tracks []uuid.UUID
	if err := tx.NewRaw(`SELECT track_id FROM track_artist WHERE artist_id IN (?,?) ORDER BY track_id,position FOR UPDATE NOWAIT`,
		owners...).Scan(ctx, &tracks); err != nil {
		return nil, err
	}
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`SELECT release_id FROM release_artist WHERE artist_id IN (?,?) ORDER BY release_id,position FOR UPDATE NOWAIT`, owners},
		{`SELECT recording_id FROM recording_artist WHERE artist_id IN (?,?) ORDER BY recording_id,position FOR UPDATE NOWAIT`, owners},
		{`SELECT r.id FROM local_release r WHERE r.primary_artist_id IN (?,?) OR EXISTS (
			SELECT 1 FROM release_artist a WHERE a.release_id=r.id AND a.artist_id IN (?,?)) ORDER BY r.id FOR UPDATE NOWAIT`,
			[]any{merge.OldOwnerID, merge.TargetOwnerID, merge.OldOwnerID, merge.TargetOwnerID}},
		{`SELECT r.id FROM local_recording r WHERE EXISTS (
			SELECT 1 FROM recording_artist a WHERE a.recording_id=r.id AND a.artist_id IN (?,?)) ORDER BY r.id FOR UPDATE NOWAIT`, owners},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			return nil, err
		}
	}
	return tracks, nil
}
