package service

import (
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

func TestPublicationNativeInstallFailureDistinguishesAtomicRefusal(t *testing.T) {
	t.Parallel()

	const privatePath = "/must-not-appear/in-the-diagnostic"
	atomicErr := &fs.PathError{
		Op: "rename", Path: privatePath, Err: sourcefs.ErrAtomicInstallUnavailable,
	}
	result := publicationNativeInstallFailure("install publication", atomicErr, false)
	if !errors.Is(result, sourcefs.ErrAtomicInstallUnavailable) ||
		!errors.Is(result, atomicErr) || strings.Contains(result.Error(), privatePath) ||
		filedecision.KindOf(result) != filedecision.RefusedBeforeMutation {
		t.Fatalf("atomic install error was not safely preserved: %v", result)
	}
	facts := deliverydiagnostic.FactsOf(result)
	if facts.Reason != deliverydiagnostic.ReasonAtomicInstallUnavailable ||
		facts.Stage != deliverydiagnostic.StageInstallingFile || facts.Action != deliverydiagnostic.ActionInstallFile {
		t.Fatalf("unexpected atomic install facts: %+v", facts)
	}
	for _, cause := range []error{fs.ErrExist, fs.ErrPermission, errors.New("I/O failure")} {
		result := publicationNativeInstallFailure("install publication", cause, false)
		if !errors.Is(result, cause) || deliverydiagnostic.FactsOf(result).Reason == deliverydiagnostic.ReasonAtomicInstallUnavailable {
			t.Fatalf("unrelated failure classified as atomic install refusal: %v", result)
		}
		if got := filedecision.KindOf(result); got != filedecision.RecoveryRequired {
			t.Fatalf("unknown native failure decision = %v, want recovery (%v)", got, result)
		}
	}
	collision := publicationNativeInstallFailure("install publication", fs.ErrExist, true)
	if !errors.Is(collision, fs.ErrExist) || filedecision.KindOf(collision) != filedecision.RefusedBeforeMutation {
		t.Fatalf("native no-replace collision = %v", collision)
	}
}
