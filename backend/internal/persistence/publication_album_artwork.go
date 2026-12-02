package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrPublicationAlbumArtworkChanged means the exact automatic-album edition is
// still current but its persisted artwork answer is no longer definitive. The
// album worker must hand the same durable grant back to artwork instead of
// admitting it or treating it as a generic stale/conflicting preview.
var ErrPublicationAlbumArtworkChanged = errors.New("automatic album artwork changed")

// automaticAlbumArtworkNamespace keeps the exact-edition key space separate
// from the other coordination locks.
const automaticAlbumArtworkNamespace int32 = 0x414c4255 // "ALBU"

const automaticAlbumArtworkPriority = 1

const automaticAlbumArtworkRecoveryPageSize = 32

const automaticAlbumArtworkRecoveryLimit = 128

// automaticAlbumArtworkRetryCooldown is the minimum wait after a terminal cover
// job before recovery re-plans the grant. A saved readiness answer still wakes
// immediately; this only stops a failed worker from being reset every minute.
const automaticAlbumArtworkRetryCooldown = 15 * time.Minute

func lockAutomaticAlbumArtwork(ctx context.Context, database bun.IDB, releaseMBID string) error {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(releaseMBID))
	if err := advisoryXactLock(ctx, database, false, automaticAlbumArtworkNamespace, int32(hash.Sum32())); err != nil {
		return fmt.Errorf("lock automatic album artwork: %w", err)
	}
	return nil
}

// automaticAlbumArtworkReady reports a definitive persisted answer for the exact
// edition. The front must be present, or absent inside the same freshness window
// the interactive path uses. A source-linked edition additionally needs a
// complete gallery; an edition without live local sources skips that branch.
func automaticAlbumArtworkReady(ctx context.Context, database bun.IDB, releaseMBID string) (bool, error) {
	mbid, err := canonicalCoverArtArchiveMBID(releaseMBID)
	if err != nil {
		return false, err
	}
	var state struct {
		FrontStatus    string     `bun:"front_status"`
		FrontCheckedAt *time.Time `bun:"front_checked_at"`
		GalleryStatus  string     `bun:"gallery_status"`
	}
	err = database.NewRaw(`SELECT front_status,front_checked_at,gallery_status
		FROM cover_art_archive_release WHERE release_mbid=?`, mbid).
		Scan(ctx, &state.FrontStatus, &state.FrontCheckedAt, &state.GalleryStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read automatic album artwork readiness: %w", err)
	}
	now := time.Now()
	switch state.FrontStatus {
	case CoverArtArchiveFrontPresent:
	case CoverArtArchiveFrontAbsent:
		if state.FrontCheckedAt == nil || !now.Before(state.FrontCheckedAt.Add(CoverArtArchiveFrontAbsentTTL)) {
			return false, nil
		}
	default:
		return false, nil
	}
	eligible, err := coverArtArchiveGalleryEligible(ctx, database, mbid)
	if err != nil {
		return false, err
	}
	if !eligible {
		return true, nil
	}
	return state.GalleryStatus == CoverArtArchiveGalleryComplete, nil
}

// DeferAutomaticAlbumArtwork records the exact shared cover job that the durable
// album grant is waiting for. The per-edition transaction lock is also taken by
// a successful completion, so a cover answer that landed before this attach is
// observed by the readiness recheck and wakes a fresh album delivery instead.
//
// A release whose exact provider binding changed since the service read is not
// allowed to attach obsolete cover work. The grant receives a fresh delivery so
// the existing album read can revalidate the current identity and epoch.
func (repository *SetupManagerRepository) DeferAutomaticAlbumArtwork(ctx context.Context, applyID, delivery uuid.UUID, releaseMBID string, client RiverInserter) error {
	if repository == nil || repository.db == nil {
		return errors.New("automatic album artwork handoff is unavailable")
	}
	if applyID == uuid.Nil || delivery == uuid.Nil || client == nil {
		return errors.New("automatic album artwork handoff is incomplete")
	}
	mbid, err := canonicalCoverArtArchiveMBID(releaseMBID)
	if err != nil {
		return fmt.Errorf("automatic album artwork handoff: %w", err)
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := lockAutomaticAlbumArtwork(ctx, tx, mbid); err != nil {
			return err
		}
		var releaseID uuid.UUID
		err := tx.NewRaw(`SELECT release_id FROM publication_automatic_album
			WHERE apply_operation_id=? AND album_delivery=? AND discography_owner IS NULL AND artwork_job_id IS NULL
			FOR UPDATE`, applyID, delivery).Scan(ctx, &releaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("hand off automatic album artwork: lock album: %w", err)
		}
		currentRaw, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, releaseID, false)
		if err != nil {
			return fmt.Errorf("hand off automatic album artwork: read exact edition: %w", err)
		}
		if !linked {
			return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, delivery, nil)
		}
		current, err := canonicalCoverArtArchiveMBID(currentRaw)
		if err != nil {
			return fmt.Errorf("hand off automatic album artwork: read exact edition: %w", err)
		}
		if current != mbid {
			return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, delivery, nil)
		}
		ready, err := automaticAlbumArtworkReady(ctx, tx, current)
		if err != nil {
			return err
		}
		if ready {
			return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, delivery, nil)
		}
		result, err := insertReleaseArtworkJobTx(ctx, tx, client,
			LibraryEditionArtworkArgs{ReleaseMBID: current}, ReleaseArtworkInsertOpts(automaticAlbumArtworkPriority))
		if err != nil {
			return err
		}
		updated, err := tx.NewRaw(`UPDATE publication_automatic_album SET artwork_job_id=?
			WHERE apply_operation_id=? AND album_delivery=? AND artwork_job_id IS NULL AND discography_owner IS NULL`,
			result.Job.ID, applyID, delivery).Exec(ctx)
		if err != nil {
			return fmt.Errorf("hand off automatic album artwork: attach job: %w", err)
		}
		changed, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("hand off automatic album artwork: read attach: %w", err)
		}
		if changed == 0 {
			return nil
		}
		return handOffAutomaticAlbumJob(ctx, tx, applyID, result.Job.ID)
	})
}

// CompleteAutomaticAlbumArtwork wakes every grant still owned by this exact
// cover job after the shared worker has saved both front and gallery answers.
// The per-edition lock makes the readiness recheck and the attach transaction
// mutually exclusive. A predecessor job, a moved delivery, or a newer owner is
// never allowed to clear or wake the current grant.
func (repository *SetupManagerRepository) CompleteAutomaticAlbumArtwork(ctx context.Context, jobID int64, releaseMBID string, client RiverInserter) error {
	if repository == nil || repository.db == nil {
		return errors.New("automatic album artwork completion is unavailable")
	}
	if jobID <= 0 || client == nil {
		return errors.New("automatic album artwork completion is incomplete")
	}
	mbid, err := canonicalCoverArtArchiveMBID(releaseMBID)
	if err != nil {
		return fmt.Errorf("complete automatic album artwork: %w", err)
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := lockAutomaticAlbumArtwork(ctx, tx, mbid); err != nil {
			return err
		}
		type candidate struct {
			ApplyID   uuid.UUID `bun:"apply_operation_id"`
			Delivery  uuid.UUID `bun:"album_delivery"`
			ReleaseID uuid.UUID `bun:"release_id"`
		}
		var owned []candidate
		if err := tx.NewRaw(`SELECT apply_operation_id,album_delivery,release_id
			FROM publication_automatic_album
			WHERE artwork_job_id=? AND discography_owner IS NULL
			ORDER BY apply_operation_id FOR UPDATE`, jobID).Scan(ctx, &owned); err != nil {
			return fmt.Errorf("complete automatic album artwork: lock waiting grants: %w", err)
		}
		var wake []candidate
		readinessRequired := false
		for _, row := range owned {
			currentRaw, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, row.ReleaseID, false)
			if errors.Is(err, ErrLibraryReleaseNotFound) {
				// A delete raced the review or a stale synthetic grant lost its
				// target. Retire only this exact owner and keep waking the
				// healthy grants sharing the same cover job.
				if err := settleAutomaticAlbumArtworkGrant(ctx, tx, row.ApplyID, row.Delivery, jobID, false); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return fmt.Errorf("complete automatic album artwork: read exact edition: %w", err)
			}
			if !linked {
				// An unlinked grant has no MusicBrainz artwork contract. Its
				// obsolete cover ownership is still settled by a fresh album
				// delivery that revalidates the current grant.
				wake = append(wake, row)
				continue
			}
			current, err := canonicalCoverArtArchiveMBID(currentRaw)
			if err != nil {
				continue
			}
			if current != mbid {
				// A stale edition cannot authorize the current grant. Clear the
				// obsolete owner with a fresh delivery; the album worker
				// revalidates the current binding and re-defers if needed.
				wake = append(wake, row)
				continue
			}
			readinessRequired = true
			wake = append(wake, row)
		}
		if len(wake) == 0 {
			return nil
		}
		if readinessRequired {
			ready, err := automaticAlbumArtworkReady(ctx, tx, mbid)
			if err != nil {
				return err
			}
			if !ready {
				return ErrPublicationAlbumArtworkChanged
			}
		}
		for _, row := range wake {
			if err := wakeAutomaticAlbumFromArtwork(ctx, tx, client, row.ApplyID, row.Delivery, &jobID); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecoverAutomaticAlbumArtwork replans pending grants whose shared cover job is
// gone, targets an obsolete edition, or has reached a terminal state. Active
// matching work keeps ownership. Every candidate receives a fresh album delivery
// so the existing read and admission guard revalidate the current exact grant;
// recovery never attaches new cover work before that revalidation. A saved
// readiness answer wakes immediately. A terminal exact failure without readiness
// waits for the retry cooldown, so recovery advances without resetting a failed
// worker every minute. The stored River job is never mutated to reset its retry
// budget. Only a missing release target is retired as a permanently stale grant.
func (repository *SetupManagerRepository) RecoverAutomaticAlbumArtwork(ctx context.Context, client RiverInserter) error {
	if repository == nil || repository.db == nil {
		return errors.New("automatic album artwork recovery is unavailable")
	}
	if client == nil {
		return errors.New("automatic album artwork recovery is incomplete")
	}
	var problems []error
	absenceInterval := fmt.Sprintf("%d seconds", int(CoverArtArchiveFrontAbsentTTL/time.Second))
	cooldownInterval := fmt.Sprintf("%d seconds", int(automaticAlbumArtworkRetryCooldown/time.Second))
	lastApplyID := uuid.Nil
	processed := 0
	for processed < automaticAlbumArtworkRecoveryLimit {
		var candidates []struct {
			ApplyID      uuid.UUID `bun:"apply_operation_id"`
			Delivery     uuid.UUID `bun:"album_delivery"`
			ArtworkJobID int64     `bun:"artwork_job_id"`
		}
		if err := repository.db.NewRaw(`SELECT album.apply_operation_id,album.album_delivery,album.artwork_job_id
			FROM publication_automatic_album album
			LEFT JOIN river_job job ON job.id=album.artwork_job_id
			LEFT JOIN provider provider ON provider.code='musicbrainz'
			LEFT JOIN provider_local_release binding
				ON binding.local_release_id=album.release_id AND binding.provider_id=provider.id
			LEFT JOIN provider_release release
				ON release.id=binding.provider_release_id AND release.provider_id=binding.provider_id
			LEFT JOIN cover_art_archive_release cache
				ON cache.release_mbid=CASE WHEN pg_input_is_valid(release.provider_key, 'uuid') THEN release.provider_key::uuid END
			WHERE album.artwork_job_id IS NOT NULL AND album.discography_owner IS NULL
				AND album.apply_operation_id > ?
				AND (
					job.id IS NULL
					OR (
						job.state IN ('available','pending','running','retryable','scheduled')
						AND (
							release.id IS NULL
							OR lower(job.args->>'release_mbid') IS DISTINCT FROM lower(release.provider_key)
						)
					)
					OR (
						COALESCE(job.state NOT IN ('available','pending','running','retryable','scheduled'), true)
						AND (
							release.id IS NULL
							OR (
								(cache.front_status='present' OR
									(cache.front_status='absent' AND cache.front_checked_at > now() - ?::interval))
								AND (
									NOT EXISTS (
										SELECT 1 FROM release_track position
										JOIN track_source association ON association.track_id=position.track_id
										WHERE position.release_id=binding.local_release_id
									)
									OR cache.gallery_status='complete'
								)
							)
							OR (
								release.id IS NOT NULL
								AND lower(job.args->>'release_mbid') IS DISTINCT FROM lower(release.provider_key)
							)
							OR job.finalized_at IS NULL
							OR job.finalized_at <= now() - ?::interval
						)
					)
				)
			ORDER BY album.apply_operation_id LIMIT ?`,
			lastApplyID, absenceInterval, cooldownInterval, automaticAlbumArtworkRecoveryPageSize).Scan(ctx, &candidates); err != nil {
			return errors.Join(append(problems, fmt.Errorf("read orphaned automatic album artwork deliveries: %w", err))...)
		}
		if len(candidates) == 0 {
			break
		}
		for _, candidate := range candidates {
			if err := repository.recoverAutomaticAlbumArtworkCandidate(ctx, client, candidate.ApplyID,
				candidate.Delivery, candidate.ArtworkJobID); err != nil {
				problems = append(problems, fmt.Errorf("recover automatic album artwork %s: %w", candidate.ApplyID, err))
			}
			lastApplyID = candidate.ApplyID
			processed++
		}
		if len(candidates) < automaticAlbumArtworkRecoveryPageSize {
			break
		}
	}
	return errors.Join(problems...)
}

func (repository *SetupManagerRepository) recoverAutomaticAlbumArtworkCandidate(ctx context.Context, client RiverInserter, applyID, delivery uuid.UUID, artworkJobID int64) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var current struct {
			Delivery  uuid.UUID `bun:"album_delivery"`
			ReleaseID uuid.UUID `bun:"release_id"`
		}
		err := tx.NewRaw(`SELECT album_delivery,release_id FROM publication_automatic_album
			WHERE apply_operation_id=? AND album_delivery=? AND artwork_job_id=? AND discography_owner IS NULL
			FOR UPDATE`, applyID, delivery, artworkJobID).Scan(ctx, &current.Delivery, &current.ReleaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		binding, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, current.ReleaseID, false)
		if errors.Is(err, ErrLibraryReleaseNotFound) {
			// The target vanished. Retire only this exact owner as a stale
			// cancellation; do not abort a healthy grant that happens to share
			// the same cover job.
			return settleAutomaticAlbumArtworkGrant(ctx, tx, applyID, current.Delivery, artworkJobID, false)
		}
		if err != nil {
			return err
		}
		var currentMBID string
		if linked {
			currentMBID, err = canonicalCoverArtArchiveMBID(binding)
			if err != nil {
				// A still-present but unusable binding is not a missing target.
				// Re-plan the grant instead of deleting durable intent.
				return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, current.Delivery, &artworkJobID)
			}
		}
		var job struct {
			State       string     `bun:"state"`
			ReleaseMBID string     `bun:"release_mbid"`
			FinalizedAt *time.Time `bun:"finalized_at"`
		}
		jobErr := tx.NewRaw(`SELECT state,args->>'release_mbid' AS release_mbid,finalized_at
			FROM river_job WHERE id=?`, artworkJobID).Scan(ctx, &job.State, &job.ReleaseMBID, &job.FinalizedAt)
		if jobErr != nil && !errors.Is(jobErr, sql.ErrNoRows) {
			return fmt.Errorf("read artwork job: %w", jobErr)
		}
		active := false
		if jobErr == nil {
			active = job.State == "available" || job.State == "pending" || job.State == "running" ||
				job.State == "retryable" || job.State == "scheduled"
		}
		jobMBID, _ := canonicalCoverArtArchiveMBID(job.ReleaseMBID)
		if linked {
			if active && jobMBID == currentMBID {
				return nil
			}
			ready, err := automaticAlbumArtworkReady(ctx, tx, currentMBID)
			if err != nil {
				return err
			}
			if ready {
				return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, current.Delivery, &artworkJobID)
			}
			// A terminal exact cover job gets a cooldown instead of an
			// immediate retry reset. A missing job, an obsolete edition, or a
			// binding change still re-plans immediately.
			if jobErr == nil && !active && jobMBID == currentMBID && job.FinalizedAt != nil &&
				time.Since(*job.FinalizedAt) < automaticAlbumArtworkRetryCooldown {
				return nil
			}
			return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, current.Delivery, &artworkJobID)
		}
		// No MusicBrainz binding: there is no exact artwork contract to keep
		// waiting for. Resume the album for a fresh admission of the current
		// grant instead of leaving the obsolete owner parked.
		return wakeAutomaticAlbumFromArtwork(ctx, tx, client, applyID, current.Delivery, &artworkJobID)
	})
}

// settleAutomaticAlbumArtworkGrant closes the exact owner and its scan
// attribution. A missing local target is a stale cancellation (failed=false);
// a genuine terminal failure uses failed=true.
func settleAutomaticAlbumArtworkGrant(ctx context.Context, tx bun.Tx, applyID, delivery uuid.UUID, artworkJobID int64, failed bool) error {
	result, err := tx.NewRaw(`DELETE FROM publication_automatic_album
		WHERE apply_operation_id=? AND album_delivery=? AND artwork_job_id=? AND discography_owner IS NULL`,
		applyID, delivery, artworkJobID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("settle automatic album artwork: remove grant: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("settle automatic album artwork: read removal: %w", err)
	}
	if changed == 0 {
		return nil
	}
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_album SET completed_at=clock_timestamp(),failed=?
		WHERE apply_operation_id=? AND completed_at IS NULL`, failed, applyID).Exec(ctx); err != nil {
		return fmt.Errorf("settle automatic album artwork: close scan attribution: %w", err)
	}
	return nil
}

// wakeAutomaticAlbumFromArtwork advances the exact old delivery to a fresh one
// and inserts the ordinary album job in the same transaction. When artworkJobID
// is non-nil the update also requires that exact cover owner, so a predecessor
// completion cannot wake a newer handoff. Scan pipeline attribution is moved to
// the new album job, never to the shared cover job.
func wakeAutomaticAlbumFromArtwork(ctx context.Context, tx bun.Tx, client RiverInserter, applyID, oldDelivery uuid.UUID, artworkJobID *int64) error {
	nextDelivery := uuid.New()
	query := `UPDATE publication_automatic_album
		SET album_delivery=?,artwork_job_id=NULL
		WHERE apply_operation_id=? AND album_delivery=? AND discography_owner IS NULL`
	args := []any{nextDelivery, applyID, oldDelivery}
	if artworkJobID != nil {
		query += ` AND artwork_job_id=?`
		args = append(args, *artworkJobID)
	} else {
		query += ` AND artwork_job_id IS NULL`
	}
	result, err := tx.NewRaw(query, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("resume automatic album after artwork: clear owner: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resume automatic album after artwork: read owner change: %w", err)
	}
	if changed == 0 {
		return nil
	}
	job, err := client.InsertTx(ctx, tx.Tx, PublicationAutoAlbumArgs{ApplyOperationID: applyID, Delivery: nextDelivery}, automaticAlbumResumeInsertOpts())
	if err != nil {
		return fmt.Errorf("resume automatic album after artwork: insert job: %w", err)
	}
	if job == nil || job.Job == nil {
		return errors.New("resume automatic album after artwork: River job identity is missing")
	}
	if err := handOffAutomaticAlbumJob(ctx, tx, applyID, job.Job.ID); err != nil {
		return err
	}
	return nil
}

// validateAutomaticAlbumArtworkGrant is the final admission-time proof that the
// grant still names the exact edition the service prepared and that its saved
// artwork is definitive. A relink requests a fresh plan instead of settling the
// still-valid grant; only the same linked edition with a no-longer-ready answer
// requests another artwork handoff.
func validateAutomaticAlbumArtworkGrant(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, expectedMBID uuid.UUID) error {
	currentRaw, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, releaseID, true)
	if err != nil {
		return fmt.Errorf("admit first publication: read exact MusicBrainz release: %w", err)
	}
	if expectedMBID == uuid.Nil {
		if linked {
			return ErrPublicationAlbumEditionChanged
		}
		return nil
	}
	if !linked {
		return ErrPublicationAlbumEditionChanged
	}
	current, err := canonicalCoverArtArchiveMBID(currentRaw)
	if err != nil || current != expectedMBID.String() {
		return ErrPublicationAlbumEditionChanged
	}
	ready, err := automaticAlbumArtworkReady(ctx, tx, current)
	if err != nil {
		return fmt.Errorf("admit first publication: read exact release artwork: %w", err)
	}
	if !ready {
		return ErrPublicationAlbumArtworkChanged
	}
	return nil
}
