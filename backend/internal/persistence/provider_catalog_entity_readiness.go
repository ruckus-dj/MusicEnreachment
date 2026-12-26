package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Match the stored Go marker without casting untrusted text to bigint.
const directRecordingMarkerSQL = `(
	jsonb_typeof(field_evidence->'__direct_recording_lookup') = 'object'
	AND jsonb_typeof(field_evidence->'__direct_recording_lookup'->'authority') = 'number'
	AND field_evidence->'__direct_recording_lookup'->>'authority' = '3'
	AND jsonb_typeof(field_evidence->'__direct_recording_lookup'->'fetch_order') = 'number'
	AND field_evidence->'__direct_recording_lookup'->>'fetch_order' ~ '^[1-9][0-9]*$'
	AND field_evidence->'__direct_recording_lookup'->'fetch_order' <= '9223372036854775807'::jsonb
)`

// Only the tracklist and media accepted together by one direct lookup can
// satisfy release enrichment. Matching separately verifies every position.
const directReleaseTracksSQL = `complete
	AND jsonb_typeof(fields->'media')='array'
	AND jsonb_typeof(fields->'normalized_tracks')='array'
	AND jsonb_typeof(field_evidence->'__tracks')='object'
	AND jsonb_typeof(field_evidence#>'{__tracks,authority}')='number'
	AND field_evidence#>>'{__tracks,authority}'='3'
	AND jsonb_typeof(field_evidence#>'{__tracks,fetch_order}')='number'
	AND field_evidence#>>'{__tracks,fetch_order}' ~ '^[1-9][0-9]{0,18}$'
	AND field_evidence#>'{__tracks,fetch_order}' <= '9223372036854775807'::jsonb
	AND field_evidence->'media'=field_evidence->'__tracks'
	AND field_evidence->'normalized_tracks'=field_evidence->'__tracks'`

// catalogEntityReady reads only the directly accepted, versioned projection.
func catalogEntityReady(ctx context.Context, db bun.IDB, sourceID uuid.UUID, kind, mbid string) (bool, error) {
	var ready bool
	err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind=? AND provider_key=? AND content_revision>0
		AND ((entity_kind='release' AND `+directReleaseTracksSQL+`)
		  OR (entity_kind='recording' AND `+directRecordingMarkerSQL+`))
	)`, sourceID, kind, mbid).Scan(ctx, &ready)
	return ready, err
}

// MusicBrainzCatalogEntityReady reads readiness under the saved configuration fence.
func (repository *ProviderCacheRepository) MusicBrainzCatalogEntityReady(ctx context.Context, sourceID uuid.UUID, identity, kind, mbid string) (bool, error) {
	var ready bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		var current bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_source s JOIN app_setting a
			ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
			WHERE s.id=? AND s.configuration_identity=?)`, sourceID, identity).Scan(ctx, &current); err != nil {
			return err
		}
		if !current {
			return fmt.Errorf("MusicBrainz source or configuration changed")
		}
		var err error
		ready, err = catalogEntityReady(ctx, tx, sourceID, kind, mbid)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("read MusicBrainz catalog entity readiness: %w", err)
	}
	return ready, nil
}
