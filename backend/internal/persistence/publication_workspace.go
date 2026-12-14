package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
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
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, action, true)
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.Attempt.Phase != "preparing" || snapshot.Attempt.PreparedCandidate != nil {
			return ErrPublicationAdmissionConflict
		}
		attempt := &snapshot.Attempt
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

		id := uuid.New()
		relativePath := path.Join(path.Dir(target.RelativePath), ".publication-delivery-"+id.String())
		if kind == PublicationWorkspacePrepared {
			relativePath = path.Join("analysis", ".publication-staging", id.String())
		}
		workspace = PublicationWorkspace{ID: id, RootPath: expectedRoot, RelativePath: relativePath}
		const rootPredicate = ` AND EXISTS (SELECT 1 FROM app_setting WHERE setting_name='output_directory' AND setting_value=?)`
		args := append(publicationWorkspaceCustodyArgs(guard, kind, workspace), snapshot.auxiliaryWriteScopeArgs()...)
		args = append(args, expectedRoot)
		result, err := tx.ExecContext(ctx, `INSERT INTO publication_workspace
			(id,root_path,relative_path,kind,operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,epoch,position_id,candidate_generation)
			SELECT ?::uuid,?,?,?,?::uuid,?,?,?,?::uuid,?::uuid,?::uuid,?::uuid
			WHERE `+publicationDeliveryAuxiliaryWriteScope+rootPredicate, args...)
		if err != nil {
			return fmt.Errorf("%s: insert registration: %w", action, err)
		}
		if err := publicationWorkspaceRequireChange(result, action); err != nil {
			return err
		}
		return snapshot.checkAuxiliaryWriteScope(ctx, tx, rootPredicate, []any{expectedRoot})
	})
	if err != nil {
		return PublicationWorkspace{}, err
	}
	return workspace, nil
}

// retainPublicationWorkspacePayload binds a new durable handoff to the exact
// workspace. Its independent receipt outlives the permit or attempt.
func retainPublicationWorkspacePayload(
	ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace,
	fileName string, identity PublicationFileIdentity,
) error {
	if identity.SizeBytes == nil || identity.MTime == nil {
		return ErrPublicationAdmissionConflict
	}
	stamp := fileversion.Stamp{SizeBytes: *identity.SizeBytes, MTime: time.UnixMicro(*identity.MTime)}
	if !stamp.Valid() || !validPublicationWorkspacePayloadLeaf(fileName) || !validSHA256(identity.SHA256) {
		return ErrPublicationAdmissionConflict
	}
	args := append([]any{fileName, stamp.SizeBytes, fileversion.NormalizeMTime(stamp.MTime), identity.SHA256},
		publicationWorkspaceCustodyArgs(guard, kind, workspace)...)
	result, err := tx.ExecContext(ctx, `UPDATE publication_workspace
		SET payload_file_name=?,payload_size_bytes=?,payload_mtime=?,payload_sha256=?
		WHERE payload_file_name IS NULL AND `+publicationWorkspaceCustodyPredicate, args...)
	if err != nil {
		return fmt.Errorf("retain publication workspace payload: %w", err)
	}
	return publicationWorkspaceRequireChange(result, "retain publication workspace payload")
}

func validPublicationWorkspacePayloadLeaf(name string) bool {
	return validPublicationCandidateLeaf(name) && !strings.EqualFold(name, ".writer") && !strings.ContainsRune(name, ':')
}

const publicationWorkspaceCustodyPredicate = `id=? AND root_path=? AND relative_path=? AND kind=?
	AND operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=?
	AND claim_uuid=? AND epoch=? AND position_id=? AND candidate_generation=? AND cleanup_phase='pending'`

func publicationWorkspaceCustodyArgs(guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace) []any {
	return []any{workspace.ID, workspace.RootPath, workspace.RelativePath, kind,
		guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt,
		guard.ClaimUUID, guard.Epoch, guard.ExpectedPositionID, guard.CandidateGeneration}
}

// RetirePublicationWorkspace closes a bootstrap-only registration after the
// allocating delivery establishes safe absence. It cannot consume a payload
// receipt or an in-progress janitor row.
func (repository *SetupManagerRepository) RetirePublicationWorkspace(ctx context.Context, workspace PublicationWorkspace) error {
	if _, err := repository.db.ExecContext(ctx, `DELETE FROM publication_workspace WHERE id=? AND root_path=? AND relative_path=?
		AND cleanup_phase='pending' AND payload_file_name IS NULL AND pg_try_advisory_xact_lock(?)`,
		workspace.ID, workspace.RootPath, workspace.RelativePath, publicationWorkspaceCleanupLockKey(workspace.ID)); err != nil {
		return fmt.Errorf("retire publication workspace: %w", err)
	}
	return nil
}
