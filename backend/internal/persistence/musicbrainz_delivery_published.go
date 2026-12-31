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

type publishedInputs struct {
	album         PublishedAlbum
	digest        string
	releaseMisses map[string]bool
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
	return d.transaction(ctx, false, func(tx bun.Tx) error {
		return writeCurrentMatchingRow(ctx, tx, "retain published search",
			`UPDATE catalog_search_schedule SET retry_after=GREATEST(retry_after,
				clock_timestamp()+? * interval '1 microsecond'+interval '15 minutes')
			WHERE release_id=? AND code='musicbrainz' AND delivery_id=? AND mb_river_job_id=?
			AND NOT edition_reserved AND retry_after>clock_timestamp()`,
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
	provider, err := lockPublishedSearch(ctx, tx, args, time.Now())
	if err != nil {
		return err
	}
	if admission {
		// Follow publication's lock order. CURRENT can change after Replay
		// while a request waits for the transport's admission gates.
		input, ok := ctx.Value(publishedInputsKey{}).(publishedInputs)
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
	return lockPublishedReservation(ctx, tx, args, jobID, false)
}

func lockPublishedReservation(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, jobID int64, noWait bool) error {
	query := `SELECT delivery_id FROM catalog_search_schedule
		WHERE release_id=? AND code='musicbrainz' AND delivery_id=? AND source_id=? AND configuration_identity=?
		AND mb_river_job_id=? AND retry_after>clock_timestamp() AND NOT edition_reserved FOR UPDATE`
	if noWait {
		query += " NOWAIT"
	}
	var id uuid.UUID
	err := tx.NewRaw(query, args.ReleaseID, args.DeliveryID, args.SourceID, args.ConfigurationIdentity, jobID).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	return err
}

// Handoff preserves the logical delivery. After CURRENT, freeze its physical
// owner and execution in handoff order, before scoring or applying even a miss.
// Keep NOWAIT errors retryable. Only a committed change makes this work stale.
func lockPublishedExecution(ctx context.Context, tx bun.Tx, args PublishedSearchArgs) (*int64, error) {
	d, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	if d == nil || args.Code != "musicbrainz" || args.LocalChanges || args.EditionEvent != uuid.Nil || args.DeliveryID == uuid.Nil {
		return nil, nil
	}
	j := d.job
	bound, ok := d.args.(*PublishedSearchArgs)
	if !ok || bound == nil || *bound != args || j == nil || j.AttemptedAt == nil || j.Queue != MusicBrainzFetchQueue || j.Kind != args.Kind() {
		return nil, ErrMusicBrainzDeliveryJournal
	}
	if err := lockPublishedReservation(ctx, tx, args, j.ID, true); err != nil {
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
