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

// The producer owns any newer generation or changed payload. Losing the
// comparison leaves its scope intact without undoing an installed file.
// A missing or unreadable payload is not proof that the admitted delta settled.
func settleMusicBrainzPublicationDeltaTx(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, input *PublicationProviderTagInput) error {
	refresh := input.Refresh
	if refresh == nil || refresh.DeltaDigest == "" {
		return nil
	}
	var data []byte
	var generation int64
	err := tx.NewRaw(`SELECT provider_delta,generation FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`,
		epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &data, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read MusicBrainz reconciliation scope: %w", err)
	}
	var delta PublicationMusicBrainzDelta
	if len(data) == 0 || json.Unmarshal(data, &delta) != nil {
		return nil
	}
	observed := string(data)
	if delta.Digest() != refresh.DeltaDigest {
		if !rebaseMusicBrainzPublicationPath(&delta, input) {
			return nil
		}
		data, err := json.Marshal(delta)
		if err != nil {
			return fmt.Errorf("encode rebased MusicBrainz reconciliation scope: %w", err)
		}
		result, err := tx.NewRaw(`UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
			WHERE output_epoch=? AND position_id=? AND scope=? AND generation=? AND provider_delta=?::jsonb`,
			string(data), epoch, position, musicbrainzMetadataReconciliationScope, generation, observed).Exec(ctx)
		if err != nil {
			return fmt.Errorf("rebase MusicBrainz reconciliation scope: %w", err)
		}
		return checkMusicBrainzScopeSettlement(result)
	}
	if refresh.ObservedGeneration > 0 && generation > refresh.ObservedGeneration {
		return nil
	}
	result, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=? AND generation=? AND provider_delta=?::jsonb`,
		epoch, position, musicbrainzMetadataReconciliationScope, generation, observed).Exec(ctx)
	if err != nil {
		return fmt.Errorf("settle MusicBrainz reconciliation scope: %w", err)
	}
	return checkMusicBrainzScopeSettlement(result)
}

func checkMusicBrainzScopeSettlement(result sql.Result) error {
	if n, err := result.RowsAffected(); err != nil || n > 1 {
		return errors.Join(ErrPublicationAdmissionConflict, err)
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

// A completed rename must be recorded even if a later review changed the
// projection. Leave that work pending for comparison with the installed file.
func settleLocalReviewTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) error {
	err := checkLocalReviewAuthority(ctx, tx, attempt.ExecutionStart.ReleaseID, attempt.PositionID, attempt.Epoch, input, true)
	if errors.Is(err, ErrPublicationAdmissionConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM publication_reconciliation_dirty_scope d
		USING publication_reconciliation_request r
		WHERE d.output_epoch=? AND d.position_id=? AND d.scope=?
		AND r.output_epoch=d.output_epoch AND r.position_id=d.position_id
		AND r.requested_generation=? AND d.generation>r.reconciled_generation
		AND d.generation<=r.requested_generation`,
		attempt.Epoch, attempt.PositionID, localReviewScope, input.ProviderTags.Refresh.ObservedGeneration)
	return err
}
