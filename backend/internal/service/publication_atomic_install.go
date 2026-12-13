package service

import (
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

type publicationAtomicInstallError struct{ cause error }

func (*publicationAtomicInstallError) Error() string {
	return "atomic publication installation is unavailable; check the output filesystem configuration"
}

func (err *publicationAtomicInstallError) Unwrap() error { return err.cause }

func publicationNativeInstallFailure(action string, err error) error {
	if !errors.Is(err, sourcefs.ErrAtomicInstallUnavailable) {
		return fmt.Errorf("%s: %w", action, err)
	}
	return deliverydiagnostic.WithFacts(&publicationAtomicInstallError{cause: err}, deliverydiagnostic.Facts{
		Reason: deliverydiagnostic.ReasonAtomicInstallUnavailable,
		Action: deliverydiagnostic.ActionInstallFile, Stage: deliverydiagnostic.StageInstallingFile,
		Role: deliverydiagnostic.RoleInstalledOutput, Impact: deliverydiagnostic.ImpactFailed,
		OSCode: deliverydiagnostic.OSCodeOf(err), NextStep: deliverydiagnostic.NextCheckInputs,
	})
}
