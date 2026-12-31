package persistence

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var ErrEditionScoreBlocked = errors.New("published edition scoring already failed on these inputs")

// ErrEditionInterrupted is returned only at a direct parent cancellation
// check in the in-memory scorer. An arbitrary scorer error can race cancellation.
var ErrEditionInterrupted = fmt.Errorf("published edition interrupted: %w", context.Canceled)

var ErrEditionOutcomeWrite = errors.New("persist published edition outcome")
var errEditionReplay = errors.New("reuse published edition score")
var errEditionFailed = errors.New("published edition scorer failed")

// A fresh version distinguishes A after A -> B -> A from the original A.
// Delivery changes and replays never advance it.
type editionMiss struct {
	Inputs  string `json:"inputs"`
	Version string `json:"version"`
}

type editionOutcome struct {
	Inputs string                             `json:"inputs"`
	Scope  string                             `json:"scope,omitempty"`
	Target uuid.UUID                          `json:"target,omitzero"`
	Pairs  []MatchingLayoutDecisionAssignment `json:"pairs,omitempty"`
}

const editionOutcomeTimeout = 5 * time.Second

type editionAttempt struct {
	args       PublishedSearchArgs
	key        string
	previous   string
	lastMiss   editionMiss
	pending    string
	now        time.Time
	outcome    editionOutcome
	keepPairs  bool
	miss       bool
	replayed   bool
	released   bool
	failure    error
	outer      *secondaryAnchor
	lifetime   context.Context
	cancel     context.CancelFunc
	stopCancel func() bool
}

// Keep cancellation on all application statements. After a completed miss,
// leave the transaction alive long enough to undo application and commit
// just the score. Positive trials still reconnect cancellation immediately.
func runEditionTx(ctx context.Context, db bun.IDB, opts *sql.TxOptions, run func(bun.Tx, *editionAttempt) error) error {
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	a := editionAttempt{lifetime: lifetime, cancel: cancel, stopCancel: context.AfterFunc(ctx, cancel)}
	defer func() { a.stopCancel() }()
	var timer *time.Timer
	var rejected error
	err := db.RunInTx(lifetime, opts, func(_ context.Context, tx bun.Tx) error {
		err := run(tx, &a)
		if a.failure == nil {
			if err == nil {
				err = ctx.Err()
			}
			if err == nil {
				if writeErr := a.finish(ctx, tx); writeErr != nil {
					err = fmt.Errorf("%w: %w", ErrEditionOutcomeWrite, writeErr)
				}
			}
			if !a.miss {
				if err != nil {
					return err
				}
				return ctx.Err()
			}
			if err == nil && ctx.Err() == nil {
				a.stopCancel()
				a.stopCancel = context.AfterFunc(ctx, cancel)
				return ctx.Err()
			}
			rejected = cmp.Or(err, ctx.Err())
		}
		timer = time.AfterFunc(editionOutcomeTimeout, cancel)
		if a.outer != nil {
			if err := a.restoreSecondary(lifetime, tx); err != nil {
				return err
			}
		} else if a.released {
			// ROLLBACK TO keeps the savepoint even if score already
			// released its provisional schedule lock before CURRENT.
			if _, err := tx.ExecContext(lifetime, "ROLLBACK TO SAVEPOINT edition_schedule"); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(lifetime, "ROLLBACK TO SAVEPOINT edition_inputs"); err != nil {
			return err
		}
		if rejected != nil {
			return a.retainMiss(lifetime, tx)
		}
		return a.record(lifetime, tx)
	})
	if timer != nil {
		timer.Stop()
	}
	if rejected != nil {
		if err != nil {
			return fmt.Errorf("%w (%v): %w", ErrEditionOutcomeWrite, rejected, err)
		}
		return rejected
	}
	if a.failure != nil {
		if err != nil {
			return fmt.Errorf("%w (%v): %w", ErrEditionOutcomeWrite, a.failure, err)
		}
		return fmt.Errorf("%w: %w", ErrEditionScoreBlocked, a.failure)
	}
	return err
}

const ensureEditionSchedule = `INSERT INTO catalog_search_schedule (release_id,code,first_seen_at)
	SELECT target.release_id,?::text,(` + firstPublishedAtSQL + `)
	FROM (SELECT ?::uuid AS release_id) target WHERE true
	ON CONFLICT (release_id,code) DO NOTHING`

// Keep the exact row locked through scoring and failure commit. NOWAIT
// rejects an active writer. Under SERIALIZABLE a change committed since the
// snapshot raises 40001 here, before any trial. Only creation can encounter
// an invisible unique-index entry, so bound that wait separately.
func (a *editionAttempt) lockSchedule(ctx context.Context, tx bun.Tx, failed *bool) error {
	args := a.args
	lock := func() error {
		var miss string
		err := tx.NewRaw(`SELECT COALESCE((edition_score_outcomes->?::text)::text,'null'),
			COALESCE((edition_score_outcomes->?::text)::text,'{}'), jsonb_exists(edition_score_outcomes,?::text)
			FROM catalog_search_schedule WHERE release_id=? AND code=?
			AND (? OR (delivery_id=? AND edition_reserved=? AND (? OR edition_event=?)
				AND (? OR pending_local_editions=?::jsonb))) FOR UPDATE NOWAIT`,
			a.key, "miss:"+a.key, "failed:"+a.outcome.Inputs, args.ReleaseID, args.Code,
			args.DeliveryID == uuid.Nil, args.DeliveryID, args.EditionEvent != uuid.Nil,
			args.EditionEvent == uuid.Nil, args.EditionEvent, a.pending == "", cmp.Or(a.pending, "{}")).Scan(ctx, &a.previous, &miss, failed)
		if err != nil {
			return err
		}
		a.lastMiss = editionMiss{}
		return json.Unmarshal([]byte(miss), &a.lastMiss)
	}
	if err := lock(); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if args.DeliveryID != uuid.Nil {
		return ErrIncomingMatchConflict
	}
	if err := a.ensure(ctx, tx); err != nil {
		return err
	}
	return lock()
}

func (a *editionAttempt) ensure(ctx context.Context, tx bun.Tx) error {
	return withMetadataCAS(ctx, tx, func() error {
		_, err := tx.ExecContext(ctx, ensureEditionSchedule, a.args.Code, a.args.ReleaseID)
		return err
	})
}

// Trial identity plus the exact translation of solver coordinates to live IDs.
// No delivery, list, owner, permission or role is part of a failed calculation.
func editionInputs(args PublishedSearchArgs, album PublishedAlbum, digest string) (string, error) {
	rows := make(map[uuid.UUID]any)
	for _, row := range album.Snapshot.Releases {
		// Trackless editions remain in the evidence but never enter PreviewTrial.
		if len(row.Tracks) == 0 {
			continue
		}
		tracks := make(map[uuid.UUID][2]int)
		for _, track := range row.Tracks {
			tracks[track.ID] = [2]int{track.Medium, track.Position}
		}
		rows[row.ID] = []any{row.ProviderKey, tracks}
	}
	return matchingLocalSelectionDigest([]any{args.SourceID, args.ConfigurationIdentity, digest, album.CurrentKey, album.Positions, rows})
}

func (a *editionAttempt) score(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, delta MusicBrainzEditionDelta, album PublishedAlbum, score PublishedChangeScorer) (PublishedSearchResult, error) {
	a.args = args
	switch {
	case a.outer != nil:
		if a.outer.release != args.ReleaseID || a.outer.code != args.Code {
			return PublishedSearchResult{}, ErrSecondaryCatalogBusy
		}
		a.key = "secondary"
	case delta.Kind != "":
		a.key = delta.Kind + ":" + delta.ListMBID
	case args.LocalChanges:
		a.key = "changes"
	case args.EditionEvent != uuid.Nil:
		a.key = "pairs"
	default:
		a.key = "search"
	}
	var admitted bool
	album.AdmitEdition = func(digest string) error {
		inputs, err := editionInputs(args, album, digest)
		if err != nil {
			return err
		}
		a.outcome.Inputs = inputs
		if _, err := tx.ExecContext(ctx, "SAVEPOINT edition_schedule"); err != nil {
			return err
		}
		var failed bool
		if err := a.lockSchedule(ctx, tx, &failed); err != nil {
			return err
		}
		if failed && args.DeliveryID == uuid.Nil {
			return ErrEditionScoreBlocked
		}
		var previous editionOutcome
		if err := json.Unmarshal([]byte(a.previous), &previous); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SAVEPOINT edition_inputs"); err != nil {
			return err
		}
		if !a.stopCancel() || ctx.Err() != nil {
			return ctx.Err()
		}
		admitted = true
		if failed {
			return ErrEditionScoreBlocked
		}
		if a.lastMiss.Inputs == inputs {
			return errEditionReplay
		}
		if previous.Inputs == inputs && len(delta.Keys) != 0 {
			a.outcome = previous
			return errEditionReplay
		}
		return nil
	}
	result, err := score(ctx, args.Code, album)
	if !admitted {
		a.outcome = editionOutcome{}
		return result, err
	}
	switch err {
	case errEditionReplay:
		a.replayed = true
		result.Target, result.Pairs = a.outcome.Target, a.outcome.Pairs
	case nil:
		a.outcome.Target, a.outcome.Pairs = result.Target, result.Pairs
		// A challenger without coverage can still produce a replacement
		// proposal. Never convert an unknown target into a negative result.
		a.miss = len(result.Pairs) == 0 && (result.Target == uuid.Nil ||
			album.CurrentKey == "" && slices.ContainsFunc(album.Snapshot.Releases, func(row catalogdb.MatchingRelease) bool {
				return row.ID == result.Target
			}))
	default:
		if err == ErrEditionInterrupted && ctx.Err() == context.Canceled {
			return result, err
		}
		// Do not let a caller classify the scorer's cause as a stale binding.
		a.failure = err
		return result, errEditionFailed
	}
	if a.miss {
		// The grace period starts at cancellation, even if an application
		// statement has not unwound yet. It never extends the caller's ctx.
		a.stopCancel = context.AfterFunc(ctx, func() {
			select {
			case <-a.lifetime.Done():
			case <-time.After(editionOutcomeTimeout):
				a.cancel()
			}
		})
	} else {
		a.stopCancel = context.AfterFunc(ctx, a.cancel)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if a.key == "search" {
		// The separate completion transaction owns all destination locks.
		return result, nil
	}
	// Release provisional schedule locks before CURRENT. A secondary
	// publisher already holds its album fence outside this savepoint.
	a.released = true
	_, err = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT edition_schedule")
	return result, err
}

func (a *editionAttempt) finish(ctx context.Context, tx bun.Tx) error {
	if a.outcome.Inputs == "" {
		return nil
	}
	update := make(map[string]any)
	if a.keepPairs && a.outcome.Target != uuid.Nil {
		a.outcome.Scope = a.args.SourceID.String() + ":" + a.args.ConfigurationIdentity
		update[a.key] = a.outcome
	} else if a.miss {
		update["miss:"+a.key] = editionMiss{Inputs: a.outcome.Inputs, Version: uuid.NewString()}
	}
	if a.args.DeliveryID == uuid.Nil && (a.previous == "null" && len(update) == 0 || a.replayed && len(update) != 0) {
		return nil
	}
	if a.previous == "null" && a.args.DeliveryID == uuid.Nil {
		if err := a.ensure(ctx, tx); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(update)
	if err != nil {
		return err
	}
	return writeCurrentMatchingRow(ctx, tx, "save current edition score",
		`UPDATE catalog_search_schedule SET edition_score_outcomes=(edition_score_outcomes-?::text-?::text) || ?::jsonb
		WHERE release_id=? AND code=? AND COALESCE(edition_score_outcomes->?::text,'null'::jsonb)=?::jsonb
		AND COALESCE(edition_score_outcomes->?::text->>'version','')=?`,
		a.key, "wait:"+a.key, string(payload), a.args.ReleaseID, a.args.Code, a.key, a.previous, "miss:"+a.key, a.lastMiss.Version)
}

// Application has been rolled back. A newer delivery may own the row.
// Never acknowledge it, alter its clocks, or overwrite a newer trial.
func (a *editionAttempt) retainMiss(ctx context.Context, tx bun.Tx) error {
	last := a.lastMiss
	guard := *a
	guard.args.DeliveryID = uuid.Nil
	var failed bool
	if err := guard.lockSchedule(ctx, tx, &failed); err != nil {
		return err
	}
	if guard.lastMiss.Inputs == a.outcome.Inputs {
		return nil
	}
	if failed || last != guard.lastMiss {
		return ErrIncomingMatchConflict
	}
	return writeCurrentMatchingRow(ctx, tx, "retain negative edition score",
		`UPDATE catalog_search_schedule SET edition_score_outcomes=edition_score_outcomes || jsonb_build_object(?::text,
			jsonb_build_object('inputs',?::text,'version',?::text))
		WHERE release_id=? AND code=? AND COALESCE(edition_score_outcomes->?::text->>'version','')=?`,
		"miss:"+a.key, a.outcome.Inputs, uuid.NewString(), a.args.ReleaseID, a.args.Code, "miss:"+a.key, last.Version)
}

// Failures are a set for the lifetime of the album, shared across roles.
// Only the exact failed reservation is retired. Pending data and the last
// successful search clock belong to their normal acknowledgement paths.
func (a *editionAttempt) record(ctx context.Context, tx bun.Tx) error {
	args := a.args
	update := map[string]any{"failed:" + a.outcome.Inputs: true}
	retire := ""
	if args.DeliveryID != uuid.Nil {
		update["wait:"+a.key] = a.now
		retire = ",delivery_id=NULL,mb_river_job_id=NULL,retry_after=NULL,edition_reserved=false"
	}
	payload, err := json.Marshal(update)
	if err != nil {
		return err
	}
	return writeCurrentMatchingRow(ctx, tx, "record published edition failure",
		`UPDATE catalog_search_schedule SET edition_score_outcomes=(edition_score_outcomes-?::text) || ?::jsonb`+retire+`
		WHERE release_id=? AND code=? AND COALESCE(edition_score_outcomes->?::text,'null'::jsonb)=?::jsonb
		AND (? OR delivery_id=?)`,
		a.key, string(payload), args.ReleaseID, args.Code, a.key, a.previous, args.DeliveryID == uuid.Nil, args.DeliveryID)
}

// A pending winner is not a cache of applied editions. Both list projection
// and ACK hold the list lock while retiring its last pending comparison.
func clearPendingScores(ctx context.Context, tx bun.Tx, source uuid.UUID, identity, key string) error {
	_, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET edition_score_outcomes=edition_score_outcomes-?::text
		WHERE release_id IS NOT NULL AND code='musicbrainz' AND edition_score_outcomes->?::text->>'scope'=?`,
		key, key, source.String()+":"+identity)
	return err
}
