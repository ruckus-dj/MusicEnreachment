package jobs

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
)

func TestRiverTerminalWakeSelection(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, kind string
		state      rivertype.JobState
		tags       []string
		deleted    bool
		want       bool
	}{
		{name: "owned completion", kind: "scan_source_v1", state: rivertype.JobStateCompleted, want: true},
		{name: "retry is not terminal", kind: "scan_source_v1", state: rivertype.JobStateRetryable},
		{name: "unowned completion", kind: "unknown", state: rivertype.JobStateCompleted},
		{name: "tagged installer", kind: "unknown", state: rivertype.JobStateCancelled, tags: []string{"melotrove-tool-installation"}, want: true},
		{name: "successful root wake", kind: "source_analysis_root_wake_v1", state: rivertype.JobStateCompleted},
		{name: "failed root wake", kind: "source_analysis_root_wake_v1", state: rivertype.JobStateDiscarded, want: true},
		{name: "lost root wake", kind: "source_analysis_root_wake_v1", state: rivertype.JobStateScheduled, deleted: true, want: true},
		{name: "lost maintenance delivery", kind: "delete_library_v1", state: rivertype.JobStateAvailable, deleted: true, want: true},
		{name: "pruned terminal delivery", kind: "scan_source_v1", state: rivertype.JobStateDiscarded, deleted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job := &rivertype.JobRow{ID: 42, Kind: tt.kind, State: tt.state, Tags: tt.tags}
			var wakes riverChangeWakes
			if tt.deleted {
				wakes.deleted(job)
			} else {
				wakes.changed(job)
			}
			var want []int64
			if tt.want {
				want = []int64{job.ID}
			}
			if !slices.Equal(wakes.terminal, want) {
				t.Fatalf("terminal wakes = %v, want %v", wakes.terminal, want)
			}
		})
	}
}

func TestRiverWakeErrorDoesNotRetryCommittedWrite(t *testing.T) {
	t.Parallel()
	failure := errors.New("notify unavailable")
	for _, tt := range []struct {
		name string
		tx   bool
		want error
	}{
		{name: "transactional write", tx: true, want: failure},
		{name: "already committed write"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			executor := &wakeErrorExecutor{err: failure}
			e := &riverChangeExecutor{Executor: executor, transactional: tt.tx}
			job, err := e.JobRetry(t.Context(), &riverdriver.JobRetryParams{ID: 1})
			if job == nil || job.ID != 1 || !errors.Is(err, tt.want) || executor.calls != 1 {
				t.Fatalf("retry job = %v, err = %v (want %v), wakes = %d", job, err, tt.want, executor.calls)
			}
		})
	}
}

type wakeErrorExecutor struct {
	riverdriver.Executor
	err   error
	calls int
}

func (e *wakeErrorExecutor) JobRetry(context.Context, *riverdriver.JobRetryParams) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{ID: 1, State: rivertype.JobStateAvailable}, nil
}

func (e *wakeErrorExecutor) Exec(context.Context, string, ...any) error {
	e.calls++
	return e.err
}
