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

// Preserve the actual kind, including the TTL alias, and its River uniqueness
// policy. Other queues (especially AcoustID's provider_fetch_v1) are untouched.
func WithMusicBrainzDelivery(ctx context.Context, db *bun.DB, client persistence.RiverInserter, job *rivertype.JobRow) (context.Context, error) {
	if job.Queue != persistence.MusicBrainzFetchQueue {
		return ctx, nil
	}
	var args river.JobArgs
	switch job.Kind {
	case (service.ProviderFetchOperationArgs{}).Kind():
		args = &service.ProviderFetchOperationArgs{}
	case persistence.MusicBrainzTTLBackgroundJobKind:
		args = &service.MusicBrainzTTLBackgroundArgs{}
	case (service.MatchingEvaluationOperationArgs{}).Kind():
		args = &service.MatchingEvaluationOperationArgs{}
	case (persistence.FallbackArtistCatalogArgs{}).Kind():
		args = &persistence.FallbackArtistCatalogArgs{}
	case persistence.MatchingLocalRecheckFetchJobKind:
		args = &persistence.MatchingLocalRecheckFetchArgs{}
	case (persistence.GenreCatalogRefreshArgs{}).Kind():
		args = &persistence.GenreCatalogRefreshArgs{}
	case (persistence.MusicBrainzGroupArgs{}).Kind():
		args = &persistence.MusicBrainzGroupArgs{}
	case (persistence.MusicBrainzArtistCardArgs{}).Kind():
		args = &persistence.MusicBrainzArtistCardArgs{}
	case (persistence.MusicBrainzCatalogEntityArgs{}).Kind():
		args = &persistence.MusicBrainzCatalogEntityArgs{}
	default:
		return ctx, nil
	}
	if job.AttemptedAt == nil || job.ID < 1 || job.Attempt < 1 || json.Unmarshal(job.EncodedArgs, args) != nil {
		return ctx, persistence.ErrMusicBrainzDeliveryJournal
	}
	if err := persistence.AdmitMusicBrainzDelivery(ctx, db, job); err != nil {
		return ctx, err
	}
	stamp := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt}
	ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	executor := persistence.NewMusicBrainzDelivery(db, client, job, args)
	return musicbrainz.WithDelivery(ctx, executor, musicbrainz.DeliveryOptions{Scope: job.Kind}), nil
}

func musicBrainzDeliveryMiddleware(db *bun.DB, client func() persistence.RiverInserter) river.WorkerMiddlewareFunc {
	return func(ctx context.Context, job *rivertype.JobRow, work func(context.Context) error) error {
		ctx, err := WithMusicBrainzDelivery(ctx, db, client(), job)
		if errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
			return nil
		}
		if err != nil {
			return err
		}
		err = work(ctx)
		if musicbrainz.DeliveryDeferred(ctx) {
			return nil
		}
		return err
	}
}
