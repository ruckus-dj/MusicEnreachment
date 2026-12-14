package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SourceRootUnavailable names a rejected scan start that proved the registered
// directory of a root inaccessible, together with the safe reason to record on
// the root. A start is refused before its operation exists, so the root is named
// directly and the write is guarded by the root values the rejected attempt
// observed before it checked the directory.
//
// ExpectedConfiguredPath and ExpectedLastSuccess are that observation: the
// write is refused as a no-op when either changed, so an edit that moved the
// root to another path or a successful scan that landed after the observation is
// never overwritten by the older, superseded result.
type SourceRootUnavailable struct {
	RootID                 uuid.UUID
	SafeError              string
	ExpectedConfiguredPath string
	ExpectedLastSuccess    *time.Time
}

// MarkSourceRootUnavailableForRoot records the unavailable state for a scan of a
// root refused before its operation existed. The rejected attempt passes the
// root values it observed while it checked the directory; the write is refused
// as a no-op when the stored root no longer matches them, so a later edit or a
// successful scan of the root is never overwritten by the older observation.
func (repository *SourceInventoryRepository) MarkSourceRootUnavailableForRoot(ctx context.Context, unavailable SourceRootUnavailable) error {
	if unavailable.SafeError == "" {
		return fmt.Errorf("mark source root unavailable: a safe error is required")
	}
	if unavailable.RootID == uuid.Nil {
		return fmt.Errorf("mark source root unavailable: a source root is required")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return markSourceRootUnavailable(ctx, tx, unavailable.RootID, unavailable.SafeError, func(root *SourceRoot) bool {
			return root.ConfiguredPath != unavailable.ExpectedConfiguredPath ||
				!sameSourceScanSuccess(root.LastSuccessfulScanAt, unavailable.ExpectedLastSuccess)
		})
	})
}

// markSourceRootUnavailable locks the root row and applies the update that only
// touches status, safe_error and updated_at. refuse is evaluated on the locked
// row, so a caller's pre-lock observation is compared against the state the
// write would replace; a true result leaves the root exactly as it is.
func markSourceRootUnavailable(ctx context.Context, tx bun.Tx, rootID uuid.UUID, safe string, refuse func(*SourceRoot) bool) error {
	root := new(SourceRoot)
	if err := tx.NewRaw("SELECT * FROM source_root WHERE id = ? FOR UPDATE", rootID).Scan(ctx, root); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("mark source root unavailable: source root no longer exists")
		}
		return fmt.Errorf("mark source root unavailable: lock source root: %w", err)
	}
	if refuse(root) {
		return nil
	}
	return writeUnavailableSourceRoot(ctx, tx, root, safe)
}

func writeUnavailableSourceRoot(ctx context.Context, tx bun.Tx, root *SourceRoot, safe string) error {
	if _, err := artistSearchUpdate(ctx, tx, artistSearchRootMutation, tx.NewUpdate().Model((*SourceRoot)(nil)).
		Set("status = ?", SourceRootStatusUnavailable).
		Set("safe_error = ?", safe).
		Set("updated_at = now()").
		Where("id = ?", root.ID)); err != nil {
		return fmt.Errorf("mark source root unavailable: %w", err)
	}
	if root.Status != SourceRootStatusUnavailable || root.SafeError == nil || *root.SafeError != safe {
		return notifySourceRootLibraryChanges(ctx, tx, root.ID)
	}
	return nil
}

func sourceRootAvailabilityChanged(root *SourceRoot) bool {
	return root.InventoryPath == nil || *root.InventoryPath != root.ConfiguredPath ||
		root.Status != SourceRootStatusAvailable || root.SafeError != nil
}

// sameSourceScanSuccess reports whether two last_successful_scan_at readings
// describe the same successful generation. A root that was never scanned
// carries no timestamp, so a reading that gained one means a success landed
// after the observation.
func sameSourceScanSuccess(stored, observed *time.Time) bool {
	if stored == nil || observed == nil {
		return stored == nil && observed == nil
	}
	return stored.Equal(*observed)
}
