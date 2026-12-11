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
	musicBrainzEnrichmentDiscography musicBrainzEnrichmentPredecessor = "discography"
	musicBrainzEnrichmentRelease     musicBrainzEnrichmentPredecessor = "release"
)

// recordMusicBrainzEnrichmentIntentTx records a new accepted predecessor revision.
// PostgreSQL delivers the wake only if the surrounding transaction commits.
func recordMusicBrainzEnrichmentIntentTx(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, configID string, kind musicBrainzEnrichmentPredecessor, mbid uuid.UUID, revision int64) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid, content_revision)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid)
		DO UPDATE SET content_revision=EXCLUDED.content_revision, next_offset=0, settled_at=NULL,
			outstanding_deliveries='{}'::jsonb
		WHERE provider_musicbrainz_enrichment.content_revision < EXCLUDED.content_revision`,
		sourceID, configID, kind, mbid, revision)
	if err != nil {
		return fmt.Errorf("record MusicBrainz enrichment intent: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("record MusicBrainz enrichment intent: read affected rows: %w", err)
	}
	if count > 0 {
		if _, err := tx.ExecContext(ctx, `SELECT pg_notify(?, '')`, MusicBrainzEnrichmentWakeChannel); err != nil {
			return fmt.Errorf("record MusicBrainz enrichment intent: notify: %w", err)
		}
	}
	return nil
}
