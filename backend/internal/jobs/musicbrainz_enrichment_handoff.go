package jobs

import (
	"context"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// MusicBrainzEnrichmentHandoff coalesces committed outbox and terminal wakes.
// The transactional dispatcher emits its own wake when it advances and more
// eligible work remains.
type MusicBrainzEnrichmentHandoff struct {
	wake chan struct{}
}

func NewMusicBrainzEnrichmentHandoff() *MusicBrainzEnrichmentHandoff {
	return &MusicBrainzEnrichmentHandoff{wake: make(chan struct{}, 1)}
}

func (handoff *MusicBrainzEnrichmentHandoff) Wake() {
	signalIncomingMatching(handoff.wake)
}

func (handoff *MusicBrainzEnrichmentHandoff) Run(ctx context.Context, config *pgx.ConnConfig, dispatch func(context.Context) error, logger *slog.Logger) {
	var workers sync.WaitGroup
	workers.Go(func() {
		for ctx.Err() == nil {
			err := listenHandoffChannel(ctx, config, persistence.MusicBrainzEnrichmentWakeChannel, "musicbrainz enrichment", handoff.Wake, logger)
			if ctx.Err() != nil {
				return
			}
			logger.WarnContext(ctx, "listen for MusicBrainz enrichment handoff", "error", err)
			waitForMatchingHandoffRetry(ctx)
		}
	})
	workers.Go(func() {
		handoff.runDispatch(ctx, dispatch, logger)
	})
	workers.Wait()
}

func (handoff *MusicBrainzEnrichmentHandoff) runDispatch(ctx context.Context, dispatch func(context.Context) error, logger *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-handoff.wake:
		}
		for ctx.Err() == nil {
			err := dispatch(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.WarnContext(ctx, "dispatch MusicBrainz enrichment handoff", "error", err)
				waitForMatchingHandoffRetry(ctx)
				continue
			}
			break
		}
	}
}
