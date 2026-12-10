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
func settleMusicBrainzPublicationDeltaTx(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, input *PublicationProviderTagInput) error {
	refresh := input.Refresh
	if refresh == nil || refresh.DeltaDigest == "" {
		return nil
	}
	var data []byte
	var generation int64
	err := tx.NewRaw(`SELECT provider_delta,generation FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=? FOR UPDATE`,
		epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &data, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock MusicBrainz reconciliation scope: %w", err)
	}
	var delta PublicationMusicBrainzDelta
	if len(data) == 0 || json.Unmarshal(data, &delta) != nil {
		return nil
	}
	if delta.Digest() != refresh.DeltaDigest {
		if !rebaseMusicBrainzPublicationPath(&delta, input) {
			return nil
		}
		data, err := json.Marshal(delta)
		if err != nil {
			return fmt.Errorf("encode rebased MusicBrainz reconciliation scope: %w", err)
		}
		if _, err := tx.NewRaw(`UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
			WHERE output_epoch=? AND position_id=? AND scope=?`,
			string(data), epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx); err != nil {
			return fmt.Errorf("rebase MusicBrainz reconciliation scope: %w", err)
		}
		return nil
	}
	if refresh.ObservedGeneration > 0 && generation > refresh.ObservedGeneration {
		return nil
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`,
		epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx); err != nil {
		return fmt.Errorf("settle MusicBrainz reconciliation scope: %w", err)
	}
	return nil
}

// Only a committed move can advance the baseline of a newer path delta.
// Keep the newer desired tokens and generation intact. If an attempt failed
// or kept its path, the previous baseline still has to match CURRENT.
func rebaseMusicBrainzPublicationPath(delta *PublicationMusicBrainzDelta, input *PublicationProviderTagInput) bool {
	refresh := input.Refresh
	if refresh.TargetRelativePath == input.Current.RelativePath || refresh.PathTemplate != delta.PathTemplate ||
		!sameMusicBrainzDeltaAuthority(*delta, input.ProviderSourceID, input.Endpoint, input.ConfigurationIdentity, refresh.ReleaseKey, refresh.TrackKey) {
		return false
	}
	var rebased bool
	for key, installed := range refresh.AfterPathTokens {
		if before, exists := delta.BeforePathTokens[key]; exists && before != installed {
			delta.BeforePathTokens[key] = installed
			rebased = true
		}
	}
	return rebased
}
