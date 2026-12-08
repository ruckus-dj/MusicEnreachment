//go:build !linux && !darwin && !windows

package sourcefs

import (
	"context"
	"path/filepath"
)

type unsupportedOpener struct{}

func newPlatformOpener() Opener { return unsupportedOpener{} }

func (unsupportedOpener) OpenRoot(_ context.Context, absolute string) (Directory, error) {
	if !filepath.IsAbs(absolute) || absolute == "" {
		return nil, ErrInvalidPath
	}
	return nil, ErrUnsupported
}
