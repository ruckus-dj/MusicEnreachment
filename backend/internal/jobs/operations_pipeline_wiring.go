package jobs

import (
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// WireOperationsPipeline connects the process-local change sources to the
// dashboard wake-up. PostgreSQL signals cover committed operation and River
// changes separately.
func WireOperationsPipeline(
	pipeline *service.OperationsPipeline,
	limits *QueueWorkerLimits,
	grouping *service.IncomingGroups,
) func() {
	limits.SetChangeObserver(pipeline.Notify)
	grouping.SetChangeObserver(pipeline.Notify)
	tools.SetHeavySubprocessObserver(pipeline.Notify)
	provideractivity.SetObserver(pipeline.Notify)
	return func() {
		tools.SetHeavySubprocessObserver(nil)
		provideractivity.SetObserver(nil)
	}
}
