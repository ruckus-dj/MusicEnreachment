package service

import (
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

func TestPublicationNativeInstallFailureDistinguishesAtomicRefusal(t *testing.T) {
	t.Parallel()

	const privatePath = "/must-not-appear/in-the-diagnostic"
	atomicErr := &fs.PathError{
		Op: "rename", Path: privatePath, Err: sourcefs.ErrAtomicInstallUnavailable,
	}
	result := publicationNativeInstallFailure("install publication", atomicErr)
	if !errors.Is(result, sourcefs.ErrAtomicInstallUnavailable) ||
		!errors.Is(result, atomicErr) || strings.Contains(result.Error(), privatePath) {
		t.Fatalf("atomic install error was not safely preserved: %v", result)
	}
	facts := deliverydiagnostic.FactsOf(result)
	if facts.Reason != deliverydiagnostic.ReasonAtomicInstallUnavailable ||
		facts.Stage != deliverydiagnostic.StageInstallingFile || facts.Action != deliverydiagnostic.ActionInstallFile {
		t.Fatalf("unexpected atomic install facts: %+v", facts)
	}
	for _, cause := range []error{fs.ErrExist, fs.ErrPermission, errors.New("I/O failure")} {
		result := publicationNativeInstallFailure("install publication", cause)
		if !errors.Is(result, cause) || deliverydiagnostic.FactsOf(result).Reason == deliverydiagnostic.ReasonAtomicInstallUnavailable {
			t.Fatalf("unrelated failure classified as atomic install refusal: %v", result)
		}
	}
}
