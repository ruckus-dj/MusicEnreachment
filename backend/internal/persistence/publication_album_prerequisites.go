package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type AutomaticAlbumJobExecution struct {
	ID          int64
	Attempt     int
	AttemptedAt *time.Time
}

// AutomaticAlbumPositionInput freezes the exact lyrics lookup and its source fingerprint.
type AutomaticAlbumPositionInput struct {
	PositionID  uuid.UUID       `json:"position_id"`
	Fingerprint string          `json:"fingerprint"`
	LyricsInput json.RawMessage `json:"lyrics_input"`
}

type AutomaticAlbumLyricsArgs struct {
	ApplyOperationID uuid.UUID `json:"apply_operation_id"`
	Delivery         uuid.UUID `json:"delivery"`
	PositionID       uuid.UUID `json:"position_id"`
}

func (AutomaticAlbumLyricsArgs) Kind() string { return "automatic_album_lyrics_v1" }
func (AutomaticAlbumLyricsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: publication.AssetsQueue}
}

type AutomaticAlbumPositionArgs struct {
	ApplyOperationID uuid.UUID `json:"apply_operation_id"`
	Delivery         uuid.UUID `json:"delivery"`
	PositionID       uuid.UUID `json:"position_id"`
}

func (AutomaticAlbumPositionArgs) Kind() string { return "automatic_album_position_v1" }
func (AutomaticAlbumPositionArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: PublicationAutoAlbumQueue}
}

type AutomaticAlbumReadyPosition struct {
	Input  AutomaticAlbumPositionInput
	Lyrics PublicationPreparedLyrics
}

type automaticAlbumPrerequisites struct {
	Input         AutomaticAlbumPositionInput `json:"input"`
	LyricsJobID   int64                       `json:"lyrics_job_id"`
	Prepared      *PublicationPreparedLyrics  `json:"prepared,omitempty"`
	CoverReady    bool                        `json:"cover_ready"`
	PositionJobID int64                       `json:"position_job_id,omitempty"`
	Done          bool                        `json:"done,omitempty"`
	Failed        bool                        `json:"failed,omitempty"`
}
type automaticAlbumScopePosition struct {
	PublicationAutoAlbumPosition
	Prerequisites *automaticAlbumPrerequisites `json:"prerequisites,omitempty"`
}
type automaticAlbumPrerequisiteRow struct {
	ApplyOperationID uuid.UUID       `bun:"apply_operation_id"`
	Delivery         uuid.UUID       `bun:"album_delivery"`
	OutputEpoch      uuid.UUID       `bun:"output_epoch"`
	ReleaseID        uuid.UUID       `bun:"release_id"`
	Scope            json.RawMessage `bun:"scope"`
	LocalLayout      json.RawMessage `bun:"local_layout"`
}

func sameAutomaticAlbumPositionInput(left, right AutomaticAlbumPositionInput) bool {
	if left.PositionID != right.PositionID || left.Fingerprint != right.Fingerprint {
		return false
	}
	var leftJSON, rightJSON any
	return json.Unmarshal(left.LyricsInput, &leftJSON) == nil &&
		json.Unmarshal(right.LyricsInput, &rightJSON) == nil &&
		reflect.DeepEqual(leftJSON, rightJSON)
}

func lockAutomaticAlbumPrerequisites(ctx context.Context, tx bun.Tx, applyID, delivery uuid.UUID) (*automaticAlbumPrerequisiteRow, []automaticAlbumScopePosition, error) {
	var row automaticAlbumPrerequisiteRow
	err := tx.NewRaw(`SELECT apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=? FOR UPDATE`, applyID, delivery).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock automatic album prerequisites: %w", err)
	}
	var scope []automaticAlbumScopePosition
	if err := json.Unmarshal(row.Scope, &scope); err != nil {
		return nil, nil, fmt.Errorf("decode automatic album prerequisites: %w", err)
	}
	return &row, scope, nil
}
func saveAutomaticAlbumPrerequisites(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	encoded, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("encode automatic album prerequisites: %w", err)
	}
	if _, err := tx.NewRaw(`UPDATE publication_automatic_album SET scope=?::jsonb WHERE apply_operation_id=? AND album_delivery=?`, string(encoded), row.ApplyOperationID, row.Delivery).Exec(ctx); err != nil {
		return fmt.Errorf("save automatic album prerequisites: %w", err)
	}
	return nil
}

// VerifyAutomaticAlbumPrerequisites avoids contacting providers for an album
// whose layout or threshold is already stale. Admission still re-proves the
// current grant on each position before writing an operation.
func (repository *SetupManagerRepository) VerifyAutomaticAlbumPrerequisites(ctx context.Context, request PublicationAutoAlbumRequest, positionID uuid.UUID, source PublicationSourceSelection) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockFirstPublicationAdmissionReadGuards(ctx, tx, true, "verify automatic album prerequisites"); err != nil {
			return err
		}
		return validatePublicationAutoAlbum(ctx, tx, PublicationAdmission{
			PositionID: positionID, ExpectedReleaseID: request.ReleaseID,
			ExpectedEpoch: request.OutputEpoch, Source: &source,
		}, &request)
	})
}

// BeginAutomaticAlbumPrerequisites atomically registers each selected lyrics job.
func (repository *SetupManagerRepository) BeginAutomaticAlbumPrerequisites(ctx context.Context, request PublicationAutoAlbumRequest, inputs []AutomaticAlbumPositionInput, client RiverInserter) error {
	if repository == nil || repository.db == nil || client == nil || request.ApplyOperationID == uuid.Nil || request.Delivery == uuid.Nil || len(inputs) == 0 {
		return errors.New("begin automatic album prerequisites: invalid input")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		evidence := make([]PublicationAutoAlbumPosition, len(scope))
		for i := range scope {
			evidence[i] = scope[i].PublicationAutoAlbumPosition
		}
		if row.OutputEpoch != request.OutputEpoch || row.ReleaseID != request.ReleaseID || !reflect.DeepEqual(evidence, request.Scope) || !reflect.DeepEqual(row.LocalLayout, request.LocalLayout) {
			return ErrPublicationAdmissionConflict
		}
		selected := make(map[uuid.UUID]AutomaticAlbumPositionInput, len(inputs))
		for _, input := range inputs {
			if input.PositionID == uuid.Nil || input.Fingerprint == "" || !json.Valid(input.LyricsInput) {
				return errors.New("begin automatic album prerequisites: invalid position input")
			}
			if _, exists := selected[input.PositionID]; exists {
				return errors.New("begin automatic album prerequisites: duplicate position")
			}
			selected[input.PositionID] = input
		}
		initialized := false
		for i := range scope {
			if scope[i].Prerequisites != nil {
				initialized = true
				break
			}
		}
		if initialized {
			for _, pos := range scope {
				input, ok := selected[pos.PositionID]
				if (pos.Prerequisites != nil) != ok || (ok && !sameAutomaticAlbumPositionInput(pos.Prerequisites.Input, input)) {
					return ErrPublicationAdmissionConflict
				}
				if ok {
					delete(selected, pos.PositionID)
				}
			}
			if len(selected) != 0 {
				return ErrPublicationAdmissionConflict
			}
			return nil
		}
		for i := range scope {
			input, ok := selected[scope[i].PositionID]
			if !ok {
				continue
			}
			delete(selected, scope[i].PositionID)
			args := AutomaticAlbumLyricsArgs{ApplyOperationID: request.ApplyOperationID, Delivery: request.Delivery, PositionID: input.PositionID}
			job, err := client.InsertTx(ctx, tx.Tx, args, &river.InsertOpts{Queue: publication.AssetsQueue})
			if err != nil {
				return fmt.Errorf("enqueue automatic album lyrics: %w", err)
			}
			if job == nil || job.Job == nil || job.Job.ID <= 0 {
				return errors.New("enqueue automatic album lyrics: missing job identity")
			}
			scope[i].Prerequisites = &automaticAlbumPrerequisites{Input: input, LyricsJobID: job.Job.ID}
		}
		if len(selected) != 0 {
			return ErrPublicationAdmissionConflict
		}
		return saveAutomaticAlbumPrerequisites(ctx, tx, row, scope)
	})
}

func automaticAlbumPrerequisiteAt(scope []automaticAlbumScopePosition, positionID uuid.UUID) *automaticAlbumPrerequisites {
	for i := range scope {
		if scope[i].PositionID == positionID {
			return scope[i].Prerequisites
		}
	}
	return nil
}
func enqueueAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, client RiverInserter, row *automaticAlbumPrerequisiteRow, p *automaticAlbumPrerequisites) error {
	if p.Done || !p.CoverReady || p.Prepared == nil || p.PositionJobID != 0 {
		return nil
	}
	if client == nil {
		return errors.New("enqueue automatic album position: River client is required")
	}
	args := AutomaticAlbumPositionArgs{ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery, PositionID: p.Input.PositionID}
	job, err := client.InsertTx(ctx, tx.Tx, args, &river.InsertOpts{Queue: PublicationAutoAlbumQueue})
	if err != nil {
		return fmt.Errorf("enqueue automatic album position: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID <= 0 {
		return errors.New("enqueue automatic album position: missing job identity")
	}
	p.PositionJobID = job.Job.ID
	return nil
}

func lockAutomaticAlbumLyricsJob(ctx context.Context, tx bun.Tx, args AutomaticAlbumLyricsArgs, execution AutomaticAlbumJobExecution) (bool, error) {
	var id int64
	err := tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND kind=? AND queue=? AND state='running'
		AND attempt=? AND attempted_at IS NOT DISTINCT FROM ? AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'position_id'=? FOR UPDATE`,
		execution.ID, args.Kind(), publication.AssetsQueue, execution.Attempt, execution.AttemptedAt, args.ApplyOperationID.String(), args.Delivery.String(), args.PositionID.String()).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock automatic album lyrics job: %w", err)
	}
	return true, nil
}

func (repository *SetupManagerRepository) ReadAutomaticAlbumLyricsInput(ctx context.Context, args AutomaticAlbumLyricsArgs, execution AutomaticAlbumJobExecution) (*AutomaticAlbumPositionInput, error) {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return nil, errors.New("read automatic album lyrics: invalid input")
	}
	var result *AutomaticAlbumPositionInput
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil {
			return err
		}
		p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
		if p != nil && p.LyricsJobID == execution.ID && p.Prepared == nil && !p.Done {
			owner, err := lockAutomaticAlbumLyricsJob(ctx, tx, args, execution)
			if err != nil || !owner {
				return err
			}
			input := p.Input
			result = &input
		}
		return nil
	})
	return result, err
}
func (repository *SetupManagerRepository) SettleAutomaticAlbumLyrics(ctx context.Context, args AutomaticAlbumLyricsArgs, execution AutomaticAlbumJobExecution, prepared PublicationPreparedLyrics, client RiverInserter) error {
	if repository == nil || repository.db == nil || client == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return errors.New("settle automatic album lyrics: invalid input")
	}
	if err := prepared.Validate(); err != nil {
		return fmt.Errorf("settle automatic album lyrics: %w", err)
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil {
			return err
		}
		p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
		if p == nil || p.LyricsJobID != execution.ID || p.Done || p.Prepared != nil {
			return nil
		}
		owner, err := lockAutomaticAlbumLyricsJob(ctx, tx, args, execution)
		if err != nil || !owner {
			return err
		}
		p.Prepared = &prepared
		if err := enqueueAutomaticAlbumPosition(ctx, tx, client, row, p); err != nil {
			return err
		}
		return saveAutomaticAlbumPrerequisites(ctx, tx, row, scope)
	})
}

func markAutomaticAlbumCoverReadyTx(ctx context.Context, tx bun.Tx, client RiverInserter, applyID, delivery uuid.UUID) (bool, error) {
	row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, applyID, delivery)
	if err != nil || row == nil {
		return false, err
	}
	handled := false
	for i := range scope {
		p := scope[i].Prerequisites
		if p == nil {
			continue
		}
		handled = true
		p.CoverReady = true
		if err := enqueueAutomaticAlbumPosition(ctx, tx, client, row, p); err != nil {
			return false, err
		}
	}
	if handled {
		if err := saveAutomaticAlbumPrerequisites(ctx, tx, row, scope); err != nil {
			return false, err
		}
	}
	return handled, nil
}
func (repository *SetupManagerRepository) ReadAutomaticAlbumReadyPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) (*AutomaticAlbumReadyPosition, error) {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return nil, errors.New("read automatic album position: invalid input")
	}
	var result *AutomaticAlbumReadyPosition
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		result, err = lockAutomaticAlbumReadyPosition(ctx, tx, args, execution)
		return err
	})
	return result, err
}

// lockAutomaticAlbumReadyPosition fences admission against both the grant and
// the exact currently running River delivery. The caller retains the locks.
func lockAutomaticAlbumReadyPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) (*AutomaticAlbumReadyPosition, error) {
	if execution.ID <= 0 || execution.Attempt <= 0 {
		return nil, nil
	}
	_, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
	if err != nil {
		return nil, err
	}
	p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
	if p == nil || p.PositionJobID != execution.ID || p.Done || !p.CoverReady || p.Prepared == nil {
		return nil, nil
	}
	var id int64
	err = tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND kind=? AND queue=? AND state='running'
		AND attempt=? AND attempted_at IS NOT DISTINCT FROM ? AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'position_id'=? FOR UPDATE`,
		execution.ID, args.Kind(), PublicationAutoAlbumQueue, execution.Attempt, execution.AttemptedAt, args.ApplyOperationID.String(), args.Delivery.String(), args.PositionID.String()).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock automatic album position job: %w", err)
	}
	return &AutomaticAlbumReadyPosition{Input: p.Input, Lyrics: *p.Prepared}, nil
}
func (repository *SetupManagerRepository) CompleteAutomaticAlbumReadyPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, failed bool) error {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return errors.New("complete automatic album position: invalid input")
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return completeAutomaticAlbumReadyPositionTx(ctx, tx, args, execution, failed)
	})
}

func completeAutomaticAlbumReadyPositionTx(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, failed bool) error {
	ready, err := lockAutomaticAlbumReadyPosition(ctx, tx, args, execution)
	if err != nil || ready == nil {
		return err
	}
	row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
	if err != nil || row == nil {
		return err
	}
	p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
	p.Done, p.Failed = true, failed
	return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
}

// FailAutomaticAlbumLyrics closes only the position owned by an exhausted
// lyrics delivery. It is not a successful no-lyrics receipt.
func (repository *SetupManagerRepository) FailAutomaticAlbumLyrics(ctx context.Context, args AutomaticAlbumLyricsArgs, execution AutomaticAlbumJobExecution) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil {
			return err
		}
		p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
		if p == nil || p.LyricsJobID != execution.ID || p.Done || p.Prepared != nil {
			return nil
		}
		owner, err := lockAutomaticAlbumLyricsJob(ctx, tx, args, execution)
		if err != nil || !owner {
			return err
		}
		p.Done, p.Failed = true, true
		return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
	})
}

func finishAutomaticAlbumPositionsTx(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	anyFailed := false
	for _, position := range scope {
		if p := position.Prerequisites; p != nil {
			if !p.Done {
				return saveAutomaticAlbumPrerequisites(ctx, tx, row, scope)
			}
			anyFailed = anyFailed || p.Failed
		}
	}
	_, err := tx.NewRaw(`WITH request AS (
		DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=? RETURNING apply_operation_id
	) UPDATE scan_pipeline_album SET completed_at=clock_timestamp(),failed=?
		WHERE apply_operation_id IN (SELECT apply_operation_id FROM request)`, row.ApplyOperationID, row.Delivery, anyFailed).Exec(ctx)
	if err != nil {
		return fmt.Errorf("complete automatic album positions: %w", err)
	}
	return nil
}
