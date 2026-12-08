//go:build !windows && !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris)

package tools

import (
	"errors"
	"os"
	"os/exec"
)

func configureFileCommandTransport(*exec.Cmd, *os.File) error {
	return errors.New("file command descriptor transport is unsupported")
}
