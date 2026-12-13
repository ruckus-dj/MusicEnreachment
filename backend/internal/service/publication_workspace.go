package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (executor *PublicationExecutor) registerPublicationWorkspace(
	ctx context.Context,
	guard persistence.PublicationDeliveryGuard,
	kind persistence.PublicationWorkspaceKind,
	outputRoot, targetRelative string,
) (string, error) {
	workspace, err := executor.repository.RegisterPublicationWorkspace(ctx, guard, kind, outputRoot)
	if err != nil {
		return "", fmt.Errorf("register publication workspace: %w", err)
	}

	var parent, name string
	switch kind {
	case persistence.PublicationWorkspaceOrdinary:
		parent, name = path.Dir(targetRelative), simplePublicationStagingPrefix+workspace.ID.String()
	case persistence.PublicationWorkspacePrepared:
		parent, name = path.Join(publicationStagingTechnicalDir, publicationStagingDir), workspace.ID.String()
	default:
		return "", errors.New("invalid publication workspace kind")
	}
	if workspace.ID == uuid.Nil || !filepath.IsAbs(outputRoot) || filepath.Clean(outputRoot) != outputRoot ||
		workspace.RootPath != outputRoot || workspace.RelativePath != path.Join(parent, name) {
		return "", errors.New("registered publication workspace does not match the delivery")
	}
	return name, nil
}
