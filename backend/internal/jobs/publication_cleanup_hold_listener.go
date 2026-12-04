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

func RunPublicationCleanupHoldListener(ctx context.Context, config *pgx.ConnConfig,
	dispatch func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error,
	catchUp func(context.Context) error, logger *slog.Logger,
) {
	runCommittedNotifications(ctx, config, persistence.PublicationCleanupHoldWakeChannel, func(ctx context.Context, payload string) error {
		left, right, ok := strings.Cut(payload, ":")
		id, err := uuid.Parse(right)
		if !ok || err != nil || id == uuid.Nil {
			return fmt.Errorf("invalid publication cleanup hold wake")
		}
		if left == "origin" {
			return dispatch(ctx, id, uuid.Nil, uuid.Nil)
		}
		location, err := uuid.Parse(left)
		if err != nil || location == uuid.Nil {
			return fmt.Errorf("invalid publication cleanup hold location")
		}
		return dispatch(ctx, uuid.Nil, location, id)
	}, catchUp, logger)
}
