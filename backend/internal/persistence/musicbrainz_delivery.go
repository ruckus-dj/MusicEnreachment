package persistence

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

var ErrMusicBrainzDeliveryJournal = errors.New("MusicBrainz delivery checkpoint unavailable")

type mandatoryReservationKey struct{}

func WithMandatoryArtistReservation(ctx context.Context, fence ProviderDeliveryFence) context.Context {
	return context.WithValue(ctx, mandatoryReservationKey{}, fence)
}

// Keep the driver error available to errors.Is without exposing SQL arguments.
type deliveryJournalError struct{ cause error }

func (deliveryJournalError) Error() string { return ErrMusicBrainzDeliveryJournal.Error() }
func (e deliveryJournalError) Unwrap() []error {
	return []error{ErrMusicBrainzDeliveryJournal, e.cause}
}

type musicBrainzDelivery struct {
	db     *bun.DB
	client RiverInserter
	job    *rivertype.JobRow
	args   river.JobArgs
	owner  musicBrainzOwner
	retry  mandatoryArtistSearchRetry
}

func NewMusicBrainzDelivery(db *bun.DB, client RiverInserter, job *rivertype.JobRow, args river.JobArgs) musicbrainz.DeliveryExecutor {
	return &musicBrainzDelivery{db: db, client: client, job: job, args: args}
}

func (d *musicBrainzDelivery) transaction(ctx context.Context, apply func(bun.Tx) error) error {
	err := d.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := d.lock(ctx, tx); err != nil {
			return err
		}
		return apply(tx)
	})
	if err != nil && !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		return deliveryJournalError{err}
	}
	return err
}

func (d *musicBrainzDelivery) Replay(ctx context.Context, req musicbrainz.DeliveryRequest) (*musicbrainz.DeliveryOutcome, error) {
	var result *musicbrainz.DeliveryOutcome
	t := deliveryTickets(ctx)
	err := d.transaction(ctx, func(tx bun.Tx) error {
		var out musicbrainz.DeliveryOutcome
		var state string
		var due bool
		var authority []byte
		var retryAfter, fetched sql.NullTime
		err := tx.NewRaw(`SELECT state,attempts,reason,status,payload,COALESCE(replacement::text,''),retry_after,unavailable,authority,fetched_at,
			COALESCE(scheduled_at<=clock_timestamp(),false)
			FROM provider_musicbrainz_delivery WHERE obligation=? AND fingerprint=?`,
			d.owner.scope, req.Fingerprint).Scan(ctx, &state, &out.Attempt, &out.Reason, &out.Status, &out.Payload,
			&out.Replacement, &retryAfter, &out.Unavailable, &authority, &fetched, &due)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch state {
		case "complete", "failed":
			if err := t.restore(authority, fetched.Time); err != nil {
				return err
			}
			out.RetryAfter = retryAfter.Time
			result = &out
		case "pending":
			if !due || out.Attempt >= req.MaxAttempts {
				return ErrMusicBrainzDeliveryJournal
			}
		default:
			// A crash after reservation is not proof of a transport failure.
			return ErrMusicBrainzDeliveryJournal
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if t != nil {
		if t.probeReleases != nil && result == nil {
			// A persisted probe claim alone never authorizes another GET.
			return nil, musicbrainz.ErrTemporarilyUnavailable
		}
		t.obligation, t.fingerprint = d.owner.scope, req.Fingerprint
	}
	return result, nil
}

func (d *musicBrainzDelivery) ReserveAttempt(ctx context.Context, req musicbrainz.DeliveryRequest) (int, error) {
	var attempt int
	err := d.transaction(ctx, func(tx bun.Tx) error {
		if req.MaxAttempts < 1 || req.MaxAttempts > MusicBrainzLookupAttemptLimit {
			return ErrMusicBrainzDeliveryJournal
		}
		initial := 1
		if d.owner.mandatory {
			fence, ok := ctx.Value(mandatoryReservationKey{}).(ProviderDeliveryFence)
			if !ok || fence.OperationID != d.owner.id || fence.Attempt != d.owner.attempt ||
				fence.RiverJobID != d.job.ID || fence.ExecutionEpoch != d.owner.epoch {
				return ErrMandatoryArtistSearchStale
			}
			// Bun nests RunInTx on a Tx as a savepoint. Both debits commit together.
			cache := ProviderCacheRepository{db: tx}
			count, err := cache.ReserveMandatoryArtistSearchAttempt(ctx, fence)
			if err != nil {
				return err
			}
			initial = count
		}
		t := deliveryTickets(ctx)
		if t != nil {
			if t.probeReleases != nil {
				return ErrMusicBrainzDeliveryJournal
			}
			if d.owner.mandatory {
				t.ChargedEpoch = d.owner.epoch
			}
			// Discovery has no response-cache row. Reserve its order before
			// dispatch, including release summaries served by a lookup.
			if t.Revision == 0 && len(t.Orders) == 0 {
				if err := tx.NewRaw(`SELECT nextval('provider_fetch_order_seq')`).Scan(ctx, &t.DiscoveryOrder); err != nil {
					return err
				}
			}
		}
		authority, err := t.snapshot()
		if err != nil {
			return err
		}
		err = tx.NewRaw(`INSERT INTO provider_musicbrainz_delivery AS j
			(obligation,fingerprint,job_id,river_attempt,attempted_at,attempts,state,reason,authority)
			VALUES (?,?,?,?,?,?,'reserved','reserved',?::jsonb)
			ON CONFLICT (obligation,fingerprint) DO UPDATE SET
				job_id=excluded.job_id,river_attempt=excluded.river_attempt,attempted_at=excluded.attempted_at,
				authority=excluded.authority,attempts=j.attempts+1,state='reserved',reason='reserved',scheduled_at=NULL,retry_after=NULL,unavailable=false
			WHERE j.state='pending' AND j.attempts<? AND j.scheduled_at<=clock_timestamp()
			RETURNING attempts`, d.owner.scope, req.Fingerprint, d.job.ID, d.job.Attempt, d.job.AttemptedAt,
			initial, authority, req.MaxAttempts).Scan(ctx, &attempt)
		if err != nil {
			return err
		}
		if attempt > req.MaxAttempts || d.owner.mandatory && initial != attempt {
			return ErrMusicBrainzDeliveryJournal
		}
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			return err
		}
		if args, ok := d.args.(*MusicBrainzCatalogEntityArgs); ok && args.TTL && len(args.RecordingIDs) != 0 &&
			req.Kind == "release_recording_browse" && attempt == 1 {
			if err := rememberTTLRecordingBrowse(ctx, tx, *args, d.owner.root); err != nil {
				return err
			}
		}
		if !req.Deadline.IsZero() && !time.Now().Before(req.Deadline) {
			return musicbrainz.ErrDeliveryDeadline
		}
		return ctx.Err()
	})
	if err != nil {
		return 0, err
	}
	return attempt, nil
}

func (d *musicBrainzDelivery) Complete(ctx context.Context, req musicbrainz.DeliveryRequest, out musicbrainz.DeliveryOutcome) error {
	return d.finish(ctx, req, out, "complete", nil)
}

func (d *musicBrainzDelivery) Fail(ctx context.Context, req musicbrainz.DeliveryRequest, out musicbrainz.DeliveryOutcome) error {
	return d.finish(ctx, req, out, "failed", nil)
}

func (d *musicBrainzDelivery) Retry(ctx context.Context, req musicbrainz.DeliveryRequest, out musicbrainz.DeliveryOutcome, at time.Time) error {
	if at.IsZero() || out.Status != 0 || out.Attempt >= req.MaxAttempts ||
		out.Attempt > 0 && out.Reason != "network_failure" && out.Reason != "http_deadline" ||
		!req.Deadline.IsZero() && !at.Before(req.Deadline) {
		return ErrMusicBrainzDeliveryJournal
	}
	return retryProviderDBRollback(ctx, func() error {
		return d.finish(ctx, req, out, "pending", &at)
	})
}

func (d *musicBrainzDelivery) finish(ctx context.Context, req musicbrainz.DeliveryRequest, out musicbrainz.DeliveryOutcome, state string, at *time.Time) error {
	if out.Attempt > 0 {
		// Record a dispatched outcome even when the network context expired.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	return d.transaction(ctx, func(tx bun.Tx) error {
		var next int64
		if at != nil {
			id, err := d.handoff(ctx, tx, *at)
			if err != nil {
				return err
			}
			next = id
		}
		if out.Attempt == 0 {
			if at == nil || out.Reason != "continuation" && out.Reason != "cooldown" {
				return ErrMusicBrainzDeliveryJournal
			}
			return writeCurrentMatchingRow(ctx, tx, "schedule unsent request",
				`INSERT INTO provider_musicbrainz_delivery AS j
				(obligation,fingerprint,job_id,river_attempt,attempted_at,attempts,state,reason,scheduled_at)
				VALUES (?,?,?,?,?,0,'pending',?,?)
				ON CONFLICT (obligation,fingerprint) DO UPDATE SET job_id=excluded.job_id,
					reason=excluded.reason,scheduled_at=GREATEST(j.scheduled_at,excluded.scheduled_at)
				WHERE j.state='pending'`, d.owner.scope, req.Fingerprint, next, d.job.Attempt, d.job.AttemptedAt, out.Reason, at)
		}
		var retryAfter *time.Time
		if !out.RetryAfter.IsZero() {
			retryAfter = &out.RetryAfter
		}
		// Native parameters keep successful response bytes out of Bun query logs.
		var fetched time.Time
		err := tx.Tx.QueryRowContext(ctx, `UPDATE provider_musicbrainz_delivery SET state=$1,reason=$2,status=$3,payload=$4,unavailable=$5,
				replacement=NULLIF($6,'')::uuid,retry_after=$7,scheduled_at=$8,job_id=COALESCE(NULLIF($9::bigint,0),job_id),
				fetched_at=clock_timestamp()
			WHERE obligation=$10 AND fingerprint=$11 AND state='reserved' AND attempts=$12
				AND job_id=$13 AND river_attempt=$14 AND attempted_at=$15 RETURNING fetched_at`,
			state, out.Reason, out.Status, out.Payload, out.Unavailable, out.Replacement, retryAfter, at, next,
			d.owner.scope, req.Fingerprint, out.Attempt, d.job.ID, d.job.Attempt, d.job.AttemptedAt).Scan(&fetched)
		if t := deliveryTickets(ctx); t != nil && err == nil {
			t.fetched = fetched
		}
		return err
	})
}
