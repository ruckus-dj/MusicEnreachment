package local

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

func (*RecordingRepository) ReplaceReleaseCredits(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, credits []catalogdb.ReleaseCreditWrite) error {
	if _, err := tx.ExecContext(ctx, `UPDATE provider_release_artist_credit SET present=false WHERE provider_id=? AND release_id=?`, catalogdb.LocalProviderID, releaseID); err != nil {
		return fmt.Errorf("retire local release credits: %w", err)
	}
	if len(credits) == 0 {
		return nil
	}
	data, err := json.Marshal(credits)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_release_artist_credit
		(provider_id,release_id,position,artist_id,credit_name,name_join_phrase,present,authority,fetch_order)
		SELECT ?,?,n-1,(c->>'artist_id')::uuid,c->>'credit_name',c->>'join_phrase',true,0,0
		FROM jsonb_array_elements(?::jsonb) WITH ORDINALITY AS input(c,n)
		ON CONFLICT (provider_id,release_id,position) DO UPDATE SET
		artist_id=EXCLUDED.artist_id,credit_name=EXCLUDED.credit_name,name_join_phrase=EXCLUDED.name_join_phrase,present=true`,
		catalogdb.LocalProviderID, releaseID, string(data))
	if err != nil {
		return fmt.Errorf("save local release credit: %w", err)
	}
	return nil
}

func (*RecordingRepository) ReplaceReleaseTracks(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, tracks []catalogdb.ReleaseTrackWrite, write catalogdb.TrackWriter) error {
	// Free all live positions before assigning the new order, including swaps.
	if _, err := write(ctx, tx, `UPDATE provider_release_track SET present=false,medium=NULL,position=NULL
		WHERE provider_id=? AND release_id=? AND present`, catalogdb.LocalProviderID, releaseID); err != nil {
		return fmt.Errorf("retire local release tracks: %w", err)
	}
	if len(tracks) == 0 {
		return nil
	}
	data, err := json.Marshal(tracks)
	if err != nil {
		return err
	}
	changed, err := write(ctx, tx, `INSERT INTO provider_release_track
		(id,provider_id,release_id,recording_id,medium,position,displayed_number,present,authority,fetch_order,metadata)
		SELECT (t->>'id')::uuid,?,?,(t->>'recording_id')::uuid,0,n-1,n::text,true,0,0,
		jsonb_build_object('title_override',t->'title_override','duration_override_ms',t->'duration_override_ms')
		FROM jsonb_array_elements(?::jsonb) WITH ORDINALITY AS input(t,n)
		ON CONFLICT (id) DO UPDATE SET recording_id=EXCLUDED.recording_id,medium=0,position=EXCLUDED.position,
		displayed_number=EXCLUDED.displayed_number,present=true,metadata=EXCLUDED.metadata
		WHERE provider_release_track.provider_id=EXCLUDED.provider_id AND provider_release_track.release_id=EXCLUDED.release_id`,
		catalogdb.LocalProviderID, releaseID, string(data))
	if err != nil {
		return fmt.Errorf("save local release track: %w", err)
	}
	if len(changed) != len(tracks) {
		return fmt.Errorf("local release track does not belong to this release")
	}
	return nil
}
