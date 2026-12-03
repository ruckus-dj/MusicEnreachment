//go:build linux || darwin

package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRunJobCommandUnixHelper(t *testing.T) {
	if os.Getenv("GO_WANT_UNIX_JOB_COMMAND_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_UNIX_JOB_COMMAND_MODE")
	if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "sleep" {
		mode = "sleep"
	}
	switch mode {
	case "success":
		_, _ = io.Copy(os.Stdout, os.Stdin)
		_, _ = io.WriteString(os.Stderr, "stderr")
	case "file-input":
		file := os.NewFile(3, "file-input")
		if file == nil {
			os.Exit(11)
		}
		_, _ = io.Copy(os.Stdout, file)
	case "staging-lease":
		if _, err := unix.FcntlInt(uintptr(3), unix.F_GETFD, 0); err != nil {
			os.Exit(12)
		}
		_, _ = io.WriteString(os.Stdout, "lease-ready\n")
		release := os.Getenv("GO_UNIX_JOB_COMMAND_RELEASE")
		for attempt := 0; attempt < 500; attempt++ {
			if _, err := os.Stat(release); err == nil {
				os.Exit(0)
			}
			time.Sleep(10 * time.Millisecond)
		}
		os.Exit(13)
	case "file-input-with-lease":
		file := os.NewFile(3, "file-input")
		if file == nil {
			os.Exit(11)
		}
		if _, err := unix.FcntlInt(uintptr(4), unix.F_GETFD, 0); err != nil {
			os.Exit(12)
		}
		_, _ = io.Copy(os.Stdout, file)
	case "output":
		_, _ = io.WriteString(os.Stdout, "output")
	case "nonzero":
		os.Exit(7)
	case "sleep":
		time.Sleep(10 * time.Second)
	case "pipe-child":
		child := exec.Command(os.Args[0], "-test.run=^TestRunJobCommandUnixHelper$", "--", "sleep")
		child.Env = make([]string, 0, len(os.Environ())+2)
		for _, item := range os.Environ() {
			if !strings.HasPrefix(item, "GO_WANT_UNIX_JOB_COMMAND_HELPER=") && !strings.HasPrefix(item, "GO_UNIX_JOB_COMMAND_MODE=") {
				child.Env = append(child.Env, item)
			}
		}
		child.Env = append(child.Env, "GO_WANT_UNIX_JOB_COMMAND_HELPER=1", "GO_UNIX_JOB_COMMAND_MODE=sleep")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(os.Stdout, "child-pid=%d\n", child.Process.Pid)
	}
	os.Exit(0)
	t.SkipNow()
}

func unixJobCommand(t *testing.T, _ string, args ...string) JobCommandRequest {
	t.Helper()
	executable, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return JobCommandRequest{
		Executable: executable,
		Args:       append([]string{"-test.run=^TestRunJobCommandUnixHelper$"}, args...),
	}
}

func runUnixJobHelper(t *testing.T, mode string, request JobCommandRequest) (JobCommandResult, error) {
	t.Helper()
	t.Setenv("GO_WANT_UNIX_JOB_COMMAND_HELPER", "1")
	t.Setenv("GO_UNIX_JOB_COMMAND_MODE", mode)
	return RunJobCommand(context.Background(), request)
}

func TestRunJobCommandUnixStreamsInputAndReportsExit(t *testing.T) {
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	_, _ = input.WriteString("borrowed")
	_, _ = input.Seek(0, io.SeekStart)
	var stdout, stderr bytes.Buffer
	request := unixJobCommand(t, "success")
	request.Input, request.Stdout, request.Stderr = input, &stdout, &stderr
	result, err := runUnixJobHelper(t, "success", request)
	if err != nil || !result.QuiescenceEstablished || result.ExitCode != 0 {
		t.Fatalf("RunJobCommand() = (%+v, %v), want completed exit 0", result, err)
	}
	if !strings.HasPrefix(stdout.String(), "borrowed") || stderr.String() != "stderr" {
		t.Fatalf("stdout/stderr = %q/%q", stdout.String(), stderr.String())
	}
	if _, err := input.Seek(0, io.SeekCurrent); err != nil {
		t.Fatalf("borrowed input was closed: %v", err)
	}

	result, err = runUnixJobHelper(t, "nonzero", unixJobCommand(t, "nonzero"))
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || !result.QuiescenceEstablished || result.ExitCode != 7 {
		t.Fatalf("nonzero command = (%+v, %v), want completed exit 7", result, err)
	}
}

func TestRunJobCommandUnixTransportsFileInputOnDescriptorThree(t *testing.T) {
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if _, err := input.WriteString("file-input-sentinel"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	request := unixJobCommand(t, "file-input")
	request.FileInput = input
	var stdout bytes.Buffer
	request.Stdout = &stdout
	result, err := runUnixJobHelper(t, "file-input", request)
	if err != nil || !result.QuiescenceEstablished || result.ExitCode != 0 {
		t.Fatalf("file-input command = (%+v, %v), want completed exit 0", result, err)
	}
	if stdout.String() != "file-input-sentinel" {
		t.Fatalf("stdout = %q, want file contents", stdout.String())
	}
	if _, err := input.Seek(0, io.SeekCurrent); err != nil {
		t.Fatalf("borrowed file input was closed: %v", err)
	}
}

func TestRunJobCommandRejectsBothInputTransportsBeforeLaunch(t *testing.T) {
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	request := unixJobCommand(t, "success")
	request.Input, request.FileInput = input, input
	result, err := RunJobCommand(context.Background(), request)
	if err == nil || !result.QuiescenceEstablished || !strings.Contains(err.Error(), "both stdin and file input") {
		t.Fatalf("RunJobCommand() = (%+v, %v), want prelaunch input conflict", result, err)
	}
}

func TestRunJobCommandUnixCancellationAndInheritedPipeAreBounded(t *testing.T) {
	request := unixJobCommand(t, "sleep")
	t.Setenv("GO_WANT_UNIX_JOB_COMMAND_HELPER", "1")
	t.Setenv("GO_UNIX_JOB_COMMAND_MODE", "sleep")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	result, err := RunJobCommand(ctx, request)
	if !errors.Is(err, context.DeadlineExceeded) || !result.QuiescenceEstablished {
		t.Fatalf("canceled command = (%+v, %v), want completed main process and deadline error", result, err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("canceled command did not return promptly")
	}

	request = unixJobCommand(t, "pipe-child")
	var output bytes.Buffer
	request.Stdout = &output
	started = time.Now()
	result, err = runUnixJobHelper(t, "pipe-child", request)
	if !result.QuiescenceEstablished {
		t.Fatalf("parent with inherited output pipe = (%+v, %v)", result, err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("inherited output pipe delayed return for %s", elapsed)
	}
	line, _, _ := strings.Cut(output.String(), "\n")
	var childProcess *os.Process
	if strings.HasPrefix(line, "child-pid=") {
		if pid, parseErr := strconv.Atoi(strings.TrimPrefix(line, "child-pid=")); parseErr == nil {
			childProcess, _ = os.FindProcess(pid)
			if childProcess != nil {
				t.Cleanup(func() { _ = childProcess.Kill() })
			}
		}
	}
	if !strings.HasPrefix(line, "child-pid=") || strings.TrimSuffix(output.String(), "\n") != line {
		t.Fatalf("child PID output = %q, want exactly one child-pid line", output.String())
	}
	if childProcess == nil {
		t.Fatalf("parse or find helper child from output %q", output.String())
	}
	if _, err := strconv.Atoi(strings.TrimPrefix(line, "child-pid=")); err != nil {
		t.Fatalf("parse helper child PID: %v", err)
	}
}

func TestRunJobCommandUnixRejectsRelativeExecutable(t *testing.T) {
	result, err := RunJobCommand(context.Background(), JobCommandRequest{Executable: "not-absolute"})
	if err == nil || result.QuiescenceEstablished || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("RunJobCommand() = (%+v, %v), want absolute path validation error", result, err)
	}
}

func TestRunJobCommandUnixRejectsMissingAndNonExecutablePaths(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	result, err := RunJobCommand(context.Background(), JobCommandRequest{Executable: missing})
	if err == nil || result.QuiescenceEstablished {
		t.Fatalf("missing executable = (%+v, %v), want start failure without established completion", result, err)
	}

	nonExecutable := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(nonExecutable, []byte("not executable"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err = RunJobCommand(context.Background(), JobCommandRequest{Executable: nonExecutable})
	if err == nil || result.QuiescenceEstablished {
		t.Fatalf("non-executable path = (%+v, %v), want start failure without established completion", result, err)
	}
}

func TestRunJobCommandUnixStagedLaunchFailureIsQuiescent(t *testing.T) {
	lease, acquired, err := TryPublicationStagingLeasePath(filepath.Join(t.TempDir(), "staging.lock"))
	if err != nil || !acquired {
		t.Fatalf("acquire staging lease = (%v, %v)", acquired, err)
	}
	defer func() { _ = lease.Close() }()
	missing := filepath.Join(t.TempDir(), "missing")
	result, err := RunJobCommand(context.Background(), JobCommandRequest{Executable: missing, StagingLease: lease})
	if err == nil || !result.QuiescenceEstablished {
		t.Fatalf("staged missing executable = (%+v, %v), want launch failure with proven quiescence", result, err)
	}

	executable, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err = RunJobCommand(ctx, JobCommandRequest{Executable: executable, StagingLease: lease})
	if !errors.Is(err, context.Canceled) || !result.QuiescenceEstablished {
		t.Fatalf("staged canceled-before-start command = (%+v, %v), want cancellation with proven quiescence", result, err)
	}
}

func TestRunJobCommandUnixCanceledBeforeStartDoesNotEstablishCompletion(t *testing.T) {
	request := unixJobCommand(t, "success")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := RunJobCommand(ctx, request)
	if !errors.Is(err, context.Canceled) || result.QuiescenceEstablished {
		t.Fatalf("canceled-before-start command = (%+v, %v), want cancellation without established completion", result, err)
	}
}

type unixFailingOutputWriter struct{ err error }

func (writer unixFailingOutputWriter) Write([]byte) (int, error) { return 0, writer.err }

func TestRunJobCommandUnixRetainsOutputWriterFailureAfterProcessExit(t *testing.T) {
	writerErr := errors.New("output writer failed")
	request := unixJobCommand(t, "output")
	request.Stdout = unixFailingOutputWriter{err: writerErr}
	result, err := runUnixJobHelper(t, "output", request)
	if !errors.Is(err, writerErr) || !result.QuiescenceEstablished || result.ExitCode != 0 {
		t.Fatalf("writer failure command = (%+v, %v), want completed exit 0 and writer error", result, err)
	}
}

func TestRunJobCommandUnixInheritsStagingLeaseAfterParentCloses(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "staging.lock")
	lease, acquired, err := TryPublicationStagingLeasePath(lockPath)
	if err != nil || !acquired {
		t.Fatalf("acquire staging lease = (%v, %v), want exclusive lease", acquired, err)
	}
	leaseClosed := false
	t.Cleanup(func() {
		if !leaseClosed {
			_ = lease.Close()
		}
	})

	ready := make(chan struct{})
	writer := &unixLeaseReadyWriter{ready: ready}
	releasePath := filepath.Join(t.TempDir(), "release-writer")
	t.Cleanup(func() { _ = os.WriteFile(releasePath, nil, 0o600) })
	request := unixJobCommand(t, "staging-lease")
	request.StagingLease = lease
	request.Stdout = writer
	t.Setenv("GO_WANT_UNIX_JOB_COMMAND_HELPER", "1")
	t.Setenv("GO_UNIX_JOB_COMMAND_MODE", "staging-lease")
	t.Setenv("GO_UNIX_JOB_COMMAND_RELEASE", releasePath)

	done := make(chan error, 1)
	go func() {
		_, err := RunJobCommand(context.Background(), request)
		done <- err
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("subprocess did not report an inherited staging lease")
	}

	if contender, acquired, err := TryPublicationStagingLeasePath(lockPath); err != nil || acquired {
		if contender != nil {
			_ = contender.Close()
		}
		t.Fatalf("lease while writer runs = (%v, %v), want conflict", acquired, err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	leaseClosed = true
	if contender, acquired, err := TryPublicationStagingLeasePath(lockPath); err != nil || acquired {
		if contender != nil {
			_ = contender.Close()
		}
		t.Fatalf("lease after parent close = (%v, %v), want subprocess-held conflict", acquired, err)
	}
	if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunJobCommand() error = %v", err)
	}

	final, acquired, err := TryPublicationStagingLeasePath(lockPath)
	if err != nil || !acquired {
		t.Fatalf("lease after writer exit = (%v, %v), want released lock", acquired, err)
	}
	if err := final.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunJobCommandUnixStagedDescendantKeepsQuiescenceUnknown(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "staging.lock")
	lease, acquired, err := TryPublicationStagingLeasePath(lockPath)
	if err != nil || !acquired {
		t.Fatalf("acquire staging lease = (%v, %v), want exclusive lease", acquired, err)
	}
	leaseOpen := true
	t.Cleanup(func() {
		if leaseOpen {
			_ = lease.Close()
		}
	})

	var output bytes.Buffer
	request := unixJobCommand(t, "pipe-child")
	request.StagingLease = lease
	request.Stdout = &output
	result, err := runUnixJobHelper(t, "pipe-child", request)
	if result.QuiescenceEstablished {
		t.Fatalf("staged descendant command = (%+v, %v), want unknown quiescence while inherited lease survives", result, err)
	}
	line, _, _ := strings.Cut(output.String(), "\n")
	pid, parseErr := strconv.Atoi(strings.TrimPrefix(line, "child-pid="))
	if !strings.HasPrefix(line, "child-pid=") || parseErr != nil {
		t.Fatalf("helper child output = %q, want child-pid line", output.String())
	}
	child, findErr := os.FindProcess(pid)
	if findErr != nil {
		t.Fatal(findErr)
	}
	t.Cleanup(func() { _ = child.Kill() })

	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	leaseOpen = false
	if contender, err := TryOpenPublicationStagingLease(lockPath); err != nil || contender != nil {
		if contender != nil {
			_ = contender.Close()
		}
		t.Fatalf("lease after parent close with live descendant = (%v, %v), want inherited conflict", contender, err)
	}

	_ = child.Kill()
	deadline := time.Now().Add(5 * time.Second)
	for {
		released, err := TryOpenPublicationStagingLease(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if released != nil {
			if err := released.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("staging lease was not released after descendant exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunJobCommandUnixPlacesStagingLeaseAfterFileInput(t *testing.T) {
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if _, err := input.WriteString("file-input-sentinel"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := TryPublicationStagingLeasePath(filepath.Join(t.TempDir(), "staging.lock"))
	if err != nil || !acquired {
		t.Fatalf("acquire staging lease = (%v, %v)", acquired, err)
	}
	defer func() { _ = lease.Close() }()

	request := unixJobCommand(t, "file-input-with-lease")
	request.FileInput = input
	request.StagingLease = lease
	var stdout bytes.Buffer
	request.Stdout = &stdout
	result, err := runUnixJobHelper(t, "file-input-with-lease", request)
	if err != nil || !result.QuiescenceEstablished || result.ExitCode != 0 {
		t.Fatalf("file-input-with-lease command = (%+v, %v)", result, err)
	}
	if stdout.String() != "file-input-sentinel" {
		t.Fatalf("stdout = %q, want file input on descriptor three", stdout.String())
	}
}

type unixLeaseReadyWriter struct {
	mu     sync.Mutex
	ready  chan struct{}
	signal sync.Once
	buffer bytes.Buffer
}

func (writer *unixLeaseReadyWriter) Write(data []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.buffer.Write(data)
	if strings.Contains(writer.buffer.String(), "lease-ready") {
		writer.signal.Do(func() { close(writer.ready) })
	}
	return len(data), nil
}
