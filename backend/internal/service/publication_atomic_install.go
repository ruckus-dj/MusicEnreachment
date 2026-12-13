package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationAtomicInstallError struct{ cause error }

func (*publicationAtomicInstallError) Error() string {
	return "atomic publication installation is unavailable; check the output filesystem configuration"
}

func (err *publicationAtomicInstallError) Unwrap() error { return err.cause }

func publicationNativeInstallFailure(action string, err error, collision bool) error {
	if errors.Is(err, sourcefs.ErrAtomicInstallUnavailable) {
		return filedecision.WithKind(deliverydiagnostic.WithFacts(&publicationAtomicInstallError{cause: err}, deliverydiagnostic.Facts{
			Reason: deliverydiagnostic.ReasonAtomicInstallUnavailable,
			Action: deliverydiagnostic.ActionInstallFile, Stage: deliverydiagnostic.StageInstallingFile,
			Role: deliverydiagnostic.RoleInstalledOutput, Impact: deliverydiagnostic.ImpactFailed,
			OSCode: deliverydiagnostic.OSCodeOf(err), NextStep: deliverydiagnostic.NextCheckInputs,
		}), filedecision.RefusedBeforeMutation)
	}
	kind := filedecision.RecoveryRequired
	if collision {
		kind = filedecision.RefusedBeforeMutation
	}
	return filedecision.WithKind(fmt.Errorf("%s: %w", action, err), kind)
}

func reportCompletedPublicationCleanup(ctx context.Context, message string, guard persistence.PublicationDeliveryGuard, err error) {
	if err != nil {
		cleanup := filedecision.WithKind(err, filedecision.CompletedCleanupOutstanding)
		slog.WarnContext(ctx, message, "operation_id", guard.OperationID, "job_id", guard.RiverJobID,
			"attempt", guard.RiverAttempt, "stage", "cleaning_up", "reason", "staging_cleanup_failed",
			"file_decision", filedecision.KindOf(cleanup))
	}
}
