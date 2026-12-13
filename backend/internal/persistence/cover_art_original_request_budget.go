package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const (
	// CoverArtOriginalUnresolvedFront is the target of an original request
	// whose exact CAA image ID has not been established by a trusted redirect.
	CoverArtOriginalUnresolvedFront = ""
	CoverArtOriginalMaxRequests     = 30
	coverArtOriginalMaxMisses       = 5

	// CoverArtOriginalRequestLease must outlast the caller's entire bounded
	// request and settlement, including waits after reservation. No database
	// lock is held for that interval.
	CoverArtOriginalRequestLease = 10 * time.Minute
)

var (
	ErrCoverArtOriginalRequestBusy      = errors.New("cover art original request claim is busy or was already used")
	ErrCoverArtOriginalRequestNotDue    = errors.New("cover art original request is not due")
	ErrCoverArtOriginalRequestExhausted = errors.New("cover art original request budget is exhausted")
	ErrCoverArtOriginalRequestSucceeded = errors.New("cover art original request already succeeded")
	errCoverArtOriginalClaimExpired     = errors.New("cover art original request claim expired during settlement")
)

// CoverArtOriginalRequestBusyError defers a competing request until the live
// claim can expire. A reused token without a live claimant has no expiry.
type CoverArtOriginalRequestBusyError struct {
	ExpiresAt time.Time
}

func (CoverArtOriginalRequestBusyError) Error() string { return ErrCoverArtOriginalRequestBusy.Error() }
func (CoverArtOriginalRequestBusyError) Unwrap() error { return ErrCoverArtOriginalRequestBusy }

// CoverArtOriginalRequestNotDueError exposes the exact persisted cooldown.
type CoverArtOriginalRequestNotDueError struct {
	RetryAt time.Time
}

func (CoverArtOriginalRequestNotDueError) Error() string {
	return ErrCoverArtOriginalRequestNotDue.Error()
}
func (CoverArtOriginalRequestNotDueError) Unwrap() error { return ErrCoverArtOriginalRequestNotDue }

const releaseArtworkMaxRetryAfter = 2 * time.Minute

func coverArtOriginalMissDelay(streak int) time.Duration {
	if streak <= 0 {
		return 0
	}
	return 5 * time.Second << min(streak-1, 3)
}

// CoverArtOriginalRequestDisposition describes how to settle one reserved hop.
type CoverArtOriginalRequestDisposition string

const (
	CoverArtOriginalRequestConsumed      CoverArtOriginalRequestDisposition = "consumed"
	CoverArtOriginalRequestSucceeded     CoverArtOriginalRequestDisposition = "succeeded"
	CoverArtOriginalRequestRedirect      CoverArtOriginalRequestDisposition = "redirect"
	CoverArtOriginalRequestNotDispatched CoverArtOriginalRequestDisposition = "not_dispatched"
)

// ReserveCoverArtOriginalRequest charges one exact target before dispatch. Only
// a nil return authorizes dispatch. Tokens are single-use per target, even on
// refund or expiry. A reservation error (even an ambiguous commit) must never
// authorize a send.
func (repository *LibraryRepository) ReserveCoverArtOriginalRequest(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID) error {
	if err := validateCoverArtOriginalRequestKey(release, originalID, token); err != nil {
		return fmt.Errorf("reserve cover art original request: %w", err)
	}
	var blocked error
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSelectedReleaseArtworkTurn(ctx, tx, release.String(), originalID, selectedArtworkReserve); err != nil {
			return err
		}
		// Establish the cache lock root before admitting a claim, including a
		// direct /front response without a resolved original ID.
		if _, err := tx.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)
			ON CONFLICT (release_mbid) DO NOTHING`, release).Exec(ctx); err != nil {
			return fmt.Errorf("ensure release cache: %w", err)
		}
		// Seed only a new budget's high-water mark, not its request count.
		// A later TTL cleanup or representation change must not reinitialize it.
		if _, err := tx.NewRaw(`WITH fresh_prefix AS (
			SELECT mime, etag, total_size_bytes, octet_length(data) AS size, updated_at
			FROM cover_art_archive_resume
			WHERE release_mbid=? AND image_id=?
			  AND updated_at > statement_timestamp() - (? * interval '1 second')
			  AND octet_length(etag) BETWEEN 3 AND 252
			  AND etag COLLATE "C" ~ '^"[^"[:cntrl:] ]+"$'
		), new_budget AS (
			INSERT INTO cover_art_original_request_budget
			(release_mbid, original_id, representation_mime, representation_etag,
			 representation_total_bytes, confirmed_prefix_bytes)
			SELECT ?::uuid, ?, prefix.mime, prefix.etag, prefix.total_size_bytes, COALESCE(prefix.size, 0)
			FROM (VALUES (1)) AS seed(dummy)
			LEFT JOIN LATERAL (
				SELECT * FROM fresh_prefix ORDER BY updated_at DESC, mime LIMIT 1
			) AS prefix ON true
			WHERE NOT EXISTS (SELECT 1 FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id=?)
			ON CONFLICT (release_mbid, original_id) DO NOTHING
			RETURNING release_mbid, original_id
		)
		INSERT INTO cover_art_original_request_progress
			(release_mbid, original_id, mime, etag, total_size_bytes, confirmed_prefix_bytes)
		SELECT release_mbid, original_id, mime, etag, total_size_bytes, size
		FROM new_budget CROSS JOIN fresh_prefix`,
			release, originalID, int64(CoverArtArchiveResumeTTL/time.Second), release, originalID, release, originalID).Exec(ctx); err != nil {
			return fmt.Errorf("initialize budget: %w", err)
		}

		var count, misses int
		var state string
		var lease, retryAt *time.Time
		var now time.Time
		// Read the wall clock in the outer query, after obtaining the row
		// lock, so waiting for another process cannot freeze the lease clock.
		if err := tx.NewRaw(`SELECT request_count, no_progress_streak, state, claim_expires_at, retry_at, clock_timestamp()
			FROM (
				SELECT request_count, no_progress_streak, state, claim_expires_at, retry_at
				FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=? FOR UPDATE
			) AS budget`, release, originalID).Scan(ctx, &count, &misses, &state, &lease, &retryAt, &now); err != nil {
			return fmt.Errorf("lock budget: %w", err)
		}
		if lease != nil && !lease.After(now) {
			// The charge was committed before dispatch. Loss of the claimant
			// is not evidence that it failed to send, so never refund here.
			misses++
			reason := coverArtOriginalRequestLimitReason(count, misses)
			if reason == "" {
				reason = "claim_expired"
			} else {
				state = "exhausted"
			}
			retryAt = nil
			if state == "pending" {
				at := lease.Add(coverArtOriginalMissDelay(misses))
				retryAt = &at
			}
			if _, err := tx.NewRaw(`UPDATE cover_art_original_request_budget
				SET claim_expires_at=NULL, no_progress_streak=?, state=?, reason=?, retry_at=?,
					last_failure_reason=NULL, last_failure_stage=NULL, last_failure_http_status=NULL,
					last_failure_duration_ms=NULL, last_failure_duration_basis=NULL
				WHERE release_mbid=? AND original_id=?`, misses, state, reason, retryAt, release, originalID).Exec(ctx); err != nil {
				return fmt.Errorf("expire claim: %w", err)
			}
			lease = nil
		}
		switch {
		case state == "succeeded":
			blocked = ErrCoverArtOriginalRequestSucceeded
		case state == "exhausted" || count >= CoverArtOriginalMaxRequests && lease == nil:
			blocked = ErrCoverArtOriginalRequestExhausted
		case lease != nil:
			blocked = CoverArtOriginalRequestBusyError{ExpiresAt: *lease}
		case retryAt != nil && retryAt.After(now):
			blocked = CoverArtOriginalRequestNotDueError{RetryAt: *retryAt}
		default:
			// A token is spent atomically with the charge. Never remove this
			// proof when a redirect or non-dispatch refunds the request.
			var charged int
			err := tx.NewRaw(`WITH admitted AS (
				INSERT INTO cover_art_original_request_used_token (release_mbid, original_id, token)
				VALUES (?, ?, ?) ON CONFLICT (release_mbid, original_id, token) DO NOTHING
				RETURNING release_mbid, original_id, token
			)
				UPDATE cover_art_original_request_budget AS budget
				SET request_count=request_count+1, claim_token=admitted.token,
				    claim_expires_at=clock_timestamp() + (? * interval '1 second')
				FROM admitted
				WHERE budget.release_mbid=admitted.release_mbid AND budget.original_id=admitted.original_id
				RETURNING budget.request_count`,
				release, originalID, token, int64(CoverArtOriginalRequestLease/time.Second)).Scan(ctx, &charged)
			if errors.Is(err, sql.ErrNoRows) {
				blocked = ErrCoverArtOriginalRequestBusy
			} else if err != nil {
				return fmt.Errorf("charge request: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("reserve cover art original request: %w", err)
	}
	return blocked
}

func coverArtOriginalRequestLimitReason(count, misses int) string {
	switch {
	case count >= CoverArtOriginalMaxRequests:
		return "request_limit"
	case misses >= coverArtOriginalMaxMisses:
		return "no_progress_limit"
	default:
		return ""
	}
}

// FinishCoverArtOriginalRequest settles only an exact, still-live claim.
// Duplicate, stale and unknown tokens are no-ops, including on a retry after an
// ambiguous commit. Refund only a verified redirect hop or proven non-dispatch.
// Success means a complete, verified result has been stored, not just received.
func (repository *LibraryRepository) FinishCoverArtOriginalRequest(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, disposition CoverArtOriginalRequestDisposition) error {
	_, err := repository.finishCoverArtOriginalRequest(ctx, release, originalID, token, disposition, nil)
	return err
}

// FinishCoverArtOriginalRequestWithPrefix consumes a live numbered claim and
// stores its verified prefix in the same transaction. A stale claim cannot
// change the checkpoint, including its expiry.
func (repository *LibraryRepository) FinishCoverArtOriginalRequestWithPrefix(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, prefix CoverArtArchiveResume) error {
	prefix, err := canonicalCoverArtArchiveResume(prefix)
	if err != nil {
		return fmt.Errorf("finish cover art original request: %w", err)
	}
	if prefix.ImageID != originalID {
		return errors.New("finish cover art original request: prefix does not match claimed original")
	}
	_, err = repository.finishCoverArtOriginalRequest(ctx, release, originalID, token, CoverArtOriginalRequestConsumed, func(ctx context.Context, tx bun.Tx) (bool, error) {
		return recordCoverArtOriginalRequestPrefix(ctx, tx, release, prefix)
	})
	return err
}

// FinishCoverArtOriginalRequestFailure settles a failed claim together with
// any exact invalidation and verified partial save. A superseding checkpoint
// is neither deleted nor written over.
func (repository *LibraryRepository) FinishCoverArtOriginalRequestFailure(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, observed *CoverArtArchiveResumeWitness, invalidate bool, prefix *CoverArtArchiveResume) (bool, error) {
	return repository.FinishCoverArtOriginalRequestObservedFailure(ctx, release, originalID, token, observed, invalidate, prefix, nil, nil)
}

// FinishCoverArtOriginalRequestFailureWithRetry settles the same exact claim
// and derives its cooldown from durable progress and a bounded Retry-After.
func (repository *LibraryRepository) FinishCoverArtOriginalRequestFailureWithRetry(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, observed *CoverArtArchiveResumeWitness, invalidate bool, prefix *CoverArtArchiveResume, retryAfter time.Duration) (bool, error) {
	return repository.FinishCoverArtOriginalRequestObservedFailure(ctx, release, originalID, token, observed, invalidate, prefix, &retryAfter, nil)
}

// FinishCoverArtOriginalRequestObservedFailure persists only evidence for the
// exact consumed claim. A nil retry hint retains the legacy cooldown behavior.
func (repository *LibraryRepository) FinishCoverArtOriginalRequestObservedFailure(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, observed *CoverArtArchiveResumeWitness, invalidate bool, prefix *CoverArtArchiveResume, retryAfter *time.Duration, failure *CoverArtOriginalFailure) (bool, error) {
	var partial CoverArtArchiveResume
	if prefix != nil {
		var err error
		partial, err = canonicalCoverArtArchiveResume(*prefix)
		if err != nil {
			return false, fmt.Errorf("finish cover art original request: %w", err)
		}
		if partial.ImageID != originalID {
			return false, errors.New("finish cover art original request: prefix does not match claimed original")
		}
	}
	if err := validateCoverArtArchiveResumeWitness(observed, originalID, partial.MIME); err != nil {
		return false, fmt.Errorf("finish cover art original request: %w", err)
	}
	if prefix == nil && (!invalidate || observed == nil) {
		return repository.settleCoverArtOriginalRequest(ctx, release, originalID, token, CoverArtOriginalRequestConsumed, nil, retryAfter, failure)
	}
	return repository.settleCoverArtOriginalRequest(ctx, release, originalID, token, CoverArtOriginalRequestConsumed, func(ctx context.Context, tx bun.Tx) (bool, error) {
		if invalidate {
			if err := deleteObservedCoverArtArchiveResume(ctx, tx, release, observed); err != nil {
				return false, err
			}
		}
		if prefix == nil {
			return false, nil
		}
		var generation uuid.UUID
		err := tx.NewRaw(`SELECT generation FROM cover_art_archive_resume
			WHERE release_mbid=? AND image_id=? AND mime=? AND
			(updated_at >= clock_timestamp() - (? * interval '1 second') OR ?)
			FOR UPDATE`, release, originalID, partial.MIME, int64(CoverArtArchiveResumeTTL/time.Second), observed != nil).
			Scan(ctx, &generation)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return false, fmt.Errorf("inspect current resume generation: %w", err)
		case observed == nil || generation != observed.Generation:
			return false, nil
		}
		return recordCoverArtOriginalRequestPrefix(ctx, tx, release, partial)
	}, retryAfter, failure)
}

var errCoverArtOriginalNotApplied = errors.New("cover art original was not applied")

// A payload callback runs only with a live claim, under release → budget →
// payload locks. The claim is checked again after all writes.
func (repository *LibraryRepository) finishCoverArtOriginalRequest(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, disposition CoverArtOriginalRequestDisposition, payload func(context.Context, bun.Tx) (bool, error)) (bool, error) {
	return repository.settleCoverArtOriginalRequest(ctx, release, originalID, token, disposition, payload, nil, nil)
}

func (repository *LibraryRepository) settleCoverArtOriginalRequest(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, disposition CoverArtOriginalRequestDisposition, payload func(context.Context, bun.Tx) (bool, error), retryAfter *time.Duration, failure *CoverArtOriginalFailure) (bool, error) {
	if err := validateCoverArtOriginalRequestKey(release, originalID, token); err != nil {
		return false, fmt.Errorf("finish cover art original request: %w", err)
	}
	var refund bool
	switch disposition {
	case CoverArtOriginalRequestConsumed, CoverArtOriginalRequestSucceeded:
	case CoverArtOriginalRequestRedirect, CoverArtOriginalRequestNotDispatched:
		refund = true
	default:
		return false, errors.New("finish cover art original request: invalid disposition")
	}
	var observation CoverArtOriginalFailure
	if failure != nil && originalID != CoverArtOriginalUnresolvedFront && disposition == CoverArtOriginalRequestConsumed {
		if safe := failure.Safe(); safe != nil {
			observation = *safe
		}
	}

	applied := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		mutation := selectedArtworkSettle
		if refund && payload == nil {
			mutation = selectedArtworkRefund
		}
		if err := lockSelectedReleaseArtworkTurn(ctx, tx, release.String(), originalID, mutation); err != nil {
			return err
		}
		if payload != nil {
			var locked int
			err := tx.NewRaw(`SELECT 1 FROM cover_art_archive_release
				WHERE release_mbid=? FOR UPDATE`, release).Scan(ctx, &locked)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock release cache: %w", err)
			}
		}
		var count, misses int
		var live bool
		err := tx.NewRaw(`SELECT request_count, no_progress_streak, claim_expires_at > clock_timestamp()
			FROM (
				SELECT request_count, no_progress_streak, claim_expires_at FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=? AND claim_token=? AND claim_expires_at IS NOT NULL
				FOR UPDATE
			) AS claim`, release, originalID, token).Scan(ctx, &count, &misses, &live)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock claim: %w", err)
		}
		// Check the wall clock after both locks, before any write.
		if !live {
			return nil
		}
		var progress bool
		if payload != nil {
			progress, err = payload(ctx, tx)
			if err != nil {
				return err
			}
		}

		state := "pending"
		var reason string
		switch {
		case disposition == CoverArtOriginalRequestSucceeded:
			state, misses = "succeeded", 0
		case refund:
			count--
		default:
			if progress {
				misses = 0
			} else {
				misses++
			}
			if reason = coverArtOriginalRequestLimitReason(count, misses); reason != "" {
				state = "exhausted"
			}
		}
		var delay time.Duration
		setRetry := state != "pending" || (!refund && retryAfter != nil)
		if state == "pending" && !refund && retryAfter != nil {
			delay = max(coverArtOriginalMissDelay(misses), min(*retryAfter, releaseArtworkMaxRetryAfter))
		}
		var settled int
		err = tx.NewRaw(`UPDATE cover_art_original_request_budget
			SET claim_expires_at=NULL, request_count=?, no_progress_streak=?, state=?,
			    retry_at=CASE WHEN NOT ? THEN retry_at WHEN ?>0
			        THEN clock_timestamp() + (? * interval '1 millisecond') END,
			    reason=CASE WHEN ? = 'succeeded' THEN NULL ELSE COALESCE(NULLIF(?, ''), reason) END,
			    last_failure_reason=CASE WHEN ? THEN last_failure_reason ELSE NULLIF(?, '') END,
			    last_failure_stage=CASE WHEN ? THEN last_failure_stage ELSE NULLIF(?, '') END,
			    last_failure_http_status=CASE WHEN ? THEN last_failure_http_status ELSE ? END,
			    last_failure_duration_ms=CASE WHEN ? THEN last_failure_duration_ms ELSE ? END,
			    last_failure_duration_basis=CASE WHEN ? THEN last_failure_duration_basis ELSE NULLIF(?, '') END
			WHERE release_mbid=? AND original_id=? AND claim_token=? AND claim_expires_at > clock_timestamp()
			RETURNING 1`,
			count, misses, state, setRetry, delay.Milliseconds(), delay.Milliseconds(),
			state, reason, refund, observation.Reason, refund, observation.Stage, refund, observation.HTTPStatus,
			refund, observation.DurationMS, refund, observation.DurationBasis, release, originalID, token).Scan(ctx, &settled)
		if errors.Is(err, sql.ErrNoRows) {
			// Expiry during the payload write must roll back that write too.
			return errCoverArtOriginalClaimExpired
		}
		applied = err == nil
		return err
	})
	switch {
	case errors.Is(err, errCoverArtOriginalClaimExpired), errors.Is(err, errCoverArtOriginalNotApplied):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("finish cover art original request: %w", err)
	default:
		return applied, nil
	}
}

func recordCoverArtOriginalRequestPrefix(ctx context.Context, tx bun.Tx, release uuid.UUID, prefix CoverArtArchiveResume) (bool, error) {
	cached, err := hasCachedCoverArtArchiveOriginal(ctx, tx, release.String(), prefix.ImageID)
	if err != nil || cached {
		return false, err
	}
	written, err := writeCoverArtArchiveResume(ctx, tx, release.String(), prefix)
	if err != nil || written == 0 {
		return false, err
	}
	// Budget locking serializes all writers of this witness. A first save for
	// an unseen tuple is a miss. On A→B→A, the historical A high-water still
	// applies: only a write strictly beyond it earns progress.
	var old int
	err = tx.NewRaw(`SELECT confirmed_prefix_bytes FROM cover_art_original_request_progress
		WHERE release_mbid=? AND original_id=? AND mime=? AND etag=? AND total_size_bytes=?`,
		release, prefix.ImageID, prefix.MIME, prefix.ETag, prefix.TotalSizeBytes).Scan(ctx, &old)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read progress witness: %w", err)
	}
	if written > old {
		if _, err := tx.NewRaw(`INSERT INTO cover_art_original_request_progress
			(release_mbid, original_id, mime, etag, total_size_bytes, confirmed_prefix_bytes)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (release_mbid, original_id, mime, etag, total_size_bytes)
			DO UPDATE SET confirmed_prefix_bytes=EXCLUDED.confirmed_prefix_bytes`,
			release, prefix.ImageID, prefix.MIME, prefix.ETag, prefix.TotalSizeBytes, written).Exec(ctx); err != nil {
			return false, fmt.Errorf("advance progress witness: %w", err)
		}
	}
	if _, err := tx.NewRaw(`UPDATE cover_art_original_request_budget
		SET representation_mime=?, representation_etag=?, representation_total_bytes=?, confirmed_prefix_bytes=?
		WHERE release_mbid=? AND original_id=?`,
		prefix.MIME, prefix.ETag, prefix.TotalSizeBytes, max(written, old), release, prefix.ImageID).Exec(ctx); err != nil {
		return false, fmt.Errorf("store latest representation: %w", err)
	}
	return old > 0 && written > old, nil
}

func validateCoverArtOriginalRequestKey(release uuid.UUID, originalID string, token uuid.UUID) error {
	if release == uuid.Nil {
		return errors.New("release MBID is invalid")
	}
	if originalID != CoverArtOriginalUnresolvedFront {
		if _, ok := canonicalCoverArtArchiveImageID(originalID); !ok {
			return errors.New("original image ID is invalid")
		}
	}
	if token == uuid.Nil {
		return errors.New("claim token is invalid")
	}
	return nil
}
