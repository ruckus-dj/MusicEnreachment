package persistence

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ToolsExecutionInputs captures current configuration and installation records
// without holding a transaction over archive, executable, or filesystem I/O.
// The operation's confirmed target and any journals are separate from these
// facts; a change in these facts does not allow choosing a different target.
type ToolsExecutionInputs struct {
	ToolsRoot     string
	OutputRoot    string
	Installations []ToolInstallation
}

func (repository *SetupManagerRepository) ReadToolsExecutionInputs(ctx context.Context, installationID *uuid.UUID, goos, goarch string) (ToolsExecutionInputs, error) {
	var inputs ToolsExecutionInputs
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewRaw(`SELECT
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='tools_directory'),''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='output_directory'),'')`).
			Scan(ctx, &inputs.ToolsRoot, &inputs.OutputRoot); err != nil {
			return err
		}
		query := tx.NewSelect().Model(&inputs.Installations).Order("created_at ASC")
		if installationID != nil {
			query.Where("id=?", *installationID)
		} else {
			query.Where("platform_goos=? AND platform_goarch=?", goos, goarch)
		}
		return query.Scan(ctx)
	})
	return inputs, err
}
