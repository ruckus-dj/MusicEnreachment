package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

type publishedInputsKey struct{}

type publishedSettlementKey struct{}

type publishedSettlement struct {
	fingerprint string
	attempt     int
}

type publishedInputs struct {
	album         PublishedAlbum
	digest        string
	releaseMisses map[string]bool
	retaining     bool
}

type publishedReleaseKey struct{}

// Each execution walks the plan again. Only the album stage that consumed
// this exact lookup as a miss can authorize continuing past its saved 404.
func WithPublishedReleaseLookup(ctx context.Context) (context.Context, func()) {
	input, ok := ctx.Value(publishedInputsKey{}).(publishedInputs)
	if !ok {
		return ctx, func() {}
	}
	var fingerprint string
	return context.WithValue(ctx, publishedReleaseKey{}, &fingerprint), func() {
		if fingerprint != "" {
			input.releaseMisses[fingerprint] = true
		}
	}
}

// Pin the same inputs as validatePublishedInputs across physical deliveries.
// Only the digest enters the journal. Completion still validates CURRENT.
func WithPublishedSearchInputs(ctx context.Context, album PublishedAlbum) (context.Context, error) {
	if !musicbrainz.HasDelivery(ctx) {
		return ctx, nil
	}
	captures, err := matchingLocalRecheckCaptureDigest(album.Captures)
	if err != nil {
		return ctx, err
	}
	raw, err := json.Marshal([]any{album.editionInputs, album.Positions, album.Generations, album.Threshold, captures})
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, publishedInputsKey{}, publishedInputs{
		album: album, digest: fmt.Sprintf("%x", sha256.Sum256(raw)), releaseMisses: make(map[string]bool),
	}), nil
}

// Only at the start of an execution, after the initial RR read.
// Never wait for the competitor that caused the first NOWAIT
// failure. Score, completion and send lock the owner again before acting.
func (d *musicBrainzDelivery) recoverPublishedPageOwner(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, album PublishedAlbum, now time.Time, live bool) error {
	bound, _ := d.args.(*PublishedSearchArgs)
	if bound == nil || *bound != args || args.EditionEvent != uuid.Nil || args.LocalChanges {
		return ErrIncomingMatchConflict
	}
	ctx, err := WithPublishedSearchInputs(ctx, album)
	if err != nil {
		return err
	}
	input, _ := ctx.Value(publishedInputsKey{}).(publishedInputs)
	checkpoint, err := d.lockPublishedCheckpoint(ctx, tx, args, input)
	if err != nil {
		return err
	}
	if !checkpoint {
		if live {
			return nil // No accepted page or spent transport attempt. Never extend.
		}
		return ErrIncomingMatchConflict
	}
	j := d.job
	until := j.AttemptedAt.Add(15 * time.Minute)
	if !until.After(now) {
		if err := checkPublishedWorkerDeadline(ctx); err != nil {
			return err
		}
	}
	// A matching digest only proves the RR snapshot. Reject a concurrent
	// replacement of CURRENT before extending this physical reservation.
	// Never queue behind a publisher while holding the job and schedule.
	if err := lockMatchingAlbumRowsNowait(ctx, tx, []uuid.UUID{args.ReleaseID}); err != nil {
		return matchingDestinationError(err)
	}
	// Bun implements nested transactions with savepoints. An enclosing
	// RR transaction cannot see a new position, even after locking its parent.
	var fresh bool
	if err := tx.NewRaw(`SELECT current_setting('transaction_isolation')='read committed'`).Scan(ctx, &fresh); err != nil {
		return err
	}
	if !fresh {
		return ErrIncomingMatchConflict
	}
	if err := validatePublishedInputs(ctx, tx, args.ReleaseID, album); err != nil {
		return err
	}
	// Never slide the lease for a delayed execution. The scheduler already
	// protects this checkpoint, and every effect locks its exact owner again.
	if !until.After(now) {
		return nil
	}
	return writeCurrentMatchingRow(ctx, tx, "recover published search",
		`UPDATE catalog_search_schedule SET retry_after=? WHERE release_id=? AND code='musicbrainz'
		AND delivery_id=? AND mb_river_job_id=? AND retry_after<?`,
		until, args.ReleaseID, args.DeliveryID, j.ID, until)
}

// River starts the bounded worker context after claiming the job. The
// scheduler's timestamp can expire first. Time alone never proves ownership.
func checkPublishedWorkerDeadline(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	left := time.Until(deadline)
	if !ok || left > 15*time.Minute {
		return ErrIncomingMatchConflict
	}
	// Cancellation is retryable. Never translate it to a stale-owner ACK.
	if left <= 0 {
		return context.DeadlineExceeded
	}
	return nil
}

func (d *musicBrainzDelivery) lockPublishedCheckpoint(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, input publishedInputs) (bool, error) {
	j := d.job
	var scope, digest string
	var checkpoint bool
	// The previous provider_source can survive an endpoint change.
	err := tx.NewRaw(`SELECT COALESCE(j.metadata->>'mb_scope',''),encode(sha256(convert_to(j.args::text,'UTF8')),'hex'),`+publishedCheckpoint+`
		FROM catalog_search_schedule s JOIN river_job j ON j.id=s.mb_river_job_id
		JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
		WHERE s.release_id=? AND s.delivery_id=? AND j.id=? AND j.args=?::jsonb
		AND j.state='running' AND j.attempt=? AND j.attempted_at=? AND `+publishedLiveOwner+`
		FOR SHARE OF a NOWAIT FOR UPDATE OF s,j NOWAIT`,
		args.ReleaseID, args.DeliveryID, j.ID, string(j.EncodedArgs), j.Attempt, j.AttemptedAt).Scan(ctx, &scope, &digest, &checkpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrIncomingMatchConflict
	}
	if err != nil {
		return false, err
	}
	if checkpoint && (input.digest == "" || scope != musicBrainzScope(args.Kind(), digest, args.ConfigurationIdentity, input.digest)) {
		return false, ErrIncomingMatchConflict
	}
	return checkpoint, nil
}

// Both writes follow the locked schedule, live stamp and input checks in
// this transaction. Handoff has marked the predecessor completed by now,
// but it still owns the locked schedule until the successor is linked.
const publishedTransferLease = `(retry_after>clock_timestamp() OR EXISTS (
	SELECT FROM river_job j WHERE j.id=catalog_search_schedule.mb_river_job_id AND ` + publishedCheckpoint + `))`

// RetainPublishedSearch extends the same live reservation across a River
// snooze. Use the replay fence: a saved 404 may not have been consumed yet.
// No new request is reserved and no accepted page is changed.
func RetainPublishedSearch(ctx context.Context, args PublishedSearchArgs, wait time.Duration) error {
	d, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	if d == nil || wait <= 0 {
		return ErrMusicBrainzDeliveryJournal
	}
	bound, _ := d.args.(*PublishedSearchArgs)
	if bound == nil || *bound != args {
		return ErrMusicBrainzDeliveryJournal
	}
	// Recheck CURRENT as for a send, but keep the journal's replay fence:
	// yielding does not consume, or require consumption of, a saved 404.
	input, ok := ctx.Value(publishedInputsKey{}).(publishedInputs)
	if !ok {
		return ErrMusicBrainzDeliveryJournal
	}
	input.retaining = true
	ctx = context.WithValue(ctx, publishedInputsKey{}, input)
	return d.transaction(ctx, false, func(tx bun.Tx) error {
		return writeCurrentMatchingRow(ctx, tx, "retain published search",
			`UPDATE catalog_search_schedule SET retry_after=GREATEST(retry_after,
				clock_timestamp()+? * interval '1 microsecond'+interval '15 minutes')
			WHERE release_id=? AND code='musicbrainz' AND delivery_id=? AND mb_river_job_id=?
			AND NOT edition_reserved AND `+publishedTransferLease,
			wait.Microseconds(), args.ReleaseID, args.DeliveryID, d.job.ID)
	})
}

func lockPublishedDelivery(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, jobID int64, admission bool) error {
	if args.Code != "musicbrainz" || args.LocalChanges || args.EditionEvent != uuid.Nil || args.DeliveryID == uuid.Nil {
		return ErrMusicBrainzDeliveryJournal
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return err
	}
	if sent, ok := ctx.Value(publishedSettlementKey{}).(publishedSettlement); ok && !admission {
		// Expiry can race the wire. A reserved request needs its own proof.
		// Bridge to transfer or local processing from settlement, since
		// River can start its worker timeout after attempted_at. Only the
		// reserved -> outcome CAS may do this once, never a replay.
		// The River stamp and the request CAS are checked again in this
		// transaction. Any lost claim rolls back the lease with the result.
		if _, _, err := publishedSearchLease(ctx, tx, args, time.Now()); err != nil {
			return err
		}
		var id int64
		err := tx.NewRaw(`UPDATE catalog_search_schedule s
			SET retry_after=GREATEST(s.retry_after,clock_timestamp()+interval '15 minutes')
			FROM river_job j, provider_musicbrainz_delivery page
			WHERE s.release_id=? AND s.delivery_id=? AND j.id=?
			AND page.fingerprint=? AND page.attempts=? AND `+publishedLiveOwner+`
			AND `+publishedInFlight+` RETURNING j.id`,
			args.ReleaseID, args.DeliveryID, jobID, sent.fingerprint, sent.attempt).Scan(ctx, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		return err
	}
	provider, err := lockPublishedSearch(ctx, tx, args, time.Now())
	if err != nil {
		return err
	}
	input, ok := ctx.Value(publishedInputsKey{}).(publishedInputs)
	if admission || input.retaining {
		// Follow publication's lock order. CURRENT can change after Replay
		// while a request waits for the transport's admission gates.
		if !ok {
			return ErrMusicBrainzDeliveryJournal
		}
		var trace publishedTrace
		ctx := context.WithValue(ctx, publishedTraceKey{}, &trace)
		if err := (publishedDestinations{albums: []uuid.UUID{args.ReleaseID}}).lock(ctx, tx, provider); err != nil {
			trace.log(ctx, nil, "provider_admission", err)
			return err
		}
		if _, err := lockPublishedSearch(ctx, tx, args, time.Now()); err != nil {
			return err
		}
		if err := validatePublishedInputs(ctx, tx, args.ReleaseID, input.album); err != nil {
			trace.log(ctx, nil, "provider_admission", err)
			return err
		}
	}
	return lockPublishedReservation(ctx, tx, args, jobID, time.Now(), false)
}

func lockPublishedReservation(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, jobID int64, now time.Time, noWait bool) error {
	query := `SELECT retry_after>clock_timestamp() AND retry_after>? FROM catalog_search_schedule
		WHERE release_id=? AND code='musicbrainz' AND delivery_id=? AND source_id=? AND configuration_identity=?
		AND mb_river_job_id=? AND NOT edition_reserved FOR UPDATE`
	if noWait {
		query += " NOWAIT"
	}
	var live bool
	err := tx.NewRaw(query, now, args.ReleaseID, args.DeliveryID, args.SourceID, args.ConfigurationIdentity, jobID).Scan(ctx, &live)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	if err != nil || live {
		return err
	}
	d, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	input, ok := ctx.Value(publishedInputsKey{}).(publishedInputs)
	if err := checkPublishedWorkerDeadline(ctx); err != nil {
		return err
	}
	if !ok || d == nil || d.job == nil || d.job.ID != jobID || d.job.AttemptedAt == nil {
		return ErrIncomingMatchConflict
	}
	checkpoint, err := d.lockPublishedCheckpoint(ctx, tx, args, input)
	if err == nil && !checkpoint {
		return ErrIncomingMatchConflict
	}
	return err
}

// Handoff preserves the logical delivery. After CURRENT, freeze its physical
// owner and execution in handoff order, before scoring or applying even a miss.
// Keep NOWAIT errors retryable. Only a committed change makes this work stale.
func lockPublishedExecution(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, now time.Time) (*int64, error) {
	d, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	if d == nil || args.Code != "musicbrainz" || args.LocalChanges || args.EditionEvent != uuid.Nil || args.DeliveryID == uuid.Nil {
		return nil, nil
	}
	j := d.job
	bound, ok := d.args.(*PublishedSearchArgs)
	if !ok || bound == nil || *bound != args || j == nil || j.AttemptedAt == nil || j.Queue != MusicBrainzFetchQueue || j.Kind != args.Kind() {
		return nil, ErrMusicBrainzDeliveryJournal
	}
	if err := lockPublishedReservation(ctx, tx, args, j.ID, now, true); err != nil {
		publishedLockFailure(ctx, "schedule_nowait", err)
		return nil, err
	}
	var id int64
	err := tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND queue=? AND kind=? AND args=?::jsonb
		AND state='running' AND attempt=? AND attempted_at=?
		AND NOT jsonb_exists(metadata,'cancel_attempted_at') AND NOT jsonb_exists(metadata,'mb_successor')
		FOR UPDATE NOWAIT`, j.ID, j.Queue, j.Kind, string(j.EncodedArgs), j.Attempt, j.AttemptedAt).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrIncomingMatchConflict
	}
	if err != nil {
		publishedLockFailure(ctx, "river_nowait", err)
	}
	return &id, err
}
