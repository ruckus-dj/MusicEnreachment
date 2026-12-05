package jobs

import (
	"context"

	"github.com/google/uuid"
)

type musicBrainzTTLTerminalRepository interface {
	RecoverTerminalMusicBrainzTTL(context.Context, *int64) ([]uuid.UUID, error)
}

type musicBrainzTTLTerminalNotifier interface {
	Notify(uuid.UUID)
}

// RecoverTerminalMusicBrainzTTL notifies subscribers even when a later
// candidate fails after earlier recovery transactions have committed.
func RecoverTerminalMusicBrainzTTL(ctx context.Context, repository musicBrainzTTLTerminalRepository, operations musicBrainzTTLTerminalNotifier, jobID *int64) error {
	ids, err := repository.RecoverTerminalMusicBrainzTTL(ctx, jobID)
	for _, id := range ids {
		operations.Notify(id)
	}
	return err
}
