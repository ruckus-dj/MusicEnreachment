//go:build windows

package tools

import (
	"os"
	"os/exec"
)

func configureFileCommandTransport(cmd *exec.Cmd, input *os.File) error {
	cmd.Stdin = input
	return nil
}
