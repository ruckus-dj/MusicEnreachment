package tools

import (
	"context"
	"errors"
	"io"
	"os"
)

// JobCommandRequest describes a process launched by the platform command runner.
// Input is borrowed stdin and remains owned by its caller. FileInput is a
// borrowed already-open file transported using the platform's file-command
// descriptor convention (fd 3 on Unix, stdin on Windows). At most one may be
// set. A nil input uses the platform's null device. StagingLease is an optional
// publication-only lease index inherited by the child so an exclusive lock
// remains held while a subprocess can still write after this process stops.
// The child receives it as an additional inherited descriptor; callers keep
// ownership and close it themselves. Stdout and Stderr receive the respective
// streams; nil writers discard those streams.
type JobCommandRequest struct {
	Executable   string
	Args         []string
	Input        *os.File
	FileInput    *os.File
	StagingLease *os.File
	Stdout       io.Writer
	Stderr       io.Writer
}

// JobCommandResult describes the process exit and whether the runner established
// that the main process has exited. This does not prove that unrelated
// descendants have stopped or can no longer access inherited resources. When a
// StagingLease was supplied, quiescence additionally requires that no process
// that inherited the lease descriptor remains; a launch that never spawned a
// child reports quiescence so the caller can release the lease.
type JobCommandResult struct {
	QuiescenceEstablished bool
	ExitCode              uint32
}

// RunJobCommand runs executable with args and streams its output. On Linux and
// macOS, quiescence means only that the main process has exited; descendants are
// not contained. Other platforms without a supported backend fail closed.
func RunJobCommand(ctx context.Context, request JobCommandRequest) (JobCommandResult, error) {
	return runJobCommand(ctx, request, defaultHeavySubprocessRunner)
}

func runJobCommand(ctx context.Context, request JobCommandRequest, runner *LimitedRunner) (JobCommandResult, error) {
	if request.Input != nil && request.FileInput != nil {
		return JobCommandResult{QuiescenceEstablished: true}, errors.New("job command cannot use both stdin and file input")
	}
	release, err := runner.acquire(ctx)
	if err != nil {
		if request.StagingLease != nil {
			// No child was launched, so no process can hold the lease.
			return JobCommandResult{QuiescenceEstablished: true}, err
		}
		return JobCommandResult{}, err
	}
	defer release()
	return runPlatformJobCommand(ctx, request)
}
