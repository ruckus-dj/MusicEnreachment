package persistence

import (
	"context"
	"database/sql"
	"errors"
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

func enqueueArtistCardTx(ctx context.Context, tx bun.Tx, client RiverInserter, args MusicBrainzArtistCardArgs, recovering bool) error {
	if client == nil {
		return nil
	}
	if !recovering {
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			if errors.Is(err, ErrCatalogDisabled) {
				return nil
			}
			return err
		}
	}
	result, err := client.InsertTx(ctx, tx.Tx, args, nil)
	if err != nil {
		return fmt.Errorf("enqueue MusicBrainz artist card: %w", err)
	}
	if result == nil || result.Job == nil || result.Job.ID < 1 {
		return errors.New("enqueue MusicBrainz artist card: River job identity is missing")
	}
	// A new request may reuse a live delivery, but a final attempt already
	// in flight cannot consume the new request if it fails.
	renew := duplicatesFinalProviderAttempt(result)
	if _, err := tx.ExecContext(ctx, `INSERT INTO provider_artist_card_delivery
		(river_job_id,provider_source_id,configuration_identity,artist_mbid,renew_on_failure)
		VALUES (?,?,?,?,?) ON CONFLICT (river_job_id) DO UPDATE
		SET renew_on_failure=provider_artist_card_delivery.renew_on_failure OR EXCLUDED.renew_on_failure`,
		result.Job.ID, args.SourceID, args.ConfigurationIdentity, args.ArtistMBID, renew); err != nil {
		return fmt.Errorf("remember MusicBrainz artist card delivery: %w", err)
	}
	return nil
}

func duplicatesFinalProviderAttempt(result *rivertype.JobInsertResult) bool {
	return result.UniqueSkippedAsDuplicate && result.Job.State == rivertype.JobStateRunning &&
		result.Job.Attempt >= result.Job.MaxAttempts
}

// RecoverProviderArtistCardDeliveries repairs a missing River row or settles a
// terminal delivery. jobID=0 catches up admitted work after a reconnect.
func (repository *ProviderCacheRepository) RecoverProviderArtistCardDeliveries(ctx context.Context, client RiverInserter, jobID int64) error {
	const page = 128
	var cursor int64
	for {
		var ids []int64
		query := repository.db.NewSelect().TableExpr("provider_artist_card_delivery AS delivery").
			ColumnExpr("delivery.river_job_id").
			Join("LEFT JOIN river_job AS job ON job.id=delivery.river_job_id").
			Where("delivery.river_job_id>?", cursor).
			Where("(job.id IS NULL OR job.state IN ('cancelled','completed','discarded'))").
			OrderExpr("delivery.river_job_id").Limit(page)
		if jobID != 0 {
			query.Where("delivery.river_job_id=?", jobID)
		}
		if err := query.Scan(ctx, &ids); err != nil {
			return fmt.Errorf("find unresolved MusicBrainz artist card deliveries: %w", err)
		}
		for _, id := range ids {
			if err := repository.recoverProviderArtistCardDelivery(ctx, client, id); err != nil {
				return fmt.Errorf("recover MusicBrainz artist card delivery %d: %w", id, err)
			}
		}
		if len(ids) < page {
			return nil
		}
		cursor = ids[len(ids)-1]
	}
}

func (repository *ProviderCacheRepository) recoverProviderArtistCardDelivery(ctx context.Context, client RiverInserter, id int64) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return err
		}
		var args MusicBrainzArtistCardArgs
		var state sql.NullString
		var renew, current bool
		err := tx.NewRaw(`SELECT delivery.provider_source_id, delivery.configuration_identity, delivery.artist_mbid,
			job.state, delivery.renew_on_failure, EXISTS (SELECT 1 FROM app_setting
				WHERE setting_name='musicbrainz_config_identity' AND setting_value=delivery.configuration_identity)
			FROM provider_artist_card_delivery delivery
			LEFT JOIN river_job job ON job.id=delivery.river_job_id
			WHERE delivery.river_job_id=? FOR UPDATE OF delivery`, id).
			Scan(ctx, &args.SourceID, &args.ConfigurationIdentity, &args.ArtistMBID, &state, &renew, &current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch state.String {
		case "", "completed", "cancelled", "discarded":
		default:
			return nil
		}
		if current && (!state.Valid || renew && state.String != "completed") {
			if client == nil {
				return errors.New("restore MusicBrainz artist card: River client is required")
			}
			// A missing job was already admitted. Restore it even while
			// claims are paused, but defer new attempts for failed jobs.
			if state.Valid {
				if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
					if errors.Is(err, ErrCatalogDisabled) {
						return nil
					}
					return err
				}
			}
			if err := enqueueArtistCardTx(ctx, tx, client, args, true); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM provider_artist_card_delivery WHERE river_job_id=?`, id)
		return err
	})
}
