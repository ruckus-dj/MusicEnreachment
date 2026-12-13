package sourcefs

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsSourceLookupFailure(t *testing.T) {
	for _, test := range []struct {
		name        string
		status      windows.NTStatus
		want        SourceRemovalOutcome
		unavailable bool
	}{
		{name: "object name missing", status: windows.STATUS_OBJECT_NAME_NOT_FOUND, want: SourceRemovalMissingLeaf},
		{name: "object path missing", status: windows.STATUS_OBJECT_PATH_NOT_FOUND, want: SourceRemovalNotRemoved, unavailable: true},
		{name: "unspecified missing file", status: windows.STATUS_NO_SUCH_FILE, want: SourceRemovalNotRemoved},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome, err := windowsSourceLookupFailure(errors.Join(os.ErrNotExist, test.status))
			if outcome != test.want || !errors.Is(err, test.status) || !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrSourcePathUnavailable) != test.unavailable {
				t.Fatalf("windowsSourceLookupFailure() = (%v, %v), want %v retaining missing cause (unavailable path: %t)", outcome, err, test.want, test.unavailable)
			}
		})
	}
}
