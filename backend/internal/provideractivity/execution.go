package provideractivity

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Local execution phases are independent of provider HTTP phases. For example,
// artwork preparation can wait on a provider slot without implying all work
// in that phase is network I/O.
const (
	StageReadingState    Stage = "reading_state"
	StageScanningSource  Stage = "scanning_source"
	StageAnalyzingSource Stage = "analyzing_source"
	StagePreparingFile   Stage = "preparing_file"
	StageInstallingFile  Stage = "installing_file"
	StageCleaningUp      Stage = "cleaning_up"
	StageInstallingTool  Stage = "installing_tool"
	StageMovingTools     Stage = "moving_tools"
	StageMatching        Stage = "matching"
	StageDispatching     Stage = "dispatching"
	StagePreparingAssets Stage = "preparing_assets"
)

type executionScope struct{ stage Stage }

var executions sync.Map // map[Delivery]*atomic.Pointer[executionScope]

// ObserveExecution opens a local execution span. Its completion may only
// clear its own live stage, never another scope or a newer delivery.
func ObserveExecution(ctx context.Context, stage Stage) func(error) {
	delivery, ok := DeliveryFromContext(ctx)
	if !ok {
		return func(error) {}
	}
	value, ok := executions.Load(delivery)
	if !ok {
		return func(error) {}
	}
	execution := value.(*atomic.Pointer[executionScope])
	scope := &executionScope{stage: stage}
	prior := execution.Swap(scope)
	if prior == nil || prior.stage != stage {
		notifyChange()
	}
	started := time.Now()
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			if execution.CompareAndSwap(scope, nil) {
				notifyChange()
			}
			level := slog.LevelDebug
			if err != nil {
				level = slog.LevelInfo
			}
			logStageAt(ctx, level, delivery, stage, executionReason(err), started, 0)
		})
	}
}

func CurrentExecution(delivery Delivery) Stage {
	if state, ok := executions.Load(delivery); ok {
		if scope := state.(*atomic.Pointer[executionScope]).Load(); scope != nil {
			return scope.stage
		}
	}
	return ""
}

func executionReason(err error) string {
	var dbError interface{ SQLState() string }
	var pathError *os.PathError
	var networkError *net.OpError
	switch {
	case err == nil:
		return "stage_ended"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.As(err, &dbError):
		return "database_error"
	case errors.As(err, &pathError):
		return "filesystem_error"
	case errors.As(err, &networkError):
		return "network_error"
	default:
		return "reason_unknown"
	}
}
