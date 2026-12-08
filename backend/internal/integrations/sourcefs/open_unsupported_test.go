//go:build !linux && !darwin && !windows

package sourcefs

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestUnsupportedOpenerFailsClosedWithoutPathnameAccess(t *testing.T) {
	opener := NewOpener()
	if _, err := opener.OpenRoot(t.Context(), filepath.Join(t.TempDir(), "not-created")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("valid root error = %v, want ErrUnsupported", err)
	}
	if _, err := opener.OpenRoot(t.Context(), "relative"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("relative root error = %v, want ErrInvalidPath", err)
	}
}
