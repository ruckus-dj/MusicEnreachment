package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// RunPublicationReconciliationListener dispatches only the epoch and position
// named by a committed change. Reconnect catchup repairs missed signals.
func RunPublicationReconciliationListener(
	ctx context.Context,
	config *pgx.ConnConfig,
	dispatch func(context.Context, uuid.UUID, uuid.UUID) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) {
	runCommittedNotifications(ctx, config, persistence.PublicationReconciliationWakeChannel, func(ctx context.Context, payload string) error {
		left, right, ok := strings.Cut(payload, ":")
		epoch, epochErr := uuid.Parse(left)
		position, positionErr := uuid.Parse(right)
		if !ok || epochErr != nil || positionErr != nil || epoch == uuid.Nil || position == uuid.Nil {
			return fmt.Errorf("invalid publication reconciliation wake identity")
		}
		return dispatch(ctx, epoch, position)
	}, catchUp, logger)
}
