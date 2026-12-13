package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationWorkspaceCheckpoints interface {
	ConfirmPublicationWorkspaceDirectory(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, persistence.PublicationWorkspace) error
	ConfirmPublicationWorkspaceMarker(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, persistence.PublicationWorkspace, fileversion.Stamp) error
}

type publicationWorkspaceRegistration struct {
	repository publicationWorkspaceCheckpoints
	guard      persistence.PublicationDeliveryGuard
	kind       persistence.PublicationWorkspaceKind
	workspace  persistence.PublicationWorkspace
}

func (registration publicationWorkspaceRegistration) name() string {
	return path.Base(registration.workspace.RelativePath)
}

func (executor *PublicationExecutor) registerPublicationWorkspace(
	ctx context.Context,
	guard persistence.PublicationDeliveryGuard,
	kind persistence.PublicationWorkspaceKind,
	outputRoot, targetRelative string,
) (publicationWorkspaceRegistration, error) {
	workspace, err := executor.repository.RegisterPublicationWorkspace(ctx, guard, kind, outputRoot)
	if err != nil {
		return publicationWorkspaceRegistration{}, fmt.Errorf("register publication workspace: %w", err)
	}

	var parent, name string
	switch kind {
	case persistence.PublicationWorkspaceOrdinary:
		parent, name = path.Dir(targetRelative), simplePublicationStagingPrefix+workspace.ID.String()
	case persistence.PublicationWorkspacePrepared:
		parent, name = path.Join(publicationStagingTechnicalDir, publicationStagingDir), workspace.ID.String()
	default:
		return publicationWorkspaceRegistration{}, errors.New("invalid publication workspace kind")
	}
	if workspace.ID == uuid.Nil || !filepath.IsAbs(outputRoot) || filepath.Clean(outputRoot) != outputRoot ||
		workspace.RootPath != outputRoot || workspace.RelativePath != path.Join(parent, name) {
		return publicationWorkspaceRegistration{}, errors.New("registered publication workspace does not match the delivery")
	}
	return publicationWorkspaceRegistration{repository: executor.repository, guard: guard, kind: kind, workspace: workspace}, nil
}
