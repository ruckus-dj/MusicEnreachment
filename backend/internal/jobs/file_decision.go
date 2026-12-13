package jobs

import (
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
)

// snoozeFileDelivery keeps the existing River instruction and preserves an
// explicit decision from the file action, if one was already made.
func snoozeFileDelivery(delay time.Duration, cause error) error {
	kind := filedecision.KindOf(cause)
	if kind == 0 {
		kind = filedecision.Wait
	}
	return filedecision.WithKind(snoozeDelivery(delay, cause), kind)
}
