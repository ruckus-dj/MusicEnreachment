package service

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const publicationWorkspaceCleanupPageSize = 16

type publicationWorkspaceCleanupRepository interface {
	ListPublicationWorkspaceCleanupPage(context.Context, persistence.PublicationWorkspaceKind, uuid.UUID, int) ([]persistence.PublicationWorkspace, error)
	WithPublicationWorkspaceCleanup(
		context.Context, persistence.PublicationWorkspace,
		func(context.Context, persistence.PublicationWorkspaceCleanupRow, persistence.PublicationWorkspaceCleanupJournal) error,
	) (bool, error)
}

// PublicationWorkspaceSweeper advances independent cursors for ordinary and
// prepared work. Its owner runs startup and scheduled passes serially.
type PublicationWorkspaceSweeper struct {
	repository    publicationWorkspaceCleanupRepository
	logger        *slog.Logger
	ordinary      uuid.UUID
	prepared      uuid.UUID
	preparedFirst bool
}

func NewPublicationWorkspaceSweeper(repository *persistence.SetupManagerRepository, logger *slog.Logger) *PublicationWorkspaceSweeper {
	return &PublicationWorkspaceSweeper{repository: repository, logger: logger}
}

// Sweep visits at most one page per kind, advancing even past blocked rows.
// The repository holds custody only for the row currently being processed.
func (sweeper *PublicationWorkspaceSweeper) Sweep(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	preparedFirst := sweeper.preparedFirst
	sweeper.preparedFirst = !preparedFirst
	if preparedFirst {
		prepared := sweeper.sweepPage(ctx, persistence.PublicationWorkspacePrepared, &sweeper.prepared)
		return errors.Join(prepared, sweeper.sweepPage(ctx, persistence.PublicationWorkspaceOrdinary, &sweeper.ordinary))
	}
	ordinary := sweeper.sweepPage(ctx, persistence.PublicationWorkspaceOrdinary, &sweeper.ordinary)
	return errors.Join(ordinary, sweeper.sweepPage(ctx, persistence.PublicationWorkspacePrepared, &sweeper.prepared))
}

func (sweeper *PublicationWorkspaceSweeper) sweepPage(
	ctx context.Context,
	kind persistence.PublicationWorkspaceKind,
	cursor *uuid.UUID,
) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := sweeper.repository.ListPublicationWorkspaceCleanupPage(ctx, kind, *cursor, publicationWorkspaceCleanupPageSize)
	if err != nil {
		return err
	}
	for _, workspace := range rows {
		if err := ctx.Err(); err != nil {
			return errors.Join(resultErr, err)
		}
		*cursor = workspace.ID
		_, err := sweeper.repository.WithPublicationWorkspaceCleanup(ctx, workspace, func(
			ctx context.Context, row persistence.PublicationWorkspaceCleanupRow, journal persistence.PublicationWorkspaceCleanupJournal,
		) error {
			return cleanRegisteredPublicationWorkspace(ctx, row, journal, sourcefs.NewOutputOpener())
		})
		if err != nil && ctx.Err() == nil {
			sweeper.logPreservedWorkspace(ctx, workspace, kind, err)
			resultErr = errors.Join(resultErr, err)
		}
	}
	if len(rows) < publicationWorkspaceCleanupPageSize {
		*cursor = uuid.Nil
	}
	return errors.Join(resultErr, ctx.Err())
}

func (sweeper *PublicationWorkspaceSweeper) logPreservedWorkspace(
	ctx context.Context, workspace persistence.PublicationWorkspace, kind persistence.PublicationWorkspaceKind, err error,
) {
	if sweeper.logger == nil {
		return
	}
	sweeper.logger.WarnContext(ctx, "preserve publication workspace during cleanup",
		"stage", "cleaning_up", "reason", publicationWorkspaceCleanupReason(err),
		"workspace_kind", string(kind), "workspace_id", workspace.ID.String())
}
