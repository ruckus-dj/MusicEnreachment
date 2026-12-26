package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const MusicBrainzEnrichmentWakeChannel = "melotrove_musicbrainz_enrichment"

type musicBrainzEnrichmentPredecessor string

const (
	musicBrainzEnrichmentDiscography  musicBrainzEnrichmentPredecessor = "discography"
	musicBrainzEnrichmentReleaseGroup musicBrainzEnrichmentPredecessor = "release_group"
	musicBrainzEnrichmentRelease      musicBrainzEnrichmentPredecessor = "release"
)

// recordMusicBrainzEnrichmentIntentTx records accepted predecessor work. A
// fresh request may renew enrichment without changing the content revision;
// preserve outstanding deliveries so live and missing jobs can still be reused.
func recordMusicBrainzEnrichmentIntentTx(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, configID string, kind musicBrainzEnrichmentPredecessor, mbid uuid.UUID, revision int64, renew bool) error {
	_, err := upsertMusicBrainzEnrichmentIntentTx(ctx, tx, sourceID, configID, kind, mbid, revision, renew)
	return err
}

// upsertMusicBrainzEnrichmentIntentTx reports whether the intent accepted the
// revision. With renew set, only a newer existing revision rejects the write.
func upsertMusicBrainzEnrichmentIntentTx(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, configID string, kind musicBrainzEnrichmentPredecessor, mbid uuid.UUID, revision int64, renew bool) (bool, error) {
	result, err := tx.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid, content_revision)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid)
		DO UPDATE SET content_revision=EXCLUDED.content_revision, next_offset=0, settled_at=NULL,
			outstanding_deliveries=CASE WHEN provider_musicbrainz_enrichment.content_revision = EXCLUDED.content_revision
				THEN provider_musicbrainz_enrichment.outstanding_deliveries ELSE '{}'::jsonb END
		WHERE provider_musicbrainz_enrichment.content_revision < EXCLUDED.content_revision
			OR (? AND provider_musicbrainz_enrichment.content_revision = EXCLUDED.content_revision)`,
		sourceID, configID, kind, mbid, revision, renew)
	if err != nil {
		return false, fmt.Errorf("record MusicBrainz enrichment intent: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record MusicBrainz enrichment intent: read affected rows: %w", err)
	}
	if count == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify(?, '')`, MusicBrainzEnrichmentWakeChannel); err != nil {
		return false, fmt.Errorf("record MusicBrainz enrichment intent: notify: %w", err)
	}
	return true, nil
}
