package jobs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

// Both insertion and execution require a registered decoder. Preserve the
// actual kind (including TTL aliases) and its InsertOpts across handoffs.
func musicBrainzDeliveryArgs(kind string) river.JobArgs {
	switch kind {
	case (service.ProviderFetchOperationArgs{}).Kind():
		return &service.ProviderFetchOperationArgs{}
	case persistence.MusicBrainzTTLBackgroundJobKind:
		return &service.MusicBrainzTTLBackgroundArgs{}
	case (service.MatchingEvaluationOperationArgs{}).Kind():
		return &service.MatchingEvaluationOperationArgs{}
	case (persistence.FallbackArtistCatalogArgs{}).Kind():
		return &persistence.FallbackArtistCatalogArgs{}
	case persistence.MatchingLocalRecheckFetchJobKind:
		return &persistence.MatchingLocalRecheckFetchArgs{}
	case (persistence.GenreCatalogRefreshArgs{}).Kind():
		return &persistence.GenreCatalogRefreshArgs{}
	case (persistence.MusicBrainzGroupArgs{}).Kind():
		return &persistence.MusicBrainzGroupArgs{}
	case (persistence.MusicBrainzArtistCardArgs{}).Kind():
		return &persistence.MusicBrainzArtistCardArgs{}
	case (persistence.MusicBrainzCatalogEntityArgs{}).Kind():
		return &persistence.MusicBrainzCatalogEntityArgs{}
	case (persistence.PublishedSearchArgs{}).Kind():
		return &persistence.PublishedSearchArgs{}
	default:
		return nil
	}
}

func WithMusicBrainzDelivery(ctx context.Context, db *bun.DB, client persistence.RiverInserter, job *rivertype.JobRow) (context.Context, error) {
	ctx = musicbrainz.WithBackgroundDelivery(ctx)
	if job.Queue != persistence.MusicBrainzFetchQueue {
		return persistence.WithMediaDelivery(ctx, db, client, job)
	}
	args := musicBrainzDeliveryArgs(job.Kind)
	if args == nil || job.AttemptedAt == nil || job.ID < 1 || job.Attempt < 1 || json.Unmarshal(job.EncodedArgs, args) != nil {
		return ctx, persistence.ErrMusicBrainzDeliveryJournal
	}
	if published, ok := args.(*persistence.PublishedSearchArgs); ok && published.Code != "musicbrainz" {
		return ctx, persistence.ErrMusicBrainzDeliveryJournal
	}
	if err := persistence.AdmitMusicBrainzDelivery(ctx, db, job); err != nil {
		return ctx, err
	}
	stamp := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt}
	ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	return persistence.MusicBrainzDeliveryContext(ctx, db, client, job, args), nil
}

func musicBrainzDeliveryMiddleware(db *bun.DB, client func() persistence.RiverInserter) river.WorkerMiddlewareFunc {
	return func(ctx context.Context, job *rivertype.JobRow, work func(context.Context) error) error {
		ctx, err := WithMusicBrainzDelivery(ctx, db, client(), job)
		if errors.Is(err, musicbrainz.ErrDeliveryDeferred) || errors.Is(err, persistence.ErrMediaHandoff) {
			return nil
		}
		if err != nil {
			return err
		}
		err = work(ctx)
		if musicbrainz.DeliveryDeferred(ctx) || persistence.MediaTransferred(ctx) {
			return nil
		}
		if err == nil {
			err = persistence.FinishMediaDelivery(ctx)
			if err == nil {
				return nil
			}
		}
		var snooze *river.JobSnoozeError
		var cancelled *river.JobCancelError
		if !errors.As(err, &snooze) && !errors.As(err, &cancelled) {
			if saveErr := persistence.FailMediaDelivery(ctx); saveErr != nil {
				return errors.Join(err, persistence.ErrMediaStorage, saveErr)
			}
		}
		return err
	}
}
