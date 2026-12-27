package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type catalogPosition struct {
	PositionID uuid.UUID `json:"position_id"`
	TrackID    uuid.UUID `json:"provider_track_id"`
}

type catalogApplyReceipt struct {
	Positions         map[domain.MediaVariantID]catalogPosition `json:"positions"`
	ProviderReleaseID uuid.UUID                                 `json:"provider_release_id"`
	OperationID       uuid.UUID                                 `json:"operation_id"`
	Generation        int64                                     `json:"generation"`
	Code              string                                    `json:"code"`
	Digest            string                                    `json:"digest"`
	LocalReleaseID    uuid.UUID                                 `json:"local_release_id"`
	RecheckID         uuid.UUID                                 `json:"recheck_id"`
}

// The caller holds the generation lock and commits the winner and receipt together.
// MusicBrainz and Local share one receipt, independent of delivery acknowledgement.
func markCatalogApplied(ctx context.Context, tx bun.Tx, groupID uuid.UUID, receipt catalogApplyReceipt) error {
	if receipt.Generation < 1 || receipt.Digest == "" {
		return ErrIncomingMatchConflict
	}
	payload, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("encode catalog apply receipt: %w", err)
	}
	result, err := tx.NewRaw(`UPDATE incoming_matching_generation
		SET catalog_apply_receipt=?::jsonb
		WHERE group_id=? AND requested_generation=?
		AND (catalog_apply_receipt IS NULL OR (catalog_apply_receipt->>'generation')::bigint < requested_generation)`,
		string(payload), groupID, receipt.Generation).Exec(ctx)
	if err != nil {
		return fmt.Errorf("mark catalog applied: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count catalog apply receipts: %w", err)
	}
	if n != 1 {
		return ErrIncomingMatchConflict
	}
	return nil
}

func readCatalogApplyReceipt(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation int64) (catalogApplyReceipt, error) {
	var raw string
	err := tx.NewRaw(`SELECT catalog_apply_receipt::text FROM incoming_matching_generation
		WHERE group_id=? AND requested_generation=? AND (catalog_apply_receipt->>'generation')::bigint=requested_generation`, groupID, generation).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return catalogApplyReceipt{}, nil
	}
	if err != nil {
		return catalogApplyReceipt{}, fmt.Errorf("read catalog apply receipt: %w", err)
	}
	var receipt catalogApplyReceipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return catalogApplyReceipt{}, fmt.Errorf("decode catalog apply receipt: %w", err)
	}
	return receipt, nil
}

// Reconciliation positions can include other albums and unassigned tracks.
// Follow only the winning provider tracks actually materialized by this apply.
func musicBrainzApplyReceipt(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader) (catalogApplyReceipt, error) {
	receipt := catalogApplyReceipt{Code: "musicbrainz", Positions: make(map[domain.MediaVariantID]catalogPosition)}
	decision, err := currentAutomaticApplyDecision(header)
	if err != nil {
		return receipt, err
	}
	receipt.ProviderReleaseID = decision.SelectedRelease.ProviderReleaseID
	var rows []struct {
		ReleaseID, PositionID, TrackID uuid.UUID
		Member                         domain.MediaVariantID
	}
	if err := tx.NewRaw(`SELECT r.release_id,r.id AS position_id,t.provider_track_id AS track_id,
			decode(pair->>'file_member_id','hex') AS member
		FROM provider_local_release b JOIN release_track r ON r.release_id=b.local_release_id
		JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.provider_id=b.provider_id
			AND t.binding_release_id=b.provider_release_id
		JOIN jsonb_array_elements(?::jsonb#>'{evaluation_decision,assignments}') pair ON (pair->>'provider_track_id')::uuid=t.provider_track_id
			AND (pair->>'medium')::int=r.medium+1 AND (pair->>'position')::int=r.position+1
		WHERE b.provider_id=? AND b.provider_release_id=?`, string(header.EvaluationEvidence),
		header.ProviderID, receipt.ProviderReleaseID).Scan(ctx, &rows); err != nil {
		return receipt, err
	}
	for _, row := range rows {
		receipt.LocalReleaseID = row.ReleaseID
		receipt.Positions[row.Member] = catalogPosition{row.PositionID, row.TrackID}
	}
	if len(receipt.Positions) != len(decision.Assignments) {
		return receipt, ErrIncomingMatchConflict
	}
	return receipt, nil
}
