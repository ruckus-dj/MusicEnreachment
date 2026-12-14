package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// PublicationWorkspaceBootstrap records completed creates at one registered
// location. An unconfirmed create says nothing about filesystem presence.
type PublicationWorkspaceBootstrap struct {
	DirectoryCreated bool
	Marker           *fileversion.Stamp
}

// ConfirmPublicationWorkspaceDirectory checkpoints a successful exclusive
// native directory creation by this delivery, not discovery of an existing
// directory.
func (repository *SetupManagerRepository) ConfirmPublicationWorkspaceDirectory(
	ctx context.Context, guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace,
) error {
	const update = `SET directory_created=true WHERE NOT directory_created AND `
	return repository.confirmPublicationWorkspaceBootstrap(ctx, guard, kind, workspace, "confirm publication workspace directory", update)
}

// ConfirmPublicationWorkspaceMarker checkpoints the measured version of the
// .writer file created exclusively by this delivery in its confirmed workspace.
// The stamp is not ownership evidence for an independently discovered marker.
func (repository *SetupManagerRepository) ConfirmPublicationWorkspaceMarker(
	ctx context.Context, guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace, stamp fileversion.Stamp,
) error {
	const action = "confirm publication workspace marker"
	if !stamp.Valid() {
		return fmt.Errorf("%s: invalid marker stamp: %w", action, ErrPublicationAdmissionConflict)
	}
	const update = `SET marker_size_bytes=?, marker_mtime=? WHERE directory_created AND marker_mtime IS NULL AND `
	return repository.confirmPublicationWorkspaceBootstrap(ctx, guard, kind, workspace, action, update,
		stamp.SizeBytes, fileversion.NormalizeMTime(stamp.MTime))
}

func (repository *SetupManagerRepository) confirmPublicationWorkspaceBootstrap(
	ctx context.Context, guard PublicationDeliveryGuard, kind PublicationWorkspaceKind, workspace PublicationWorkspace,
	action, update string, args ...any,
) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	args = append(args, publicationWorkspaceCustodyArgs(guard, kind, workspace)...)
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readLivePublicationDelivery(ctx, tx, guard, action, true)
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.Attempt.Phase != "preparing" || snapshot.Attempt.PreparedCandidate != nil {
			return ErrPublicationAdmissionConflict
		}
		args = append(args, snapshot.auxiliaryWriteScopeArgs()...)
		result, err := tx.ExecContext(ctx, `UPDATE publication_workspace `+update+publicationWorkspaceCustodyPredicate+
			` AND `+publicationDeliveryAuxiliaryWriteScope, args...)
		if err != nil {
			return fmt.Errorf("%s: update checkpoint: %w", action, err)
		}
		if err := publicationWorkspaceRequireChange(result, action); err != nil {
			return err
		}
		return snapshot.checkAuxiliaryWriteScope(ctx, tx, "", nil)
	})
}

// ReadPublicationWorkspaceBootstrap returns persisted checkpoint facts for the
// exact registration even after its delivery expires. Neither a missing row
// nor a missing checkpoint establishes that the workspace is absent on disk.
func (repository *SetupManagerRepository) ReadPublicationWorkspaceBootstrap(
	ctx context.Context, workspace PublicationWorkspace,
) (PublicationWorkspaceBootstrap, bool, error) {
	var bootstrap PublicationWorkspaceBootstrap
	var size sql.NullInt64
	var mtime sql.NullTime
	err := repository.db.NewRaw(`SELECT directory_created,marker_size_bytes,marker_mtime FROM publication_workspace
		WHERE id=? AND root_path=? AND relative_path=?`, workspace.ID, workspace.RootPath, workspace.RelativePath).
		Scan(ctx, &bootstrap.DirectoryCreated, &size, &mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return PublicationWorkspaceBootstrap{}, false, nil
	}
	if err != nil {
		return PublicationWorkspaceBootstrap{}, false, fmt.Errorf("read publication workspace bootstrap: %w", err)
	}
	if size.Valid && mtime.Valid {
		bootstrap.Marker = &fileversion.Stamp{SizeBytes: size.Int64, MTime: fileversion.NormalizeMTime(mtime.Time)}
	}
	return bootstrap, true, nil
}
