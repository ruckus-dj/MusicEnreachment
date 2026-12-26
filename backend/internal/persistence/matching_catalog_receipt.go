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

type catalogApplyReceipt struct {
	OperationID    uuid.UUID `json:"operation_id"`
	Generation     int64     `json:"generation"`
	Code           string    `json:"code"`
	Digest         string    `json:"digest"`
	LocalReleaseID uuid.UUID `json:"local_release_id"`
	RecheckID      uuid.UUID `json:"recheck_id"`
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
