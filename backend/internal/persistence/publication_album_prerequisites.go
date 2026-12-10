package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type AutomaticAlbumJobExecution struct {
	ID          int64
	Attempt     int
	AttemptedAt *time.Time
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
	// CurrentData is routing only. The job must read its own inputs.
	CurrentData bool
}

type automaticAlbumPrerequisites struct {
	CurrentData   bool  `json:"current_data,omitempty"`
	PositionJobID int64 `json:"position_job_id,omitempty"`
	Done          bool  `json:"done,omitempty"`
	Failed        bool  `json:"failed,omitempty"`
}
type automaticAlbumScopePosition struct {
	PublicationAutoAlbumPosition
	FirstLyricsDemand bool                         `json:"first_lyrics_demand,omitempty"`
	FirstLyricsLookup *automaticFirstLyricsLookup  `json:"first_lyrics_lookup,omitempty"`
	FirstCoverDemand  *automaticFirstCoverDemand   `json:"first_cover_demand,omitempty"`
	Prerequisites     *automaticAlbumPrerequisites `json:"prerequisites,omitempty"`
}

func (position automaticAlbumScopePosition) consumedCurrent() bool {
	return position.Prerequisites != nil && position.Prerequisites.CurrentData && position.Prerequisites.Done
}

// Consumed current slots remain in the exact authorization scope, but do not
// own a job or block a new prerequisite handoff for a returned slot.
const automaticAlbumBlockingPrerequisitesPath = `$[*].prerequisites ? (!exists(@.current_data) || @.current_data != true || !exists(@.done) || @.done != true)`
const automaticAlbumActiveCurrentPositionsPath = `$[*].prerequisites ? (@.current_data == true && (!exists(@.done) || @.done == false))`

type automaticAlbumPrerequisiteRow struct {
	ApplyOperationID uuid.UUID       `bun:"apply_operation_id"`
	Delivery         uuid.UUID       `bun:"album_delivery"`
	OutputEpoch      uuid.UUID       `bun:"output_epoch"`
	ReleaseID        uuid.UUID       `bun:"release_id"`
	Scope            json.RawMessage `bun:"scope"`
	LocalLayout      json.RawMessage `bun:"local_layout"`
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

func automaticAlbumPrerequisiteAt(scope []automaticAlbumScopePosition, positionID uuid.UUID) *automaticAlbumPrerequisites {
	for i := range scope {
		if scope[i].PositionID == positionID {
			return scope[i].Prerequisites
		}
	}
	return nil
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
	if p == nil || p.PositionJobID != execution.ID || p.Done || !p.CurrentData {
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
	return &AutomaticAlbumReadyPosition{CurrentData: true}, nil
}
func (repository *SetupManagerRepository) CompleteAutomaticAlbumReadyPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, failed bool) error {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return errors.New("complete automatic album position: invalid input")
	}
	reason := ""
	if failed {
		reason = "automatic_publication_admission_failed"
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return completeAutomaticAlbumReadyPositionTx(ctx, tx, args, execution, reason, nil)
	})
}

func (repository *SetupManagerRepository) BlockAutomaticAlbumPositionForPrimaryArtist(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return completeAutomaticAlbumReadyPositionTx(ctx, tx, args, execution, "primary_artist_required", nil)
	})
}

func completeAutomaticAlbumReadyPositionTx(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, reason string, operationID *uuid.UUID) error {
	ready, err := lockAutomaticAlbumReadyPosition(ctx, tx, args, execution)
	if err != nil || ready == nil {
		return err
	}
	row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
	if err != nil || row == nil {
		return err
	}
	p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
	p.Done, p.Failed = true, reason != ""
	state := automaticPositionSuperseded
	if operationID != nil {
		state = automaticPositionAdmitted
	} else if p.Failed {
		state = automaticPositionBlocked
	}
	if err := recordAutomaticPositionOutcome(ctx, tx, row, args.PositionID, state, reason, operationID); err != nil {
		return err
	}
	return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
}

func finishAutomaticAlbumPositionsTx(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	anyFailed := false
	for _, position := range scope {
		if p := position.Prerequisites; p == nil || !p.Done {
			return saveAutomaticAlbumPrerequisites(ctx, tx, row, scope)
		} else {
			anyFailed = anyFailed || p.Failed
		}
	}
	return closeAutomaticAlbumPositionsTx(ctx, tx, row, anyFailed)
}

func closeAutomaticAlbumPositionsTx(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, failed bool) error {
	// Legacy scan summary fields describe the completed album only. All
	// individual blockers are already committed in the position outcomes.
	_, err := tx.NewRaw(`WITH request AS (
		DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=? RETURNING apply_operation_id
	), outcomes AS (
		SELECT reason,release_id,position_id FROM automatic_publication_outcome
		WHERE apply_operation_id IN (SELECT apply_operation_id FROM request) AND state='blocked'
	), manual AS (
		SELECT * FROM outcomes WHERE NOT ? AND reason IN (?,?) ORDER BY position_id LIMIT 1
	), lyrics AS (
		SELECT release_id FROM outcomes WHERE ? AND reason=? LIMIT 1
	) UPDATE scan_pipeline_album SET completed_at=clock_timestamp(),failed=?,
		manual_failure_reason=(SELECT reason FROM manual),
		manual_failure_release_id=(SELECT release_id FROM manual),
		manual_failure_position_id=(SELECT position_id FROM manual),
		lyrics_failure_release_id=(SELECT release_id FROM lyrics)
		WHERE apply_operation_id IN (SELECT apply_operation_id FROM request)`, row.ApplyOperationID, row.Delivery, failed,
		ScanPipelineAutomaticAlbumManualSourceRequired, ScanPipelineAutomaticAlbumManualLyricsRequired,
		failed, ScanPipelineAutomaticAlbumLyricsUnavailable, failed).Exec(ctx)
	if err != nil {
		return fmt.Errorf("complete automatic album positions: %w", err)
	}
	return nil
}
