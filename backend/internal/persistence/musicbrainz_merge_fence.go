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
	if isMusicBrainzEligibilityViolation(err) || isMusicBrainzBindingKeyConflict(err) || isMatchingWriteContention(err) ||
		errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return fmt.Errorf("%w: %w", errMusicBrainzMergeStale, err)
	}
	return err
}

// Lock each edge from the protected graph outward before discovering its
// children in a new READ COMMITTED statement. FOR UPDATE on a parent excludes
// absent FK children; the locks on existing children also prevent removal and
// retargeting. Use NOWAIT because matching, publication and provider refresh
// can already hold some of the rows in the opposite order.
func lockMusicBrainzMergeCompatibilityScope(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) error {
	if merge.Kind == "artist" {
		return nil
	}
	boundTracks, err := lockMusicBrainzMergeProviderEdges(ctx, tx, merge)
	if err != nil {
		return fmt.Errorf("fence affected MusicBrainz edges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_track WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE NOWAIT`,
		uuidArray(boundTracks)); err != nil {
		return fmt.Errorf("fence MusicBrainz mapped tracks: %w", err)
	}

	// Recording compatibility uses positions reached by a track binding,
	// while a release move also checks every position in the local edition.
	var positions []struct {
		TrackID     uuid.UUID
		RecordingID *uuid.UUID
	}
	if err := tx.NewRaw(`SELECT p.track_id,p.recording_id FROM release_track p
		WHERE p.track_id=ANY(?::uuid[]) OR (?='release' AND p.release_id IN (?,?))
		ORDER BY p.id FOR UPDATE NOWAIT`, uuidArray(boundTracks), merge.Kind, merge.OldOwnerID, merge.TargetOwnerID).Scan(ctx, &positions); err != nil {
		return fmt.Errorf("fence affected MusicBrainz positions: %w", err)
	}
	if merge.Kind == "release" {
		var tracks, recordings []uuid.UUID
		for _, position := range positions {
			tracks = append(tracks, position.TrackID)
			if position.RecordingID != nil {
				recordings = append(recordings, *position.RecordingID)
			}
		}
		// Moving a release binding also proves that the track is not shared
		// with another edition (including one added concurrently) and reads
		// its local recording binding.
		for _, sql := range []struct {
			query string
			args  []any
		}{
			{`SELECT id FROM local_track WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE NOWAIT`, []any{uuidArray(tracks)}},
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
