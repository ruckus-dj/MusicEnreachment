//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package tools

import (
	"os"
	"os/exec"
)

func configureFileCommandTransport(cmd *exec.Cmd, input *os.File) error {
	cmd.ExtraFiles = []*os.File{input}
	return nil
}
