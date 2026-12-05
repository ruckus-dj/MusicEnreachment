package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// settleMusicBrainzPublicationDeltaTx requires the reconciliation request lock.
// A missing or unreadable payload is not proof that the admitted delta settled.
func settleMusicBrainzPublicationDeltaTx(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, digest string) error {
	if digest == "" {
		return nil
	}
	var data []byte
	err := tx.NewRaw(`SELECT provider_delta FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=? FOR UPDATE`,
		epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock MusicBrainz reconciliation scope: %w", err)
	}
	var delta PublicationMusicBrainzDelta
	if len(data) == 0 || json.Unmarshal(data, &delta) != nil || delta.Digest() != digest {
		return nil
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`,
		epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx); err != nil {
		return fmt.Errorf("settle MusicBrainz reconciliation scope: %w", err)
	}
	return nil
}
