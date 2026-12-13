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
)

// CoverArtOriginalRequestBusyError defers a competing request until the live
// claim can expire. A reused token without a live claimant has no expiry.
type CoverArtOriginalRequestBusyError struct {
	ExpiresAt time.Time
}

func (CoverArtOriginalRequestBusyError) Error() string { return ErrCoverArtOriginalRequestBusy.Error() }
func (CoverArtOriginalRequestBusyError) Unwrap() error { return ErrCoverArtOriginalRequestBusy }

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
		// Seed only a new budget's high-water mark, not its request count.
		// A later TTL cleanup or representation change must not reinitialize it.
		if _, err := tx.NewRaw(`INSERT INTO cover_art_original_request_budget
			(release_mbid, original_id, representation_mime, representation_etag,
			 representation_total_bytes, confirmed_prefix_bytes)
			SELECT ?::uuid, ?, prefix.mime, prefix.etag, prefix.total_size_bytes, COALESCE(prefix.size, 0)
			FROM (VALUES (1)) AS seed(dummy)
			LEFT JOIN LATERAL (
				SELECT mime, etag, total_size_bytes, octet_length(data) AS size
				FROM cover_art_archive_resume
				WHERE release_mbid=? AND image_id=?
				  AND updated_at > statement_timestamp() - (? * interval '1 second')
				  AND octet_length(etag) BETWEEN 3 AND 252
				  AND etag COLLATE "C" ~ '^"[^"[:cntrl:] ]+"$'
				ORDER BY updated_at DESC, mime LIMIT 1
			) AS prefix ON true
			WHERE NOT EXISTS (SELECT 1 FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id=?)
			ON CONFLICT (release_mbid, original_id) DO NOTHING`,
			release, originalID, release, originalID, int64(CoverArtArchiveResumeTTL/time.Second), release, originalID).Exec(ctx); err != nil {
			return fmt.Errorf("initialize budget: %w", err)
		}

		var count int
		var state string
		var lease, retryAt *time.Time
		var now time.Time
		// Read the wall clock in the outer query, after obtaining the row
		// lock, so waiting for another process cannot freeze the lease clock.
		if err := tx.NewRaw(`SELECT request_count, state, claim_expires_at, retry_at, clock_timestamp()
			FROM (
				SELECT request_count, state, claim_expires_at, retry_at
				FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=? FOR UPDATE
			) AS budget`, release, originalID).Scan(ctx, &count, &state, &lease, &retryAt, &now); err != nil {
			return fmt.Errorf("lock budget: %w", err)
		}
		if lease != nil && !lease.After(now) {
			// The charge was committed before dispatch. Loss of the claimant
			// is not evidence that it failed to send, so never refund here.
			reason := "claim_expired"
			if count == CoverArtOriginalMaxRequests {
				state, reason = "exhausted", "request_limit"
			}
			if _, err := tx.NewRaw(`UPDATE cover_art_original_request_budget
				SET claim_expires_at=NULL, state=?, reason=?
				WHERE release_mbid=? AND original_id=?`, state, reason, release, originalID).Exec(ctx); err != nil {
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
			blocked = ErrCoverArtOriginalRequestNotDue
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

// FinishCoverArtOriginalRequest settles only an exact, still-live claim.
// Duplicate, stale and unknown tokens are no-ops, including on a retry after an
// ambiguous commit. Refund only a verified redirect hop or proven non-dispatch.
// Success means a complete, verified result has been stored, not just received.
func (repository *LibraryRepository) FinishCoverArtOriginalRequest(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, disposition CoverArtOriginalRequestDisposition) error {
	if err := validateCoverArtOriginalRequestKey(release, originalID, token); err != nil {
		return fmt.Errorf("finish cover art original request: %w", err)
	}
	var refund bool
	switch disposition {
	case CoverArtOriginalRequestConsumed, CoverArtOriginalRequestSucceeded:
	case CoverArtOriginalRequestRedirect, CoverArtOriginalRequestNotDispatched:
		refund = true
	default:
		return errors.New("finish cover art original request: invalid disposition")
	}

	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var claim int
		err := tx.NewRaw(`SELECT 1 FROM cover_art_original_request_budget
			WHERE release_mbid=? AND original_id=? AND claim_token=? AND claim_expires_at IS NOT NULL
			FOR UPDATE`, release, originalID, token).Scan(ctx, &claim)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock claim: %w", err)
		}
		// The lease test runs after locking, not before a potentially long row
		// lock wait. A late finisher cannot refund or change the newer budget.
		succeeded := disposition == CoverArtOriginalRequestSucceeded
		_, err = tx.NewRaw(`UPDATE cover_art_original_request_budget
			SET claim_expires_at=NULL,
			    request_count=request_count - CASE WHEN ? THEN 1 ELSE 0 END,
			    state=CASE WHEN ? THEN 'succeeded' WHEN NOT ? AND request_count=? THEN 'exhausted' ELSE state END,
			    retry_at=CASE WHEN ? THEN NULL ELSE retry_at END,
			    reason=CASE WHEN ? THEN NULL WHEN NOT ? AND request_count=? THEN 'request_limit' ELSE reason END
			WHERE release_mbid=? AND original_id=? AND claim_token=? AND claim_expires_at > clock_timestamp()`,
			refund, succeeded, refund, CoverArtOriginalMaxRequests, succeeded, succeeded,
			refund, CoverArtOriginalMaxRequests, release, originalID, token).Exec(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("finish cover art original request: %w", err)
	}
	return nil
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
