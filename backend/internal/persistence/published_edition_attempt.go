package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var ErrEditionScoreBlocked = errors.New("published edition scoring already failed on these inputs")

// ErrEditionInterrupted is returned only at a direct parent cancellation
// check in the in-memory scorer. An arbitrary scorer error can race cancellation.
var ErrEditionInterrupted = fmt.Errorf("published edition interrupted: %w", context.Canceled)

type editionAttempt struct {
	release    uuid.UUID
	key, scope string
	inputs     string
	previous   string
	staleScope bool
	failure    error
	cancel     context.CancelFunc
	stopCancel func() bool
}

// database/sql normally rolls back as soon as the caller expires. Keep that
// behaviour except while scoring, so a timeout can commit only its failure.
// All reads, scoring and application still receive the original context.
func runEditionTx(ctx context.Context, db bun.IDB, opts *sql.TxOptions, run func(bun.Tx, *editionAttempt) error) error {
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	a := editionAttempt{cancel: cancel, stopCancel: context.AfterFunc(ctx, cancel)}
	defer func() { a.stopCancel() }()
	var timer *time.Timer
	err := db.RunInTx(lifetime, opts, func(_ context.Context, tx bun.Tx) error {
		err := run(tx, &a)
		if a.failure == nil {
			if err != nil {
				return err
			}
			if a.inputs != "" && (a.previous != "" || a.staleScope) {
				if _, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule s SET failed_edition_inputs=(`+currentEditionFailures+`)-?::text
					WHERE release_id=? AND code='musicbrainz' AND COALESCE(failed_edition_inputs->>?, '')=?`,
					a.scope, a.key, a.release, a.key, a.previous); err != nil {
					return err
				}
			}
			return ctx.Err()
		}
		timer = time.AfterFunc(5*time.Second, cancel)
		if _, err := tx.ExecContext(lifetime, "ROLLBACK TO SAVEPOINT edition_inputs"); err != nil {
			return err
		}
		return a.record(lifetime, tx)
	})
	if timer != nil {
		timer.Stop()
	}
	if a.failure != nil {
		if err != nil {
			return errors.Join(a.failure, fmt.Errorf("persist published edition failure: %w", err))
		}
		return fmt.Errorf("%w: %w", ErrEditionScoreBlocked, a.failure)
	}
	return err
}

const currentEditionFailures = `COALESCE((SELECT jsonb_object_agg(k,v)
	FROM jsonb_each_text(s.failed_edition_inputs) e(k,v) WHERE starts_with(v,?)), '{}'::jsonb)`

const ensureEditionSchedule = `INSERT INTO catalog_search_schedule (release_id,code,first_seen_at)
	SELECT target.release_id,'musicbrainz',(` + firstPublishedAtSQL + `)
	FROM (SELECT ?::uuid AS release_id) target WHERE true
	ON CONFLICT (release_id,code) DO NOTHING`

// Keep the exact row locked through scoring and failure commit. NOWAIT
// rejects an active writer. Under SERIALIZABLE a change committed since the
// snapshot raises 40001 here, before any trial. Only creation can encounter
// an invisible unique-index entry, so bound that wait separately.
func (a *editionAttempt) lockSchedule(ctx context.Context, tx bun.Tx) error {
	lock := func() error {
		return tx.NewRaw(`SELECT COALESCE(failed_edition_inputs->>?, ''),
			EXISTS (SELECT FROM jsonb_each_text(failed_edition_inputs) e WHERE NOT starts_with(e.value,?))
			FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz' FOR UPDATE NOWAIT`,
			a.key, a.scope, a.release).Scan(ctx, &a.previous, &a.staleScope)
	}
	if err := lock(); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := withMetadataCAS(ctx, tx, func() error {
		_, err := tx.ExecContext(ctx, ensureEditionSchedule, a.release)
		return err
	}); err != nil {
		return err
	}
	return lock()
}

func (a *editionAttempt) score(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, delta MusicBrainzEditionDelta, album PublishedAlbum, score PublishedChangeScorer) (PublishedSearchResult, error) {
	a.release = args.ReleaseID
	a.key = delta.Kind + ":" + delta.ListMBID
	a.scope = fmt.Sprintf("%s:%x:", args.SourceID, sha256.Sum256([]byte(args.ConfigurationIdentity)))
	album.AdmitEdition = func(digest string) error {
		if _, err := tx.ExecContext(ctx, "SAVEPOINT edition_schedule"); err != nil {
			return err
		}
		if err := a.lockSchedule(ctx, tx); err != nil {
			return err
		}
		if a.previous == a.scope+digest {
			return ErrEditionScoreBlocked
		}
		// Preparation is read-only on this path. Enrichment writes always
		// defer before admission. Rolling back scoring retains the row lock.
		if _, err := tx.ExecContext(ctx, "SAVEPOINT edition_inputs"); err != nil {
			return err
		}
		if !a.stopCancel() || ctx.Err() != nil {
			return ctx.Err()
		}
		a.inputs = a.scope + digest
		return nil
	}
	result, err := score(ctx, "musicbrainz", album)
	if a.inputs != "" {
		if err != nil {
			if err != ErrEditionInterrupted || ctx.Err() != context.Canceled {
				a.failure = err
			}
			return result, err
		}
		a.stopCancel = context.AfterFunc(ctx, a.cancel)
		if err := ctx.Err(); err != nil {
			return result, err
		}
		// Drop the reservation (including any provisional insert) before
		// taking CURRENT locks. The list still serializes this comparison.
		_, err = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT edition_schedule")
	}
	return result, err
}

func (a *editionAttempt) record(ctx context.Context, tx bun.Tx) error {
	return writeCurrentMatchingRow(ctx, tx, "record published edition failure",
		`UPDATE catalog_search_schedule s SET failed_edition_inputs=`+currentEditionFailures+` || jsonb_build_object(?::text,?::text)
		WHERE release_id=? AND code='musicbrainz' AND COALESCE(failed_edition_inputs->>?, '')=?`,
		a.scope, a.key, a.inputs, a.release, a.key, a.previous)
}
