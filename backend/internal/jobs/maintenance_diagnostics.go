package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func maintenanceReason(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, errMissingMoveRestoreLease):
		return "recovery_lease_missing"
	case errors.Is(err, errAmbiguousToolTarget), errors.Is(err, sourcefs.ErrRegisteredArtifactChanged):
		return "ownership_conflict"
	case errors.Is(err, sourcefs.ErrStagedWitnessUnavailable):
		return "ownership_unverified"
	case errors.Is(err, service.ErrSourceAnalysisInputChanged):
		return "source_changed"
	case errors.Is(err, persistence.ErrSourceAnalysisStale):
		return "stale_delivery"
	case errors.Is(err, persistence.ErrToolsRootMoveActive):
		return "tools_move_active"
	default:
		return classifyBackgroundError(err)
	}
}

func logMaintenanceStage(ctx context.Context, family string, operationID uuid.UUID, jobID int64, attempt int, stage string, started time.Time, err error) {
	logMaintenanceOutcome(ctx, family, operationID, jobID, attempt, stage, started, maintenanceReason(err), err != nil)
}

func logMaintenanceOutcome(ctx context.Context, family string, operationID uuid.UUID, jobID int64, attempt int, stage string, started time.Time, reason string, failed bool) {
	level := slog.LevelDebug
	if failed {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "maintenance stage completed",
		"family", family, "operation_id", operationID, "job_id", jobID, "attempt", attempt,
		"stage", stage, "reason", reason, "duration_ms", time.Since(started).Milliseconds())
}

// River persists and may log worker error strings. Keep the public diagnostic
// safe while preserving the original cause for in-process classification.
type maintenanceDeliveryError struct {
	safe  string
	cause error
}

func (err maintenanceDeliveryError) Error() string { return err.safe }
func (err maintenanceDeliveryError) Unwrap() error { return err.cause }
