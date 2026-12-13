package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationWorkspaceKind selects the private namespace for a workspace.
type PublicationWorkspaceKind string

const (
	PublicationWorkspaceOrdinary PublicationWorkspaceKind = "ordinary"
	PublicationWorkspacePrepared PublicationWorkspaceKind = "prepared"
)

// PublicationWorkspace identifies a registered private directory, not an
// observed filesystem object or authority to install its contents.
type PublicationWorkspace struct {
	ID           uuid.UUID
	RootPath     string
	RelativePath string
}

// RegisterPublicationWorkspace commits a fresh location before the caller
// attempts exclusive directory creation. Existing registrations are never
// returned as authority to create or open a directory.
func (repository *SetupManagerRepository) RegisterPublicationWorkspace(
	ctx context.Context, guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, expectedRoot string,
) (PublicationWorkspace, error) {
	const action = "register publication workspace"
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return PublicationWorkspace{}, err
	}
	if kind != PublicationWorkspaceOrdinary && kind != PublicationWorkspacePrepared {
		return PublicationWorkspace{}, fmt.Errorf("%s: invalid workspace kind: %w", action, ErrPublicationAdmissionConflict)
	}
	if !filepath.IsAbs(expectedRoot) || filepath.Clean(expectedRoot) != expectedRoot {
		return PublicationWorkspace{}, fmt.Errorf("%s: invalid output root: %w", action, ErrPublicationAdmissionConflict)
	}

	var workspace PublicationWorkspace
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, action)
		if err != nil {
			return err
		}
		if !live || attempt.Phase != "preparing" || attempt.PreparedCandidate != nil {
			return ErrPublicationAdmissionConflict
		}
		target, err := firstPublicationManifestFileNode(attempt)
		if err != nil {
			return fmt.Errorf("%s: invalid target manifest: %w", action, ErrPublicationAdmissionConflict)
		}
		input, err := publicationExecutionInputs(attempt)
		if err != nil {
			return fmt.Errorf("%s: %w", action, err)
		}
		switch kind {
		case PublicationWorkspaceOrdinary:
			if attempt.CurrentFirstScope != nil || input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
				return ErrPublicationAdmissionConflict
			}
		case PublicationWorkspacePrepared:
			if !publicationPreparedCandidateInput(attempt, input) {
				return ErrPublicationAdmissionConflict
			}
		}

		var root string
		err = tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='output_directory' FOR SHARE`).Scan(ctx, &root)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPublicationAdmissionConflict
		}
		if err != nil {
			return fmt.Errorf("%s: read output root: %w", action, err)
		}
		if root != expectedRoot {
			return ErrPublicationAdmissionConflict
		}

		id := uuid.New()
		relativePath := path.Join(path.Dir(target.RelativePath), ".publication-delivery-"+id.String())
		if kind == PublicationWorkspacePrepared {
			relativePath = path.Join("analysis", ".publication-staging", id.String())
		}
		workspace = PublicationWorkspace{ID: id, RootPath: root, RelativePath: relativePath}
		if _, err := tx.ExecContext(ctx, `INSERT INTO publication_workspace
			(id,root_path,relative_path,kind,operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,epoch,position_id,candidate_generation)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, workspace.ID, workspace.RootPath, workspace.RelativePath, kind,
			guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID,
			guard.Epoch, guard.ExpectedPositionID, guard.CandidateGeneration); err != nil {
			return fmt.Errorf("%s: insert registration: %w", action, err)
		}
		return nil
	})
	if err != nil {
		return PublicationWorkspace{}, err
	}
	return workspace, nil
}

// lockPublicationWorkspaceCustody binds a new durable write to the workspace
// registered by this delivery and prevents retirement until it commits.
func lockPublicationWorkspaceCustody(
	ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace,
) error {
	var found int
	err := tx.NewRaw(`SELECT 1 FROM publication_workspace WHERE `+publicationWorkspaceCustodyPredicate+` FOR SHARE`,
		publicationWorkspaceCustodyArgs(guard, kind, workspace)...).Scan(ctx, &found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("lock publication workspace custody: %w", err)
	}
	return nil
}

const publicationWorkspaceCustodyPredicate = `id=? AND root_path=? AND relative_path=? AND kind=?
	AND operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=?
	AND claim_uuid=? AND epoch=? AND position_id=? AND candidate_generation=?`

func publicationWorkspaceCustodyArgs(guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace) []any {
	return []any{workspace.ID, workspace.RootPath, workspace.RelativePath, kind,
		guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt,
		guard.ClaimUUID, guard.Epoch, guard.ExpectedPositionID, guard.CandidateGeneration}
}

// RetirePublicationWorkspace removes a live registration after the caller
// has established safe absence and finished all work on it. It is idempotent.
func (repository *SetupManagerRepository) RetirePublicationWorkspace(ctx context.Context, workspace PublicationWorkspace) error {
	if _, err := repository.db.ExecContext(ctx, `DELETE FROM publication_workspace WHERE id=? AND root_path=? AND relative_path=?`,
		workspace.ID, workspace.RootPath, workspace.RelativePath); err != nil {
		return fmt.Errorf("retire publication workspace: %w", err)
	}
	return nil
}
