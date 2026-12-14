package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/uptrace/bun"
)

// PublicationToolsForDelivery reads the frozen pair, its hold, and its root
// from one snapshot. It does not acquire tool or output mutation gates.
func (repository *SetupManagerRepository) PublicationToolsForDelivery(ctx context.Context, guard PublicationDeliveryGuard) ([]SourceAnalysisToolSelection, *ToolInstallation, string, bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, nil, "", false, err
	}
	var selections []SourceAnalysisToolSelection
	var installation *ToolInstallation
	var root string
	valid := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var unresolvedReset bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM output_reset_journal WHERE state <> 'finished')`).Scan(ctx, &unresolvedReset); err != nil {
			return fmt.Errorf("resolve publication tools: check unresolved output reset: %w", err)
		}
		if unresolvedReset {
			return errors.New("resolve publication tools: output reset recovery is required")
		}
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, "resolve publication tools", true)
		if err != nil {
			return err
		}
		if snapshot == nil || (snapshot.Attempt.Phase != "preparing" && snapshot.Attempt.Phase != "staged") {
			return nil
		}
		attempt := &snapshot.Attempt
		input, err := publicationExecutionInputs(attempt)
		if err != nil {
			return fmt.Errorf("resolve publication tools: decode frozen inputs: %w", err)
		}
		selections = append([]SourceAnalysisToolSelection(nil), input.Tools...)
		if err := validateFrozenPublicationTools(selections); err != nil {
			return fmt.Errorf("resolve publication tools: %w", err)
		}
		var held bool
		if err := tx.NewRaw(`SELECT count(*) = 1 AND bool_and(installation_id = ?) FROM operation_tool_read_hold WHERE operation_id=?`, selections[0].InstallationID, guard.OperationID).Scan(ctx, &held); err != nil {
			return fmt.Errorf("resolve publication tools: check installation hold: %w", err)
		}
		if !held {
			return nil
		}
		installation = new(ToolInstallation)
		if err := tx.NewSelect().Model(installation).Where("id=?", selections[0].InstallationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				installation = nil
				return nil
			}
			return fmt.Errorf("resolve publication tools: read installation: %w", err)
		}
		if err := validatePublicationInstallation(installation, selections); err != nil {
			installation = nil
			return nil
		}
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='tools_directory'`).Scan(ctx, &root); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("resolve publication tools: read tools root: %w", err)
		}
		if attempt.CurrentFirstStart != nil && filepath.Clean(root) != attempt.CurrentFirstStart.ToolsRoot {
			return nil
		}
		if attempt.SourceRepublishStart != nil && filepath.Clean(root) != attempt.SourceRepublishStart.ToolsRoot {
			return nil
		}
		if attempt.ManualRewriteStart != nil && filepath.Clean(root) != attempt.ManualRewriteStart.ToolsRoot {
			return nil
		}
		if attempt.ExecutionStart != nil && filepath.Clean(root) != attempt.ExecutionStart.ToolsRoot {
			return nil
		}
		valid = true
		return nil
	})
	if err != nil || !valid {
		return nil, nil, "", false, err
	}
	return selections, installation, root, true, nil
}
