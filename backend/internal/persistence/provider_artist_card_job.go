package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

type MusicBrainzArtistCardArgs struct {
	SourceID              uuid.UUID `json:"source_id" river:"unique"`
	ConfigurationIdentity string    `json:"configuration_identity" river:"unique"`
	ArtistMBID            string    `json:"artist_mbid" river:"unique"`
}

func (MusicBrainzArtistCardArgs) Kind() string { return "musicbrainz_artist_card_v1" }

func (MusicBrainzArtistCardArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue: MusicBrainzFetchQueue, MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}
}

func (repository *ProviderCacheRepository) EnqueueArtistCard(ctx context.Context, client RiverInserter, args MusicBrainzArtistCardArgs) error {
	if client == nil {
		return nil
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := client.InsertTx(ctx, tx.Tx, args, nil); err != nil {
			return fmt.Errorf("enqueue MusicBrainz artist card: %w", err)
		}
		return nil
	})
}
