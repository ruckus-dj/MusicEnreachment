package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Only a successful rerun or promotion can supersede a digestless capture.
func deleteSupersededCapture(ctx context.Context, tx bun.IDB, id uuid.UUID, table string, mutation artistSearchMutation, references string) error {
	// Lock before taking the DELETE snapshot so it sees concurrent reference writers.
	if _, err := tx.NewRaw(`SELECT id FROM `+table+` WHERE id=? AND source_sha256 IS NULL FOR UPDATE`, id).Exec(ctx); err != nil {
		return fmt.Errorf("lock superseded %s capture: %w", table, err)
	}
	if _, err := artistSearchWrite(tx, mutation, `DELETE FROM `+table+` AS result
		WHERE result.id=? AND result.source_sha256 IS NULL`+references, id).Exec(ctx); err != nil {
		return fmt.Errorf("delete superseded %s capture: %w", table, err)
	}
	return nil
}
