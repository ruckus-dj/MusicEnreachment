//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// jobCommandWaitDelay limits how long Wait waits for output-copy goroutines
// after the main process exits. Descendants may have inherited pipe handles;
// their continued existence is deliberately not treated as containment.
const jobCommandWaitDelay = 250 * time.Millisecond

// jobCommandLeaseQuiescenceDelay bounds how long a staged command waits for
// inherited lease descriptors to disappear after its main process exits.
const jobCommandLeaseQuiescenceDelay = 250 * time.Millisecond

type unixJobOutputWriter struct {
	mu     sync.Mutex
	writer io.Writer
	err    error
}

func (writer *unixJobOutputWriter) Write(data []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.err != nil {
		return len(data), nil
	}
	written, err := writer.writer.Write(data)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		writer.err = err
		// Keep draining the child pipe after a downstream failure, so the
		// process can exit and its wait result remains independent.
		return len(data), nil
	}
	return written, nil
}

func (writer *unixJobOutputWriter) Err() error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.err
}

func runPlatformJobCommand(ctx context.Context, request JobCommandRequest) (result JobCommandResult, returnedErr error) {
	staged := request.StagingLease != nil
	spawned := false
	defer func() {
		if staged && !spawned {
			// Validation, guard creation, or Start failed before any child
			// inherited the lease. No lease holder can outlive this call.
			result.QuiescenceEstablished = true
		}
	}()
	if request.Executable == "" || !filepath.IsAbs(request.Executable) {
		return result, errors.New("job command executable must be an absolute path")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	command := exec.CommandContext(ctx, request.Executable, request.Args...)
	command.Stdin = request.Input // borrowed: exec does not close the caller's file
	if request.Input == nil {
		command.Stdin = nil
	}
	if request.FileInput != nil {
		if err := configureFileCommandTransport(command, request.FileInput); err != nil {
			return result, fmt.Errorf("configure job command file input: %w", err)
		}
	}
	var leaseGuardRead, leaseGuardWrite *os.File
	var leaseProbeErr error
	defer func() {
		if leaseGuardWrite != nil {
			returnedErr = errors.Join(returnedErr, leaseGuardWrite.Close())
		}
		if leaseGuardRead != nil {
			returnedErr = errors.Join(returnedErr, leaseGuardRead.Close())
		}
	}()
	if staged {
		var err error
		leaseGuardRead, leaseGuardWrite, err = os.Pipe()
		if err != nil {
			return result, fmt.Errorf("create job command lease guard: %w", err)
		}
		// ExtraFiles appends after any file-command descriptor, so fd 3 remains
		// the input and the lease on fd 4 when both are present. The inherited
		// descriptor retains the flock after this process closes its copy. The
		// guard pipe write end is inherited alongside it and detects descendants
		// that keep the lease descriptor open after the main process exits.
		command.ExtraFiles = append(command.ExtraFiles, request.StagingLease, leaseGuardWrite)
	}
	stdout := &unixJobOutputWriter{writer: request.Stdout}
	if stdout.writer == nil {
		stdout.writer = io.Discard
	}
	stderr := &unixJobOutputWriter{writer: request.Stderr}
	if stderr.writer == nil {
		stderr.writer = io.Discard
	}
	command.Stdout = stdout
	command.Stderr = stderr
	command.WaitDelay = jobCommandWaitDelay
	if err := command.Start(); err != nil {
		return result, fmt.Errorf("start job command: %w", err)
	}
	spawned = true
	if leaseGuardWrite != nil {
		closeErr := leaseGuardWrite.Close()
		leaseGuardWrite = nil
		if closeErr != nil {
			leaseProbeErr = fmt.Errorf("close job command lease guard writer: %w", closeErr)
		}
	}

	waitErr := command.Wait()
	outputErr := errors.Join(outputWriterError("stdout", stdout.Err()), outputWriterError("stderr", stderr.Err()))
	// Wait's successful return or error establishes only the main process's
	// wait completion. A staged command additionally proves that no inherited
	// lease descriptor remains before claiming quiescence.
	quiescent := true
	if staged {
		if leaseProbeErr != nil {
			quiescent = false
		} else {
			holdersRemain, probeErr := publicationLeaseHoldersRemain(leaseGuardRead)
			if probeErr != nil {
				quiescent = false
				leaseProbeErr = fmt.Errorf("probe job command lease holders: %w", probeErr)
			} else {
				quiescent = !holdersRemain
			}
		}
	}
	result.QuiescenceEstablished = quiescent
	if command.ProcessState != nil {
		code := command.ProcessState.ExitCode()
		if code >= 0 {
			result.ExitCode = uint32(code)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		waitErr = errors.Join(waitErr, ctxErr)
	}
	waitErr = errors.Join(waitErr, outputErr, leaseProbeErr)
	if waitErr != nil {
		return result, fmt.Errorf("wait for job command: %w", waitErr)
	}
	return result, nil
}

// publicationLeaseHoldersRemain reports whether any descendant still holds the
// inherited guard pipe write end. The pipe is never written; EOF/HUP means the
// main process and every descendant that inherited the lease have exited.
func publicationLeaseHoldersRemain(read *os.File) (bool, error) {
	if read == nil {
		return false, errors.New("job command lease guard reader is required")
	}
	fds := []unix.PollFd{{Fd: int32(read.Fd()), Events: unix.POLLIN | unix.POLLHUP}}
	for {
		count, err := unix.Poll(fds, int(jobCommandLeaseQuiescenceDelay/time.Millisecond))
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return false, err
		}
		if count == 0 {
			return true, nil
		}
		events := fds[0].Revents
		if events&unix.POLLNVAL != 0 {
			return false, errors.New("job command lease guard descriptor is invalid")
		}
		if events&unix.POLLHUP != 0 {
			return false, nil
		}
		// POLLIN is unexpected because the guard pipe is never written; any
		// readiness other than a closed pipe is treated conservatively.
		return true, nil
	}
}

func outputWriterError(stream string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("write job command %s: %w", stream, err)
}
