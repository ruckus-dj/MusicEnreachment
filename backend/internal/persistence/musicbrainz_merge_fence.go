package persistence

import (
	"context"
	"errors"
	"fmt"
	"slices"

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

type musicBrainzTrackEditionRevision struct {
	TrackID  uuid.UUID
	Revision int64
}

// Keep the provider edge and release-specific recording owner fences, but
// observe local track topology without locking it. The caller must advance the
// observed revisions before committing either a move or a compatibility conflict.
func lockMusicBrainzMergeCompatibilityScope(
	ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext,
) ([]musicBrainzTrackEditionRevision, error) {
	if merge.Kind == "artist" {
		return nil, nil
	}
	boundTracks, err := lockMusicBrainzMergeProviderEdges(ctx, tx, merge)
	if err != nil {
		return nil, fmt.Errorf("fence affected MusicBrainz edges: %w", err)
	}

	// Bound tracks must be observed even without a position. Release moves
	// additionally need the owner editions' tracks and the recording owners
	// read by release compatibility, all from the same topology snapshot.
	var rows []struct {
		TrackID      uuid.UUID
		Revision     int64
		RecordingIDs []uuid.UUID `bun:"recording_ids,array"`
	}
	bound := uuidArray(boundTracks)
	if err := tx.NewRaw(`WITH positions AS (
			SELECT track_id,recording_id FROM release_track
			WHERE ?='release' AND (track_id=ANY(?::uuid[]) OR release_id IN (?,?))
		), tracks AS (
			SELECT unnest(?::uuid[]) AS track_id
			UNION SELECT track_id FROM positions
		)
		SELECT t.track_id,COALESCE(r.revision,0) AS revision,
			array_agg(DISTINCT p.recording_id) FILTER (WHERE p.recording_id IS NOT NULL) AS recording_ids
		FROM tracks t LEFT JOIN track_edition_revision r USING (track_id)
		LEFT JOIN positions p USING (track_id)
		GROUP BY t.track_id,r.revision ORDER BY t.track_id`,
		merge.Kind, bound, merge.OldOwnerID, merge.TargetOwnerID, bound).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("observe MusicBrainz track edition revisions: %w", err)
	}
	observed := make([]musicBrainzTrackEditionRevision, 0, len(rows))
	var recordings []uuid.UUID
	for _, row := range rows {
		if row.Revision < 1 {
			return nil, fmt.Errorf("missing edition revision for MusicBrainz track %s: %w",
				row.TrackID, errMusicBrainzMergeStale)
		}
		observed = append(observed, musicBrainzTrackEditionRevision{TrackID: row.TrackID, Revision: row.Revision})
		recordings = append(recordings, row.RecordingIDs...)
	}
	if len(recordings) != 0 {
		ids := uuidArray(recordings)
		if _, err := tx.ExecContext(ctx, `SELECT id FROM local_recording
			WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE NOWAIT`, ids); err != nil {
			return nil, fmt.Errorf("fence MusicBrainz release position recordings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT local_recording_id FROM provider_local_recording
			WHERE provider_id=? AND local_recording_id=ANY(?::uuid[]) ORDER BY local_recording_id FOR SHARE NOWAIT`,
			merge.ProviderID, ids); err != nil {
			return nil, fmt.Errorf("fence MusicBrainz release position recording bindings: %w", err)
		}
	}
	return observed, nil
}

func advanceMusicBrainzTrackEditionRevisions(ctx context.Context, tx bun.Tx, observed []musicBrainzTrackEditionRevision) error {
	if len(observed) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(observed))
	revisions := make([]int64, len(observed))
	for i, track := range observed {
		ids[i], revisions[i] = track.TrackID, track.Revision
	}
	result, err := tx.ExecContext(ctx, `UPDATE track_edition_revision AS r
		SET revision=r.revision+1, last_writer=pg_current_xact_id()
		FROM unnest(ARRAY[?]::uuid[], ARRAY[?]::bigint[]) AS observed(track_id,revision)
		WHERE r.track_id=observed.track_id AND r.revision=observed.revision`, bun.List(ids), bun.List(revisions))
	if err != nil {
		return fmt.Errorf("advance MusicBrainz track edition revisions: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count advanced MusicBrainz track edition revisions: %w", err)
	}
	if n != int64(len(observed)) {
		return fmt.Errorf("matched %d of %d MusicBrainz track edition revisions: %w",
			n, len(observed), errMusicBrainzMergeStale)
	}
	return nil
}

// Lock provider edges outward before discovering their children in a new
// READ COMMITTED statement. FOR UPDATE on a parent excludes absent FK
// children. Use NOWAIT because other writers can hold rows in reverse order.
func lockMusicBrainzMergeProviderEdges(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, error) {
	registry := "provider_release"
	if merge.Kind == "recording" {
		registry = "provider_recording"
	}
	var ids []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM `+registry+` r WHERE provider_id=? AND (id IN (?,?) OR EXISTS (
		SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=r.provider_id AND a.entity_kind=?
		AND a.old_mbid::text=r.provider_key AND a.target_mbid IN (?::uuid,?::uuid)))
		ORDER BY id FOR UPDATE NOWAIT`, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
		merge.Kind, merge.OldMBID, merge.TargetMBID).Scan(ctx, &ids); err != nil {
		return nil, err
	}
	if merge.Kind == "recording" {
		// The provider parent fence excludes new bindings without locking the
		// local parents needed by deferred release-track integrity checks.
		if !slices.Contains(ids, merge.TargetProviderEntityID) ||
			(merge.OldProviderEntityID != uuid.Nil && !slices.Contains(ids, merge.OldProviderEntityID)) {
			return nil, fmt.Errorf("provider recording changed before fencing: %w", errMusicBrainzMergeStale)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM local_release WHERE id IN (?,?) ORDER BY id FOR UPDATE NOWAIT`,
			merge.OldOwnerID, merge.TargetOwnerID); err != nil {
			return nil, err
		}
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
