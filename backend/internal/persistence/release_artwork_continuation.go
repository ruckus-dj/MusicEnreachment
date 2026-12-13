package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"
)

var ErrReleaseArtworkExecutionStale = errors.New("release artwork execution is stale or already committed")

// ReleaseArtworkExecution fences a River delivery. A snoozed job can reuse its
// attempt number; the start timestamp belongs to the exact running execution.
type ReleaseArtworkExecution struct {
	JobID       int64
	AttemptedAt time.Time
}

type selectedReleaseArtworkTurnKey struct{}

type selectedReleaseArtworkTurn struct {
	execution ReleaseArtworkExecution
	imageID   string
}

// OnSelectedReleaseArtworkTurn limits original-request writes made with ctx to
// the selected image on the exact running River execution. It does not hold a
// transaction or lock across the HTTP request.
func OnSelectedReleaseArtworkTurn(ctx context.Context, exec ReleaseArtworkExecution, imageID string) context.Context {
	return context.WithValue(ctx, selectedReleaseArtworkTurnKey{}, selectedReleaseArtworkTurn{execution: exec, imageID: imageID})
}

// ReleaseArtworkTurn is either unlisted, ready for one image, waiting for
// WakeAt, or done. Done does not imply Complete when originals are exhausted.
type ReleaseArtworkTurn struct {
	Listed        bool
	Image         *CoverArtArchiveImage
	WakeAt        time.Time
	WakeAfter     time.Duration
	Done          bool
	Complete      bool
	FrontPrepared bool
}

type releaseArtworkContinuation struct {
	idsJSON    []byte
	ids        []string
	cursor     int
	front      bool
	frontTried bool
	wake       *time.Time
	selected   *string
	selectedAt *time.Time
	committed  *time.Time
}

// ReadReleaseArtworkTurn chooses one due image and persists the selection for
// this execution. After committing, only a new execution can select again.
func (repository *LibraryRepository) ReadReleaseArtworkTurn(ctx context.Context, mbid string, exec ReleaseArtworkExecution) (ReleaseArtworkTurn, error) {
	var turn ReleaseArtworkTurn
	err := repository.withReleaseArtworkExecution(ctx, mbid, exec, func(tx bun.Tx, state releaseArtworkContinuation) error {
		if state.selectedAt != nil && state.selectedAt.Equal(exec.AttemptedAt) {
			turn = ReleaseArtworkTurn{Listed: true, FrontPrepared: state.front, Image: &CoverArtArchiveImage{ID: *state.selected, Position: slices.Index(state.ids, *state.selected), Listed: true}}
			return nil
		}
		var err error
		turn, err = releaseArtworkNextTurn(ctx, tx, mbid, state)
		if err != nil || turn.Image == nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE library_artwork_delivery
			SET selected_image_id=?, selected_attempted_at=? WHERE river_job_id=?`, turn.Image.ID, exec.AttemptedAt, exec.JobID)
		return err
	})
	return turn, err
}

// InitializeReleaseArtworkGallery stores candidate evidence and freezes the
// exact listing order and membership for this delivery in the same commit.
func (repository *LibraryRepository) InitializeReleaseArtworkGallery(ctx context.Context, mbid string, exec ReleaseArtworkExecution, images []CoverArtArchiveImage) error {
	return repository.withReleaseArtworkExecution(ctx, mbid, exec, func(tx bun.Tx, state releaseArtworkContinuation) error {
		if state.idsJSON != nil {
			return nil
		}
		if state.wake != nil {
			var waiting bool
			if err := tx.NewRaw(`SELECT ?::timestamptz > clock_timestamp()`, *state.wake).Scan(ctx, &waiting); err != nil {
				return err
			}
			if waiting {
				return ErrReleaseArtworkExecutionStale
			}
		}
		if err := saveCoverArtArchiveGalleryCandidates(ctx, tx, mbid, images); err != nil {
			return err
		}
		ids := make([]string, len(images))
		for i, image := range images {
			ids[i] = image.ID
		}
		payload, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE library_artwork_delivery
			SET gallery_image_ids=?::jsonb, next_wake_at=NULL WHERE river_job_id=?`, string(payload), exec.JobID)
		return err
	})
}

// MarkReleaseArtworkFrontAttempted records front preparation independently of
// gallery work. A failure is left for ordinary retry after the gallery ends.
func (repository *LibraryRepository) MarkReleaseArtworkFrontAttempted(ctx context.Context, mbid string, exec ReleaseArtworkExecution, prepared bool) error {
	return repository.withReleaseArtworkExecution(ctx, mbid, exec, func(tx bun.Tx, _ releaseArtworkContinuation) error {
		_, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery SET front_attempted=true, front_prepared=front_prepared OR ?
			WHERE river_job_id=?`, prepared, exec.JobID)
		return err
	})
}

// ReadReleaseArtworkFrontPhase reads front preparation without selecting a
// gallery original, so front cache work can change the eligible candidates.
func (repository *LibraryRepository) ReadReleaseArtworkFrontPhase(ctx context.Context, mbid string, exec ReleaseArtworkExecution) (prepared bool, attempted bool, err error) {
	err = repository.withReleaseArtworkExecution(ctx, mbid, exec, func(_ bun.Tx, state releaseArtworkContinuation) error {
		prepared, attempted = state.front, state.frontTried
		return nil
	})
	return prepared, attempted, err
}

// DeferReleaseArtworkListing persists a provider-directed listing wait without
// inventing an original-image debit for that HTTP request.
func (repository *LibraryRepository) DeferReleaseArtworkListing(ctx context.Context, mbid string, exec ReleaseArtworkExecution, retryAfter time.Duration) (ReleaseArtworkTurn, error) {
	var turn ReleaseArtworkTurn
	if retryAfter <= 0 {
		return turn, errors.New("release artwork listing delay must be positive")
	}
	err := repository.withReleaseArtworkExecution(ctx, mbid, exec, func(tx bun.Tx, state releaseArtworkContinuation) error {
		if state.idsJSON != nil {
			return ErrReleaseArtworkExecutionStale
		}
		turn.FrontPrepared = state.front
		turn.WakeAfter = min(retryAfter, releaseArtworkMaxRetryAfter)
		if err := tx.NewRaw(`SELECT clock_timestamp() + (? * interval '1 microsecond')`, max(1, turn.WakeAfter.Microseconds())).
			Scan(ctx, &turn.WakeAt); err != nil {
			return err
		}
		return storeReleaseArtworkHandoff(ctx, tx, exec, state.cursor, turn)
	})
	return turn, err
}

// CommitReleaseArtworkTurn consumes the selected image (or a wait/finished
// turn), advances the durable ring, and records the next handoff if still owed.
// Its returned image describes readiness only; a new execution must select it.
func (repository *LibraryRepository) CommitReleaseArtworkTurn(ctx context.Context, mbid string, exec ReleaseArtworkExecution, imageID string) (ReleaseArtworkTurn, error) {
	var turn ReleaseArtworkTurn
	err := repository.withReleaseArtworkExecution(ctx, mbid, exec, func(tx bun.Tx, state releaseArtworkContinuation) error {
		selected := state.selectedAt != nil && state.selectedAt.Equal(exec.AttemptedAt)
		if selected {
			if imageID != *state.selected {
				return ErrReleaseArtworkExecutionStale
			}
			state.cursor = slices.Index(state.ids, imageID)
			if state.cursor < 0 {
				return ErrReleaseArtworkExecutionStale
			}
			state.wake = nil
		} else if imageID != "" {
			return ErrReleaseArtworkExecutionStale
		}
		// Serialize completion against a fresh listing or original cache write.
		if state.idsJSON != nil {
			var locked int
			if err := tx.NewRaw(`SELECT 1 FROM cover_art_archive_release WHERE release_mbid=? FOR UPDATE`, mbid).Scan(ctx, &locked); err != nil {
				return err
			}
		}
		var err error
		turn, err = releaseArtworkNextTurn(ctx, tx, mbid, state)
		if err != nil {
			return err
		}
		if turn.Listed && turn.Complete {
			// A separately refreshed listing does not inherit completion from
			// this delivery's frozen scope unless all its own bytes exist too.
			result, err := tx.ExecContext(ctx, `UPDATE cover_art_archive_release r
				SET gallery_status='complete', gallery_checked_at=now(), gallery_error=NULL, updated_at=now()
				WHERE r.release_mbid=? AND gallery_listed_at IS NOT NULL AND NOT EXISTS (
					SELECT 1 FROM cover_art_archive_image i WHERE i.release_mbid=r.release_mbid AND i.listed AND i.data IS NULL
				)`, mbid)
			if err != nil {
				return err
			}
			updated, err := result.RowsAffected()
			if err != nil {
				return err
			}
			turn.Complete = updated > 0
		}
		return storeReleaseArtworkHandoff(ctx, tx, exec, state.cursor, turn)
	})
	return turn, err
}

func storeReleaseArtworkHandoff(ctx context.Context, tx bun.Tx, exec ReleaseArtworkExecution, cursor int, turn ReleaseArtworkTurn) error {
	var wake *time.Time
	if !turn.WakeAt.IsZero() {
		wake = &turn.WakeAt
	}
	_, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery
		SET gallery_cursor=?, next_wake_at=?, continuation_owed=?, committed_attempted_at=?,
		    selected_image_id=NULL, selected_attempted_at=NULL
		WHERE river_job_id=?`, cursor, wake, !turn.Done, exec.AttemptedAt, exec.JobID)
	return err
}

func lockReleaseArtworkEdition(ctx context.Context, tx bun.Tx, mbid string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))`, "release-artwork-continuation", mbid)
	return err
}

func (repository *LibraryRepository) withReleaseArtworkExecution(ctx context.Context, mbid string, exec ReleaseArtworkExecution, update func(bun.Tx, releaseArtworkContinuation) error) error {
	canonical, err := canonicalCoverArtArchiveMBID(mbid)
	if err != nil || canonical != mbid || exec.JobID < 1 || exec.AttemptedAt.IsZero() {
		return ErrReleaseArtworkExecutionStale
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockReleaseArtworkExecution(ctx, tx, mbid, exec); err != nil {
			return err
		}
		// Admit legacy running rows as well as today's transactionally recorded
		// enqueues. The locked River row is exact demand and owns this record.
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_artwork_delivery(river_job_id,job_kind,job_args,priority)
			SELECT id,kind,args,priority FROM river_job WHERE id=? ON CONFLICT (river_job_id) DO NOTHING`, exec.JobID); err != nil {
			return err
		}
		var state releaseArtworkContinuation
		if err := tx.NewRaw(`SELECT gallery_image_ids::text, gallery_cursor, front_prepared, front_attempted, next_wake_at,
				selected_image_id, selected_attempted_at, committed_attempted_at
			FROM library_artwork_delivery WHERE river_job_id=? FOR UPDATE`, exec.JobID).
			Scan(ctx, &state.idsJSON, &state.cursor, &state.front, &state.frontTried, &state.wake, &state.selected, &state.selectedAt, &state.committed); err != nil {
			return err
		}
		if state.committed != nil && state.committed.Equal(exec.AttemptedAt) {
			return ErrReleaseArtworkExecutionStale
		}
		if state.idsJSON != nil {
			if err := json.Unmarshal(state.idsJSON, &state.ids); err != nil {
				return err
			}
		}
		return update(tx, state)
	})
	if err != nil {
		return fmt.Errorf("update release artwork execution: %w", err)
	}
	return nil
}

func lockReleaseArtworkExecution(ctx context.Context, tx bun.Tx, mbid string, exec ReleaseArtworkExecution) error {
	if exec.JobID < 1 || exec.AttemptedAt.IsZero() {
		return ErrReleaseArtworkExecutionStale
	}
	if err := lockReleaseArtworkEdition(ctx, tx, mbid); err != nil {
		return err
	}
	var locked int
	err := tx.NewRaw(`SELECT 1 FROM river_job WHERE id=? AND attempted_at=? AND state='running'
		AND NOT jsonb_exists(metadata, 'cancel_attempted_at')
		AND kind='library_edition_artwork_v1' AND queue=? AND args->>'release_mbid'=?
		AND COALESCE(args->>'front_only', 'false')='false' FOR UPDATE`,
		exec.JobID, exec.AttemptedAt, LibraryReleaseCoversQueue, mbid).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReleaseArtworkExecutionStale
	}
	return err
}

// Check the selected delivery in the mutation's own transaction, before
// locking cache or budget rows. A failed fence leaves any old debit charged.
func lockSelectedReleaseArtworkTurn(ctx context.Context, tx bun.Tx, mbid, imageID string) error {
	selection, ok := ctx.Value(selectedReleaseArtworkTurnKey{}).(selectedReleaseArtworkTurn)
	if !ok {
		return nil
	}
	if imageID == "" || imageID != selection.imageID {
		return ErrReleaseArtworkExecutionStale
	}
	exec := selection.execution
	if err := lockReleaseArtworkExecution(ctx, tx, mbid, exec); err != nil {
		return err
	}
	var locked int
	err := tx.NewRaw(`SELECT 1 FROM library_artwork_delivery WHERE river_job_id=?
		AND job_kind='library_edition_artwork_v1' AND job_args->>'release_mbid'=?
		AND COALESCE(job_args->>'front_only', 'false')='false'
		AND selected_image_id=? AND selected_attempted_at=?
		AND committed_attempted_at IS DISTINCT FROM ?::timestamptz FOR UPDATE`,
		exec.JobID, mbid, imageID, exec.AttemptedAt, exec.AttemptedAt).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReleaseArtworkExecutionStale
	}
	return err
}

func releaseArtworkNextTurn(ctx context.Context, tx bun.Tx, mbid string, state releaseArtworkContinuation) (ReleaseArtworkTurn, error) {
	turn := ReleaseArtworkTurn{Listed: state.idsJSON != nil, FrontPrepared: state.front}
	var now time.Time
	if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &now); err != nil {
		return turn, err
	}
	if state.wake != nil && state.wake.After(now) {
		turn.WakeAt, turn.WakeAfter = *state.wake, state.wake.Sub(now)
		return turn, nil
	}
	if !turn.Listed {
		err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM cover_art_archive_release WHERE release_mbid=? AND gallery_status='complete'
		)`, mbid).Scan(ctx, &turn.Complete)
		turn.Done = turn.Complete
		return turn, err
	}
	type target struct {
		ID       string
		Cached   bool
		Terminal bool
		Due      *time.Time
	}
	var targets []target
	if err := tx.NewRaw(`SELECT scope.id, COALESCE(i.data IS NOT NULL, false) AS cached,
			COALESCE(b.state IN ('succeeded','exhausted'), false) AS terminal,
			GREATEST(b.claim_expires_at, b.retry_at) AS due
		FROM jsonb_array_elements_text(?::jsonb) WITH ORDINALITY AS scope(id, position)
		LEFT JOIN cover_art_archive_image i ON i.release_mbid=? AND i.image_id=scope.id
		LEFT JOIN cover_art_original_request_budget b ON b.release_mbid=? AND b.original_id=scope.id
		ORDER BY scope.position`, string(state.idsJSON), mbid, mbid).Scan(ctx, &targets); err != nil {
		return turn, err
	}
	turn.Complete = true
	for offset := 1; offset <= len(targets); offset++ {
		index := (state.cursor + offset) % len(targets)
		candidate := targets[index]
		if candidate.Cached {
			continue
		}
		turn.Complete = false
		if candidate.Terminal {
			continue
		}
		if candidate.Due == nil || !candidate.Due.After(now) {
			turn.Image = &CoverArtArchiveImage{ID: candidate.ID, Listed: true, Position: index}
			turn.WakeAt = time.Time{}
			return turn, nil
		}
		if turn.WakeAt.IsZero() || candidate.Due.Before(turn.WakeAt) {
			turn.WakeAt = *candidate.Due
		}
	}
	turn.Done = turn.WakeAt.IsZero()
	if !turn.Done {
		turn.WakeAfter = turn.WakeAt.Sub(now)
	}
	return turn, nil
}
