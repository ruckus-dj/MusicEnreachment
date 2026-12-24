package tools

import (
	"context"
	"fmt"
	"os"
)

type fileTechnicalStarter func(context.Context, string, []string, *os.File) (technicalProcess, error)

func (p *FFProbe) runFileTechnical(parent context.Context, handle *os.File, args []string) ([]byte, error) {
	return p.runTechnical(parent, args, func(ctx context.Context, executable string, args []string) (technicalProcess, error) {
		return p.fileTech(ctx, executable, args, handle)
	})
}

func (p *FFProbe) runTechnical(parent context.Context, args []string, start technicalStarter) ([]byte, error) {
	release, err := p.runner.acquire(parent)
	if err != nil {
		return nil, fmt.Errorf("ffprobe did not start: %w", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(parent, p.timeout)
	defer cancel()
	process, err := start(ctx, p.executable, args)
	if err != nil {
		return nil, fmt.Errorf("start ffprobe: %w", err)
	}
	stdout, err := process.stdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("read ffprobe output: %w", err)
	}
	stderr, err := process.stderrPipe()
	if err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("read ffprobe output: %w", err)
	}
	if err := process.start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("start ffprobe: %w", err)
	}
	stdoutResult := make(chan boundedRead, 1)
	stderrResult := make(chan boundedRead, 1)
	go func() { stdoutResult <- readBounded(stdout, maxProbeOutputBytes) }()
	go func() { stderrResult <- readBounded(stderr, maxProbeStderrBytes) }()
	var out, diagnostics boundedRead
	for received := 0; received < 2; received++ {
		select {
		case out = <-stdoutResult:
		case diagnostics = <-stderrResult:
		case <-ctx.Done():
			return nil, stopTechnicalProcess(process, stdout, stderr, fmt.Errorf("ffprobe did not finish: %w", ctx.Err()))
		}
		if out.overflow {
			return nil, stopTechnicalProcess(process, stdout, stderr, fmt.Errorf("ffprobe stdout exceeded %d bytes", maxProbeOutputBytes))
		}
		if diagnostics.overflow {
			return nil, stopTechnicalProcess(process, stdout, stderr, fmt.Errorf("ffprobe stderr exceeded %d bytes", maxProbeStderrBytes))
		}
	}
	if out.err != nil {
		return nil, stopTechnicalProcess(process, stdout, stderr, fmt.Errorf("read ffprobe output: %w", out.err))
	}
	if diagnostics.err != nil {
		return nil, stopTechnicalProcess(process, stdout, stderr, fmt.Errorf("read ffprobe output: %w", diagnostics.err))
	}
	if err := process.wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("ffprobe did not finish: %w", ctxErr)
		}
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}
	return out.data, nil
}

func technicalFileArguments() []string {
	return []string{"-v", "error", "-protocol_whitelist", "fd", "-fd", fileTransportDescriptor(), "-show_format", "-show_streams", "-of", "json", "fd:"}
}
