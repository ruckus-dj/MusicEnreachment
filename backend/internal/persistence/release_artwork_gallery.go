package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var (
	ErrReleaseArtworkRetryInvalid    = errors.New("release artwork retry selection is invalid")
	ErrReleaseArtworkTargetStale     = errors.New("release artwork retry target is no longer current")
	ErrReleaseArtworkGalleryConflict = errors.New("release artwork gallery binding changed or is no longer eligible")
	ErrReleaseArtworkRetryIneligible = errors.New("release artwork retry owner is no longer eligible")
)

// ReleaseArtworkRetryTarget witnesses one exact image budget epoch. A retry
// request carries the observed exhausted epoch; its job carries the new epoch.
type ReleaseArtworkRetryTarget struct {
	ImageID string `json:"image_id" bun:"image_id"`
	Epoch   int64  `json:"epoch"`
}

// ReleaseArtworkGallery is current CAA evidence for an exact local release.
type ReleaseArtworkGallery struct {
	ReleaseMBID string
	State       string
	CanRetry    bool
	Images      []ReleaseArtworkGalleryImage
}

type ReleaseArtworkGalleryImage struct {
	ImageID        string
	State          string
	SavedBytes     int64
	TotalBytes     *int64
	Reason         *string
	ExhaustedEpoch *int64
	RequestCount   int
	LastFailure    *CoverArtOriginalFailure `bun:"-"`
}

type releaseArtworkGalleryRow struct {
	ReleaseArtworkGalleryImage `bun:"embed:"`
	Failure                    CoverArtOriginalFailure `bun:"embed:last_failure_"`
}

// Unlike legacy consumers, explicit gallery actions accept only a canonical
// stored key, not another spelling that could alias an edition's evidence.
const exactReleaseArtworkEditionQuery = `SELECT provider_release.provider_key ` + releaseMusicBrainzEditionBindingQuery

// ReadReleaseArtworkGallery projects durable evidence without loading image
// payloads or using historical progress as a proxy for resumable bytes.
func (repository *LibraryRepository) ReadReleaseArtworkGallery(ctx context.Context, releaseID uuid.UUID) (ReleaseArtworkGallery, error) {
	gallery := ReleaseArtworkGallery{State: "unlisted", Images: []ReleaseArtworkGalleryImage{}}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var key *string
		err := tx.NewRaw(`SELECT (`+exactReleaseArtworkEditionQuery+`local.id)
			FROM local_release local WHERE local.id=?`, releaseID).Scan(ctx, &key)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLibraryReleaseNotFound
		}
		if err != nil || key == nil {
			return err
		}
		mbid, err := canonicalCoverArtArchiveMBID(*key)
		if err != nil || mbid != *key {
			// A non-canonical provider binding has no exact CAA identity.
			return nil
		}
		gallery.ReleaseMBID = mbid
		var listed bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM cover_art_archive_release
			WHERE release_mbid=? AND gallery_listed_at IS NOT NULL)`, mbid).Scan(ctx, &listed); err != nil || !listed {
			return err
		}
		var rows []releaseArtworkGalleryRow
		if err := tx.NewRaw(`SELECT i.image_id,
				CASE WHEN i.data IS NOT NULL THEN 'available'
					WHEN b.state='exhausted' THEN 'exhausted' ELSE 'pending' END AS state,
				COALESCE(i.size_bytes, resume.saved_bytes, 0) AS saved_bytes,
				COALESCE(i.size_bytes, resume.total_size_bytes) AS total_bytes,
				CASE WHEN i.data IS NULL AND b.reason IN ('request_limit','no_progress_limit','claim_expired')
					THEN b.reason END AS reason,
				CASE WHEN i.data IS NULL AND b.state='exhausted' THEN b.epoch END AS exhausted_epoch,
				COALESCE(b.request_count, 0) AS request_count,
				COALESCE(failure.last_failure_reason, '') AS last_failure_reason,
				COALESCE(failure.last_failure_stage, '') AS last_failure_stage,
				failure.last_failure_http_status, failure.last_failure_duration_ms,
				COALESCE(failure.last_failure_duration_basis, '') AS last_failure_duration_basis
			FROM cover_art_archive_image i
			LEFT JOIN cover_art_original_request_budget b ON b.release_mbid=i.release_mbid AND b.original_id=i.image_id
			LEFT JOIN LATERAL (
				SELECT b.last_failure_reason, b.last_failure_stage, b.last_failure_http_status,
					b.last_failure_duration_ms, b.last_failure_duration_basis
				WHERE i.data IS NULL AND b.claim_expires_at IS NULL
			) failure ON true
			LEFT JOIN LATERAL (
				SELECT octet_length(p.data) AS saved_bytes, p.total_size_bytes
				FROM cover_art_archive_resume p
				WHERE p.release_mbid=i.release_mbid AND p.image_id=i.image_id
					AND p.updated_at >= statement_timestamp() - (? * interval '1 second')
					AND octet_length(p.etag) BETWEEN 3 AND 252
					AND p.etag COLLATE "C" ~ '^"[^"[:cntrl:] ]+"$'
				ORDER BY saved_bytes DESC, p.updated_at DESC, p.mime LIMIT 1
			) resume ON i.data IS NULL
			WHERE i.release_mbid=? AND i.listed
			ORDER BY i.position, i.image_id`, int64(CoverArtArchiveResumeTTL/time.Second), mbid).Scan(ctx, &rows); err != nil {
			return err
		}
		available, exhausted := 0, 0
		retryable := false
		for _, row := range rows {
			image := row.ReleaseArtworkGalleryImage
			image.LastFailure = row.Failure.Safe()
			gallery.Images = append(gallery.Images, image)
			switch image.State {
			case "available":
				available++
			case "exhausted":
				exhausted++
				retryable = retryable || image.ExhaustedEpoch != nil && *image.ExhaustedEpoch < math.MaxInt64
			}
		}
		switch {
		case len(gallery.Images) == 0:
			gallery.State = "empty"
		case available == len(gallery.Images):
			gallery.State = "complete"
		case available > 0 || exhausted > 0:
			gallery.State = "partial"
		default:
			gallery.State = "pending"
		}
		if retryable {
			gallery.CanRetry, err = releaseArtworkRetryEligible(ctx, tx, releaseID, false)
		}
		return err
	})
	if err != nil {
		return ReleaseArtworkGallery{}, fmt.Errorf("read release artwork gallery: %w", err)
	}
	return gallery, nil
}

// Share the policy predicate across the editor, admission and every retry
// turn, including the reservation immediately before an original request.
const galleryRetryEnabledSQL = enabledCoverProvidersSQL + ` @> '["caa"]'::jsonb`

func releaseArtworkRetryEligible(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, lock bool) (bool, error) {
	query := `SELECT 1 FROM release_track position
		JOIN track_source association ON association.track_id=position.track_id
		WHERE position.release_id=? AND ` + galleryRetryEnabledSQL + ` LIMIT 1`
	if lock {
		// Hold at least one exact qualifying source through admission, so it
		// cannot concurrently be detached or moved to another release.
		query += ` FOR SHARE OF position, association`
	}
	var exists int
	err := tx.NewRaw(query, releaseID).Scan(ctx, &exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Lock the exact local eligibility proof before edition, River, continuation,
// cache, or budget locks. Admission and every explicit turn share this order.
func lockReleaseArtworkRetryEligibility(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, mbid string) error {
	var localID uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM local_release WHERE id=? FOR UPDATE`, releaseID).Scan(ctx, &localID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLibraryReleaseNotFound
		}
		return err
	}
	var bound string
	err := tx.NewRaw(exactReleaseArtworkEditionQuery+`? FOR SHARE OF provider_local_release, provider_release`, releaseID).Scan(ctx, &bound)
	if errors.Is(err, sql.ErrNoRows) || err == nil && bound != mbid {
		return ErrReleaseArtworkGalleryConflict
	}
	if err != nil {
		return err
	}
	eligible, err := releaseArtworkRetryEligible(ctx, tx, releaseID, true)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrReleaseArtworkGalleryConflict
	}
	return nil
}

// RetryReleaseArtworkGallery atomically resets matching exhausted epochs and
// admits one immutable gallery-only delivery. Skipped targets never change.
func (repository *LibraryRepository) RetryReleaseArtworkGallery(ctx context.Context, client RiverInserter, releaseID uuid.UUID, expectedMBID string, targets []ReleaseArtworkRetryTarget) ([]ReleaseArtworkRetryTarget, error) {
	mbid, err := canonicalCoverArtArchiveMBID(expectedMBID)
	if err != nil || mbid != expectedMBID || releaseID == uuid.Nil || client == nil || !validReleaseArtworkRetryTargets(targets, false) {
		return nil, ErrReleaseArtworkRetryInvalid
	}
	payload, err := json.Marshal(targets)
	if err != nil {
		return nil, fmt.Errorf("encode release artwork retry selection: %w", err)
	}
	accepted := []ReleaseArtworkRetryTarget{}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockReleaseArtworkRetryEligibility(ctx, tx, releaseID, mbid); err != nil {
			return err
		}
		if err := lockReleaseArtworkEdition(ctx, tx, mbid); err != nil {
			return err
		}
		var listed int
		err := tx.NewRaw(`SELECT 1 FROM cover_art_archive_release
			WHERE release_mbid=? AND gallery_listed_at IS NOT NULL FOR UPDATE`, mbid).Scan(ctx, &listed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Leave checkpoint bytes/generations, progress witnesses and spent
		// tokens intact. A new epoch is a new allowance, not a new identity.
		if err := tx.NewRaw(`WITH reset AS (
			UPDATE cover_art_original_request_budget b
			SET epoch=b.epoch+1, request_count=0, no_progress_streak=0, retry_at=NULL,
				reason=NULL, state='pending', claim_token=NULL, claim_expires_at=NULL,
				last_failure_reason=NULL, last_failure_stage=NULL, last_failure_http_status=NULL,
				last_failure_duration_ms=NULL, last_failure_duration_basis=NULL
			FROM jsonb_to_recordset(?::jsonb) AS target(image_id text, epoch bigint)
			JOIN cover_art_archive_image i ON i.release_mbid=? AND i.image_id=target.image_id
			WHERE b.release_mbid=i.release_mbid AND b.original_id=i.image_id
				AND i.listed AND i.data IS NULL AND b.state='exhausted' AND b.epoch=target.epoch
				AND `+galleryRetryEnabledSQL+`
				AND b.epoch < ? AND (b.claim_expires_at IS NULL OR b.claim_expires_at <= clock_timestamp())
			RETURNING i.image_id, b.epoch, i.position
		) SELECT image_id, epoch FROM reset ORDER BY position, image_id`, string(payload), mbid, int64(math.MaxInt64)).
			Scan(ctx, &accepted); err != nil {
			return err
		}
		if len(accepted) > 0 {
			args := LibraryEditionArtworkArgs{ReleaseMBID: mbid, GalleryRetry: accepted, GalleryRetryReleaseID: &releaseID}
			if _, err := insertReleaseArtworkJobTx(ctx, tx, client, args, ReleaseArtworkInsertOpts(1)); err != nil {
				return err
			}
		}
		// A settings change during budget or River lock waits must roll back
		// the new epoch and its delivery together.
		var enabled bool
		if err := tx.NewRaw(`SELECT `+galleryRetryEnabledSQL).Scan(ctx, &enabled); err != nil {
			return err
		}
		if !enabled {
			return ErrReleaseArtworkGalleryConflict
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("retry release artwork gallery: %w", err)
	}
	return accepted, nil
}

func validReleaseArtworkRetryTargets(targets []ReleaseArtworkRetryTarget, distinctImages bool) bool {
	if len(targets) == 0 || len(targets) > maxCoverArtArchiveGalleryImages {
		return false
	}
	var seen map[string]struct{}
	if distinctImages {
		seen = make(map[string]struct{}, len(targets))
	}
	for _, target := range targets {
		id, valid := canonicalCoverArtArchiveImageID(target.ImageID)
		if !valid || id != target.ImageID || target.Epoch < 1 {
			return false
		}
		if distinctImages {
			if _, duplicate := seen[id]; duplicate {
				return false
			}
			seen[id] = struct{}{}
		}
	}
	return true
}
