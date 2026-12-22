package publication

import "github.com/ruckus/MusicEnreachment/backend/internal/coordination"

// Publication and provider projections use separate coordinators with the
// same cancellation and resource-ordering rules.
type Coordinator = coordination.Coordinator
type ResourceLock = coordination.ResourceLock
type LockMode = coordination.LockMode

const (
	Shared    = coordination.Shared
	Exclusive = coordination.Exclusive
)

func NewCoordinator() *Coordinator { return coordination.NewCoordinator() }
