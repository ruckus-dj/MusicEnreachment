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
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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
	CurrentData bool
	Done        bool
	Failed      bool
}
type automaticAlbumScopePosition struct {
	PublicationAutoAlbumPosition
	FirstLyricsLookup *automaticFirstLyricsLookup  `json:"-"`
	Prerequisites     *automaticAlbumPrerequisites `json:"-"`
}

func (position automaticAlbumScopePosition) consumedCurrent() bool {
	return position.Prerequisites != nil && position.Prerequisites.CurrentData && position.Prerequisites.Done
}

type automaticAlbumPrerequisiteRow struct {
	ApplyOperationID uuid.UUID                  `bun:"apply_operation_id"`
	Delivery         uuid.UUID                  `bun:"album_delivery"`
	OutputEpoch      uuid.UUID                  `bun:"output_epoch"`
	ReleaseID        uuid.UUID                  `bun:"release_id"`
	Scope            json.RawMessage            `bun:"scope"`
	LocalLayout      json.RawMessage            `bun:"local_layout"`
	FirstCoverDemand *automaticFirstCoverDemand `bun:"-"`
}

// Dispatcher transactions take this exact grant after their admission and
// planning gates, but before cover/release/position guards. Saving a lyrics
// result does not take this exclusive grant lock.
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
	if err := readAutomaticAlbumPositions(ctx, tx, &row, scope); err != nil {
		return nil, nil, err
	}
	if err := readAutomaticAlbumAssetDemands(ctx, tx, &row, scope); err != nil {
		return nil, nil, err
	}
	return &row, scope, nil
}

// VerifyAutomaticAlbumPrerequisites avoids contacting providers for an album
// whose layout or threshold is already stale. Admission still re-proves the
// current grant on each position before writing an operation.
func (repository *SetupManagerRepository) VerifyAutomaticAlbumPrerequisites(ctx context.Context, request PublicationAutoAlbumRequest, positionID uuid.UUID, source PublicationSourceSelection) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return validatePublicationAutoAlbum(ctx, tx, PublicationAdmission{
			PositionID: positionID, ExpectedReleaseID: request.ReleaseID,
			ExpectedEpoch: request.OutputEpoch, Source: &source,
		}, &request)
	})
}

// ReadAutomaticAlbumReadyPosition is a routing probe. First admission consumes
// the same position only when its ledger row and exact execution still match.
func (repository *SetupManagerRepository) ReadAutomaticAlbumReadyPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) (*AutomaticAlbumReadyPosition, error) {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return nil, errors.New("read automatic album position: invalid input")
	}
	return readAutomaticAlbumReadyPosition(ctx, repository.db, args, execution)
}

// Use the same proof for the read and the admission write. In the write, p is
// the actual UPDATE target, so a change to the ledger cannot be lost.
const automaticAlbumReadyPositionProof = `
	FROM publication_automatic_album album
	WHERE album.apply_operation_id=p.apply_operation_id AND album.album_delivery=p.album_delivery
		AND album.apply_operation_id=? AND album.album_delivery=? AND p.position_id=? AND NOT p.done
		AND album.scope @> jsonb_build_array(jsonb_build_object('position_id',p.position_id::text))
		AND p.position_job_id=? AND ` + runningAutomaticAlbumPositionJobSQL

// The job proof is independent of the grant's current delivery. A redispatch
// has already rotated the parent when it conditionally removes the old child.
const runningAutomaticAlbumPositionJobSQL = `EXISTS (SELECT 1 FROM river_job j
	WHERE j.id=? AND j.kind=? AND j.queue=? AND j.state='running'
		AND j.attempt=? AND j.attempted_at IS NOT DISTINCT FROM ?
		AND j.args->>'apply_operation_id'=? AND j.args->>'delivery'=? AND j.args->>'position_id'=?)`

func automaticAlbumReadyPositionProofArgs(args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) []any {
	return append([]any{args.ApplyOperationID, args.Delivery, args.PositionID, execution.ID},
		runningAutomaticAlbumPositionJobArgs(args, execution)...)
}

func runningAutomaticAlbumPositionJobArgs(args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) []any {
	return []any{execution.ID, args.Kind(), PublicationAutoAlbumQueue, execution.Attempt, execution.AttemptedAt,
		args.ApplyOperationID.String(), args.Delivery.String(), args.PositionID.String()}
}

func retireRunningAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, nextDelivery uuid.UUID) (bool, error) {
	queryArgs := append([]any{args.ApplyOperationID, args.Delivery, args.PositionID, execution.ID, nextDelivery},
		runningAutomaticAlbumPositionJobArgs(args, execution)...)
	result, err := tx.NewRaw(`DELETE FROM publication_automatic_album_position p USING publication_automatic_album album
		WHERE p.apply_operation_id=? AND p.album_delivery=? AND p.position_id=? AND p.position_job_id=? AND NOT p.done
			AND album.apply_operation_id=p.apply_operation_id AND album.album_delivery=?
			AND album.scope @> jsonb_build_array(jsonb_build_object('position_id',p.position_id::text))
			AND `+runningAutomaticAlbumPositionJobSQL, queryArgs...).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("retire redispatched automatic album position: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read redispatched automatic album position change: %w", err)
	}
	return changed == 1, nil
}

func readAutomaticAlbumReadyPosition(ctx context.Context, db bun.IDB, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) (*AutomaticAlbumReadyPosition, error) {
	if execution.ID <= 0 || execution.Attempt <= 0 {
		return nil, nil
	}
	var ready bool
	err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album_position p WHERE EXISTS
		(SELECT 1`+automaticAlbumReadyPositionProof+`))`,
		automaticAlbumReadyPositionProofArgs(args, execution)...).Scan(ctx, &ready)
	if err != nil {
		return nil, fmt.Errorf("read automatic album position readiness: %w", err)
	}
	if !ready {
		return nil, nil
	}
	return &AutomaticAlbumReadyPosition{CurrentData: true}, nil
}

func lockRunningAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) (*automaticAlbumPrerequisiteRow, error) {
	if execution.ID <= 0 || execution.Attempt <= 0 {
		return nil, nil
	}
	row, err := lockAutomaticAlbumPosition(ctx, tx, args, execution.ID)
	if err != nil || row == nil {
		return nil, err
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
	return row, nil
}
func (repository *SetupManagerRepository) CompleteAutomaticAlbumReadyPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, failed bool, diagnostic *deliverydiagnostic.Facts) error {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return errors.New("complete automatic album position: invalid input")
	}
	reason := ""
	if failed {
		reason = "automatic_publication_admission_failed"
	}
	var diagnosticSaved bool
	if err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, err := lockRunningAutomaticAlbumPosition(ctx, tx, args, execution)
		if err != nil || row == nil {
			return err
		}
		if err := completeLockedAutomaticAlbumReadyPosition(ctx, tx, row, args, execution.ID, reason, nil); err != nil {
			return err
		}
		if failed && diagnostic != nil {
			diagnosticSaved, err = writeDetachedFailureDiagnosticTx(ctx, tx.Tx, execution.ID, deliverydiagnostic.DeliveryOutput{
				Facts: *diagnostic, Object: &deliverydiagnostic.WorkObject{Kind: "position", ID: args.PositionID},
			})
		}
		return err
	}); err != nil {
		return err
	}
	if diagnosticSaved {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, *diagnostic)
	}
	return repository.finishCurrentAutomaticAlbumPositions(ctx, args.ApplyOperationID, args.Delivery)
}

func completeAutomaticAlbumReadyPositionTx(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, reason string, operationID *uuid.UUID) error {
	var row automaticAlbumPrerequisiteRow
	err := sql.ErrNoRows
	if execution.ID > 0 && execution.Attempt > 0 {
		queryArgs := append([]any{reason != ""}, automaticAlbumReadyPositionProofArgs(args, execution)...)
		err = tx.NewRaw(`UPDATE publication_automatic_album_position AS p SET done=true,failed=?`+
			automaticAlbumReadyPositionProof+`
			RETURNING album.apply_operation_id,album.album_delivery,album.output_epoch,album.release_id`,
			queryArgs...).Scan(ctx, &row)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if operationID != nil {
			return ErrPublicationAdmissionConflict
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("consume ready automatic album position: %w", err)
	}
	return recordAutomaticAlbumReadyPositionOutcome(ctx, tx, &row, args.PositionID, reason, operationID)
}

func completeLockedAutomaticAlbumReadyPosition(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, args AutomaticAlbumPositionArgs, jobID int64, reason string, operationID *uuid.UUID) error {
	if err := completeAutomaticAlbumPosition(ctx, tx, args, jobID, reason != ""); err != nil {
		return err
	}
	return recordAutomaticAlbumReadyPositionOutcome(ctx, tx, row, args.PositionID, reason, operationID)
}

func recordAutomaticAlbumReadyPositionOutcome(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, reason string, operationID *uuid.UUID) error {
	state := automaticPositionSuperseded
	if operationID != nil {
		state = automaticPositionAdmitted
	} else if reason != "" {
		state = automaticPositionBlocked
	}
	return recordAutomaticPositionOutcome(ctx, tx, row, positionID, state, reason, operationID)
}

func classifyCurrentAutomaticAlbumPositions(scope []automaticAlbumScopePosition) (active, allDone, failed bool) {
	allDone = len(scope) > 0
	for _, position := range scope {
		p := position.Prerequisites
		switch {
		case p == nil || !p.CurrentData:
			allDone = false
		case !p.Done:
			allDone = false
			active = true
		default:
			failed = failed || p.Failed
		}
	}
	return active, allDone, failed
}

func finishAutomaticAlbumPositionsTx(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	if _, allDone, failed := classifyCurrentAutomaticAlbumPositions(scope); allDone {
		return closeAutomaticAlbumPositionsTx(ctx, tx, row, failed)
	}
	return nil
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
