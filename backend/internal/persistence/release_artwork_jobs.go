package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

// LibraryReleaseCoversQueue carries exact-edition artwork deliveries, including
// front-only cache requests. The shared CAA transport controls wire concurrency.
const LibraryReleaseCoversQueue = "library-release-covers"

// LibraryEditionArtworkArgs names the exact provider edition. Only an explicit
// gallery retry is scoped further to the local release that authorized it and
// the ordered, admitted image epochs.
type LibraryEditionArtworkArgs struct {
	ReleaseMBID           string                      `json:"release_mbid"`
	FrontOnly             bool                        `json:"front_only,omitempty"` // Cache provider evidence without selecting or applying it.
	GalleryRetry          []ReleaseArtworkRetryTarget `json:"gallery_retry,omitempty"`
	GalleryRetryReleaseID *uuid.UUID                  `json:"gallery_retry_release_id,omitempty"`
}

func (LibraryEditionArtworkArgs) Kind() string { return "library_edition_artwork_v1" }

// ReleaseArtworkInsertOpts is the one cover-job admission policy. Active work
// for the same exact MBID is reused so a publication request can only raise its
// priority and never replace its identity or retry schedule.
func ReleaseArtworkInsertOpts(priority int) *river.InsertOpts {
	return &river.InsertOpts{
		Queue: LibraryReleaseCoversQueue, MaxAttempts: 5, Priority: priority,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRetryable,
				rivertype.JobStateRunning,
				rivertype.JobStateScheduled,
			},
		},
	}
}

// EnqueueReleaseArtwork inserts or reuses the unfinished delivery. Promoting a
// duplicate in the same transaction keeps its identity and retry schedule.
func (repository *LibraryRepository) EnqueueReleaseArtwork(ctx context.Context, client RiverInserter, args river.JobArgs, opts *river.InsertOpts) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := insertReleaseArtworkJobTx(ctx, tx, client, args, opts)
		return err
	})
}

// insertReleaseArtworkJobTx is shared by the background sweep and the automatic
// album handoff so both paths reuse and promote the same unfinished job.
func insertReleaseArtworkJobTx(ctx context.Context, tx bun.Tx, client RiverInserter, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	var predecessor, active int64
	var previous string
	edition, isEdition := args.(LibraryEditionArtworkArgs)
	if isEdition && edition.GalleryRetry == nil {
		if joined, err := joinMediaDemand(ctx, tx, args, opts.Priority); err != nil || joined {
			return nil, err
		}
	}
	var retryScope *string
	var retryOwner *string
	if (edition.GalleryRetry == nil) != (edition.GalleryRetryReleaseID == nil) {
		return nil, ErrReleaseArtworkRetryInvalid
	}
	if edition.GalleryRetry != nil {
		if edition.FrontOnly || *edition.GalleryRetryReleaseID == uuid.Nil || !validReleaseArtworkRetryTargets(edition.GalleryRetry, true) {
			return nil, ErrReleaseArtworkRetryInvalid
		}
		encoded, err := json.Marshal(edition.GalleryRetry)
		if err != nil {
			return nil, fmt.Errorf("encode release artwork retry scope: %w", err)
		}
		scope := string(encoded)
		retryScope = &scope
		owner := edition.GalleryRetryReleaseID.String()
		retryOwner = &owner
	}
	if isEdition && !edition.FrontOnly {
		var wake *time.Time
		var priority int
		// Observe the exact retry scope once. River's unique insertion must
		// return the active delivery we saw; otherwise restart admission so
		// that a newly terminal predecessor cannot lose its continuation.
		err := tx.NewRaw(`WITH candidates AS (
			SELECT d.river_job_id, d.next_wake_at, d.priority, to_jsonb(d) AS previous,
				j.state NOT IN ('cancelled','completed','discarded') AS active,
				j.id IS NULL OR (j.state IN ('cancelled','completed','discarded') AND d.continuation_owed
					AND d.committed_attempted_at IS NOT DISTINCT FROM j.attempted_at) AS reusable
			FROM library_artwork_delivery d
			LEFT JOIN river_job j ON j.id=d.river_job_id
			WHERE d.job_kind='library_edition_artwork_v1' AND d.job_args->>'release_mbid'=?
				AND d.mb_checkpoint IS NULL
				AND COALESCE(d.job_args->>'front_only', 'false')='false'
				AND (d.job_args->'gallery_retry') IS NOT DISTINCT FROM ?::jsonb
				AND (d.job_args->>'gallery_retry_release_id') IS NOT DISTINCT FROM ?
		)
		SELECT COALESCE(live.id,0),COALESCE(prev.river_job_id,0),prev.next_wake_at,COALESCE(prev.priority,0),
			COALESCE(prev.previous::text,'')
		FROM (SELECT max(river_job_id) AS id FROM candidates WHERE active) live
		LEFT JOIN (SELECT * FROM candidates WHERE reusable ORDER BY river_job_id DESC LIMIT 1) prev ON true`,
			edition.ReleaseMBID, retryScope, retryOwner).Scan(ctx, &active, &predecessor, &wake, &priority, &previous)
		if err != nil {
			return nil, fmt.Errorf("find previous release artwork delivery: %w", err)
		}
		if predecessor != 0 {
			replacement := *opts
			if wake != nil && wake.After(replacement.ScheduledAt) {
				replacement.ScheduledAt = *wake
			}
			if replacement.Priority == 0 || priority < replacement.Priority {
				replacement.Priority = priority
			}
			opts = &replacement
		}
	}
	result, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return nil, fmt.Errorf("insert release artwork job: %w", err)
	}
	if result == nil || result.Job == nil {
		return nil, fmt.Errorf("insert release artwork job: River job identity is missing")
	}
	if active != 0 && active != result.Job.ID {
		return nil, fmt.Errorf("release artwork delivery changed: %w", errMusicBrainzMergeStale)
	}
	if err := rememberLibraryArtworkDelivery(ctx, tx, args, opts.Priority, result); err != nil {
		return nil, err
	}
	if predecessor > 0 && predecessor != result.Job.ID {
		err := moveReleaseArtworkContinuation(ctx, tx, predecessor, result.Job.ID, previous)
		if err != nil {
			return nil, fmt.Errorf("move release artwork continuation: %w", err)
		}
	}
	if retryScope != nil {
		if err := seedReleaseArtworkRetryScope(ctx, tx, result.Job.ID); err != nil {
			return nil, fmt.Errorf("seed release artwork retry scope: %w", err)
		}
	}
	if !result.UniqueSkippedAsDuplicate || result.Job.Priority <= opts.Priority {
		return result, nil
	}
	// River's public update API does not expose priority. Change only that
	// field on the exact unfinished row returned by the unique insertion.
	if _, err = tx.ExecContext(ctx, `UPDATE river_job SET priority=?
		WHERE id=? AND kind=? AND queue=? AND priority>?
			AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')`,
		opts.Priority, result.Job.ID, args.Kind(), opts.Queue, opts.Priority); err != nil {
		return nil, fmt.Errorf("promote release artwork job: %w", err)
	}
	return result, nil
}

func moveReleaseArtworkContinuation(ctx context.Context, tx bun.Tx, from, to int64, previous string) error {
	// If existing unfinished work was returned by River, preserve any
	// continuation it already started rather than overwrite newer evidence.
	if _, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery next
		SET gallery_image_ids=prev.gallery_image_ids, gallery_cursor=prev.gallery_cursor,
		    front_attempted=next.front_attempted OR prev.front_attempted,
		    front_prepared=next.front_prepared OR prev.front_prepared,
		    continuation_owed=prev.continuation_owed, next_wake_at=prev.next_wake_at
		FROM library_artwork_delivery prev WHERE prev.river_job_id=? AND next.river_job_id=?
		    AND next.job_kind=prev.job_kind AND next.job_args->>'release_mbid'=prev.job_args->>'release_mbid'
		    AND (next.job_args->'gallery_retry') IS NOT DISTINCT FROM (prev.job_args->'gallery_retry')
		    AND (next.job_args->>'gallery_retry_release_id') IS NOT DISTINCT FROM (prev.job_args->>'gallery_retry_release_id')
		    AND next.gallery_image_ids IS NULL AND next.next_wake_at IS NULL
		    AND next.committed_attempted_at IS NULL AND next.selected_attempted_at IS NULL`, from, to); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM library_artwork_delivery d WHERE river_job_id=?
		AND to_jsonb(d)=?::jsonb AND NOT EXISTS (
			SELECT 1 FROM river_job j WHERE j.id=d.river_job_id AND
			(j.state NOT IN ('cancelled','completed','discarded') OR NOT d.continuation_owed
				OR j.attempted_at IS DISTINCT FROM d.committed_attempted_at))`, from, previous)
	if err != nil {
		return err
	}
	if err := requireRowsAffected(result, 1, "consume observed artwork handoff"); err != nil {
		return errors.Join(errMusicBrainzMergeStale, err)
	}
	return nil
}

func seedReleaseArtworkRetryScope(ctx context.Context, tx bun.Tx, jobID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery d
		SET gallery_image_ids=(
			SELECT jsonb_agg(entry.target->>'image_id' ORDER BY entry.position)
			FROM jsonb_array_elements(d.job_args->'gallery_retry') WITH ORDINALITY AS entry(target, position)
		)
		WHERE d.river_job_id=? AND d.gallery_image_ids IS NULL`, jobID)
	return err
}
