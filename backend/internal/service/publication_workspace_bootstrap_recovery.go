package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationWorkspaceBootstrapReader interface {
	ReadPublicationWorkspaceBootstrap(context.Context, persistence.PublicationWorkspace) (persistence.PublicationWorkspaceBootstrap, bool, error)
}

type publicationWorkspaceBootstrapRetirer interface {
	publicationWorkspaceBootstrapReader
	RetirePublicationWorkspace(context.Context, persistence.PublicationWorkspace) error
}

// Called only by the allocating delivery after rollback and before any
// handoff. The row can be closed on observed absence; any surviving name
// needs the separate recovery workflow and its liveness checks.
func retireAbsentPublicationWorkspaceBootstrap(ctx context.Context, registration publicationWorkspaceRegistration) error {
	repository, ok := registration.repository.(publicationWorkspaceBootstrapRetirer)
	if !ok {
		return nil
	}
	observation, err := observePublicationWorkspaceBootstrap(ctx, repository, sourcefs.NewOutputOpener(), registration.workspace)
	if err != nil || observation != workspaceBootstrapAbsent {
		return err
	}
	return repository.RetirePublicationWorkspace(ctx, registration.workspace)
}

type publicationWorkspaceBootstrapObservation uint8

const (
	workspaceBootstrapUnresolved publicationWorkspaceBootstrapObservation = iota
	workspaceBootstrapAbsent
	workspaceBootstrapMarkerMatches
)

// observePublicationWorkspaceBootstrap reconciles one exact registration with
// the current namespace. It never writes: a matching marker is a version
// check, not an idle writer, a claim to its siblings, or deletion authority.
func observePublicationWorkspaceBootstrap(
	ctx context.Context,
	reader publicationWorkspaceBootstrapReader,
	opener sourcefs.OutputOpener,
	workspace persistence.PublicationWorkspace,
) (observation publicationWorkspaceBootstrapObservation, resultErr error) {
	relative := workspace.RelativePath
	base := path.Base(relative)
	ordinary := base == simplePublicationStagingPrefix+workspace.ID.String()
	prepared := relative == path.Join(publicationStagingTechnicalDir, publicationStagingDir, workspace.ID.String())
	if workspace.ID == uuid.Nil || path.IsAbs(relative) || path.Clean(relative) != relative ||
		(!ordinary && !prepared) {
		return workspaceBootstrapUnresolved, sourcefs.ErrInvalidPath
	}
	bootstrap, registered, err := reader.ReadPublicationWorkspaceBootstrap(ctx, workspace)
	if err != nil || !registered {
		return workspaceBootstrapUnresolved, err
	}
	root, err := opener.OpenRoot(ctx, workspace.RootPath)
	if err != nil {
		return workspaceBootstrapUnresolved, fmt.Errorf("open registered publication workspace root: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	if err := root.Verify(ctx); err != nil {
		return workspaceBootstrapUnresolved, err
	}
	parent := root
	if parentPath := path.Dir(relative); parentPath != "." {
		for component := range strings.SplitSeq(parentPath, "/") {
			dir, err := openExistingPublicationStagingDir(ctx, parent, component)
			if err != nil {
				return workspaceBootstrapUnresolved, fmt.Errorf("open registered publication workspace parent: %w", err)
			}
			defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
			parent = dir
		}
	}
	dir, err := openExistingPublicationStagingDir(ctx, parent, base)
	if errors.Is(err, fs.ErrNotExist) {
		return workspaceBootstrapAbsent, nil
	}
	if err != nil {
		return workspaceBootstrapUnresolved, err
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	if !bootstrap.DirectoryCreated || bootstrap.Marker == nil {
		return workspaceBootstrapUnresolved, nil
	}
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return workspaceBootstrapUnresolved, sourcefs.ErrUnsupported
	}
	marker, err := mutation.OpenExistingRegular(ctx, publicationStagingWriterLock)
	if errors.Is(err, fs.ErrNotExist) {
		return workspaceBootstrapUnresolved, nil
	}
	if err != nil {
		return workspaceBootstrapUnresolved, err
	}
	defer func() { resultErr = errors.Join(resultErr, marker.Close()) }()
	info, err := marker.Stat(ctx)
	if err != nil || !bootstrap.Marker.Matches(info) {
		return workspaceBootstrapUnresolved, err
	}
	return workspaceBootstrapMarkerMatches, nil
}
