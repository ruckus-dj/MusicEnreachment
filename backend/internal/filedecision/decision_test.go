package filedecision_test

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
)

func TestWithKindPreservesCause(t *testing.T) {
	t.Parallel()

	cause := &fs.PathError{Op: "remove", Path: "file", Err: fs.ErrPermission}
	err := filedecision.WithKind(cause, filedecision.RefusedBeforeMutation)
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr != cause || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error cause not preserved: %v", err)
	}
	if err.Error() != cause.Error() {
		t.Fatalf("error text = %q, want %q", err.Error(), cause.Error())
	}
	if err := filedecision.WithKind(nil, filedecision.Wait); err != nil {
		t.Fatalf("WithKind(nil, Wait) = %v, want nil", err)
	}
	if err := filedecision.WithKind(cause, 0); err != cause {
		t.Fatalf("WithKind(cause, 0) = %v, want original cause", err)
	}
}

func TestKindOfUsesOutermostPrimaryDecision(t *testing.T) {
	t.Parallel()

	cause := errors.New("file action failed")
	primary := filedecision.WithKind(cause, filedecision.RecoveryRequired)
	cleanup := filedecision.WithKind(errors.New("cleanup failed"), filedecision.CompletedCleanupOutstanding)
	for _, tt := range []struct {
		name string
		err  error
		want filedecision.Kind
	}{
		{name: "nil"},
		{name: "untagged", err: cause},
		{name: "only cleanup tagged", err: errors.Join(cause, cleanup)},
		{name: "wrapped primary", err: fmt.Errorf("outer: %w", primary), want: filedecision.RecoveryRequired},
		{name: "joined cleanup", err: errors.Join(primary, cleanup), want: filedecision.RecoveryRequired},
		{name: "outer decision", err: filedecision.WithKind(errors.Join(primary, cleanup), filedecision.Wait), want: filedecision.Wait},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := filedecision.KindOf(tt.err); got != tt.want {
				t.Fatalf("KindOf(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
