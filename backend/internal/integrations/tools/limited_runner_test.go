package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func buildLimiterHelper(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "limiterhelper")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, "./testdata/limiterhelper")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("build limiter helper: %v", err)
	}
	return binary
}

func waitForLimiterHelperReady(t *testing.T, directory, identity string) {
	t.Helper()
	path := filepath.Join(directory, identity+".ready")
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat limiter helper %s readiness: %v", identity, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("limiter helper %s did not start", identity)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func assertLimiterHelperNotStarted(t *testing.T, directory, identity string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(directory, identity+".ready")); err == nil {
		t.Fatalf("limiter helper %s ran concurrently with another tool", identity)
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat limiter helper %s readiness: %v", identity, err)
	}
}

func waitForLimiterWaiters(t *testing.T, runner *LimitedRunner, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if got := runner.Waiting(); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner waiting = %d, want %d", runner.Waiting(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func awaitLimitedTool(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("limited tool did not stop")
		return nil
	}
}

func TestLimitedRunnerSetLimitIsRuntimeResizable(t *testing.T) {
	runner := NewLimitedRunner(2)
	runner.SetLimit(5)
	if got := runner.Limit(); got != 5 {
		t.Fatalf("limit after raising = %d, want 5", got)
	}
	runner.SetLimit(0)
	if got := runner.Limit(); got != 1 {
		t.Fatalf("limit after lowering below one = %d, want 1", got)
	}
}

// TestLimitedRunnerReleasesAfterToolOutcomes pins that every tool path returns
// its slot after a failed launch, a successful run, and a failed wait.
func TestLimitedRunnerReleasesAfterToolOutcomes(t *testing.T) {
	runner := NewLimitedRunner(1)
	missing := filepath.Join(t.TempDir(), "missing-tool")

	probe, err := NewFFProbe(missing)
	if err != nil {
		t.Fatalf("NewFFProbe: %v", err)
	}
	probe.runner = runner
	probe.technical = func(context.Context, string, []string) (technicalProcess, error) {
		return nil, errors.New("launch failed")
	}
	useFileTechnicalStarter(probe)
	if _, err := probe.ProbeTechnicalFile(context.Background(), newBorrowedFixture(t)); err == nil {
		t.Fatal("ffprobe launch failure was ignored")
	}
	if got := runner.InUse(); got != 0 {
		t.Fatalf("in use after ffprobe launch failure = %d, want 0", got)
	}
	probe.technical = fixedTechnicalStarter(fakeTechnicalProcessFor(validTechnicalJSON, ""))
	if _, err := probe.ProbeTechnicalFile(context.Background(), newBorrowedFixture(t)); err != nil {
		t.Fatalf("successful ffprobe: %v", err)
	}
	if got := runner.InUse(); got != 0 {
		t.Fatalf("in use after ffprobe exit = %d, want 0", got)
	}

	fingerprinter, err := NewFPCalc(missing)
	if err != nil {
		t.Fatalf("NewFPCalc: %v", err)
	}
	fingerprinter.runner = runner
	fingerprinter.start = func(context.Context, string, []string) (fpcalcProcess, error) {
		return nil, errors.New("launch failed")
	}
	source := filepath.Join(t.TempDir(), "source.wav")
	if _, err := fingerprinter.Fingerprint(context.Background(), source); err == nil {
		t.Fatal("fpcalc launch failure was ignored")
	}
	if got := runner.InUse(); got != 0 {
		t.Fatalf("in use after fpcalc launch failure = %d, want 0", got)
	}
	fingerprinter.start = func(context.Context, string, []string) (fpcalcProcess, error) {
		return &fakeFPCalcProcess{stdout: `{"duration":1,"fingerprint":"` + upstreamFingerprint + `"}`}, nil
	}
	if _, err := fingerprinter.Fingerprint(context.Background(), source); err != nil {
		t.Fatalf("successful fpcalc: %v", err)
	}
	if got := runner.InUse(); got != 0 {
		t.Fatalf("in use after fpcalc exit = %d, want 0", got)
	}

	if _, err := runJobCommand(context.Background(), JobCommandRequest{Executable: missing}, runner); err == nil {
		t.Fatal("job command launch failure was ignored")
	}
	if got := runner.InUse(); got != 0 {
		t.Fatalf("in use after job command failure = %d, want 0", got)
	}
}

// TestLimitedRunnerSharesBudgetAcrossTools proves that ffprobe, fpcalc and a
// job command use one process-wide admission budget. Each tool is a real local
// helper that announces itself and then blocks until the test cancels it.
func TestLimitedRunnerSharesBudgetAcrossTools(t *testing.T) {
	helper := buildLimiterHelper(t)
	directory := t.TempDir()
	t.Setenv("MELOTROVE_LIMITER_HELPER_DIR", directory)
	runner := NewLimitedRunner(1)

	probe, err := NewFFProbe(helper)
	if err != nil {
		t.Fatalf("NewFFProbe: %v", err)
	}
	probe.runner = runner
	fingerprinter, err := NewFPCalc(helper)
	if err != nil {
		t.Fatalf("NewFPCalc: %v", err)
	}
	fingerprinter.runner = runner
	if got := runner.Limit(); got != 1 {
		t.Fatalf("limit = %d, want 1", got)
	}
	fixture := newBorrowedFixture(t)

	probeContext, cancelProbe := context.WithCancel(context.Background())
	defer cancelProbe()
	probeDone := make(chan error, 1)
	go func() {
		_, err := probe.ProbeTechnicalFile(probeContext, fixture)
		probeDone <- err
	}()
	waitForLimiterHelperReady(t, directory, "ffprobe")
	if got := runner.InUse(); got != 1 {
		t.Fatalf("in use after ffprobe started = %d, want 1", got)
	}

	fingerprintContext, cancelFingerprint := context.WithCancel(context.Background())
	defer cancelFingerprint()
	fingerprintDone := make(chan error, 1)
	go func() {
		_, err := fingerprinter.Fingerprint(fingerprintContext, filepath.Join(directory, "source.wav"))
		fingerprintDone <- err
	}()
	waitForLimiterWaiters(t, runner, 1)
	assertLimiterHelperNotStarted(t, directory, "fpcalc")

	jobContext, cancelJob := context.WithCancel(context.Background())
	defer cancelJob()
	jobDone := make(chan error, 1)
	go func() {
		result, err := runJobCommand(jobContext, JobCommandRequest{
			Executable: helper,
			Args:       []string{"--limiter-identity=job"},
		}, runner)
		if err == nil && !result.QuiescenceEstablished {
			err = errors.New("job command did not establish quiescence")
		}
		jobDone <- err
	}()
	waitForLimiterWaiters(t, runner, 2)
	assertLimiterHelperNotStarted(t, directory, "job")

	runner.SetLimit(2)
	waitForLimiterHelperReady(t, directory, "fpcalc")
	runner.SetLimit(1)
	if got := runner.InUse(); got != 2 {
		t.Fatalf("in use after lowering the limit = %d, want both started subprocesses", got)
	}
	assertLimiterHelperNotStarted(t, directory, "job")

	cancelProbe()
	if err := awaitLimitedTool(t, probeDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("ffprobe cancellation error = %v, want %v", err, context.Canceled)
	}
	if got := runner.InUse(); got != 1 {
		t.Fatalf("in use after ffprobe stopped = %d, want 1", got)
	}
	assertLimiterHelperNotStarted(t, directory, "job")

	cancelFingerprint()
	if err := awaitLimitedTool(t, fingerprintDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("fpcalc cancellation error = %v, want %v", err, context.Canceled)
	}
	waitForLimiterHelperReady(t, directory, "job")
	if got := runner.InUse(); got != 1 {
		t.Fatalf("in use after fpcalc stopped = %d, want 1", got)
	}

	cancelJob()
	if err := awaitLimitedTool(t, jobDone); err == nil {
		t.Fatal("canceled job command returned no error")
	}
	if got := runner.InUse(); got != 0 {
		t.Fatalf("in use after all tools stopped = %d, want 0", got)
	}
	if got := runner.Waiting(); got != 0 {
		t.Fatalf("waiting after all tools stopped = %d, want 0", got)
	}
}

func TestLimitedRunnerNotifiesUsageChanges(t *testing.T) {
	runner := NewLimitedRunner(1)
	var count atomic.Int32
	runner.SetObserver(func() { count.Add(1) })

	release, err := runner.acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("observer calls after acquire = %d, want 1", got)
	}
	release()
	release()
	if got := count.Load(); got != 2 {
		t.Fatalf("observer calls after one release = %d, want 2", got)
	}
	runner.SetLimit(2)
	if got := count.Load(); got != 3 {
		t.Fatalf("observer calls after limit change = %d, want 3", got)
	}
	if busy, limit := HeavySubprocessUsage(); limit < 1 || busy < 0 {
		t.Fatalf("heavy subprocess usage = %d/%d", busy, limit)
	}
}
