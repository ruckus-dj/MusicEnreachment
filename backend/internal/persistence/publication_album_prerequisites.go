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
const automaticAlbumPositionGrantProof = `
	FROM publication_automatic_album album
	WHERE album.apply_operation_id=p.apply_operation_id AND album.album_delivery=p.album_delivery
		AND album.apply_operation_id=? AND album.album_delivery=? AND p.position_id=? AND NOT p.done
		AND album.scope @> jsonb_build_array(jsonb_build_object('position_id',p.position_id::text))
		AND p.position_job_id=? AND `

const automaticAlbumReadyPositionProof = automaticAlbumPositionGrantProof + runningAutomaticAlbumPositionJobSQL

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

func (repository *SetupManagerRepository) CompleteAutomaticAlbumReadyPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, failed bool, diagnostic *deliverydiagnostic.Facts) error {
	if repository == nil || repository.db == nil || execution.ID <= 0 || execution.Attempt <= 0 {
		return errors.New("complete automatic album position: invalid input")
	}
	reason := ""
	if failed {
		reason = "automatic_publication_admission_failed"
	}
	var diagnosticSaved bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if failed && diagnostic != nil {
			if stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx); tracked {
				ready, err := readAutomaticAlbumReadyPosition(ctx, tx, args, execution)
				if err != nil || ready == nil {
					return err
				}
				if execution.AttemptedAt == nil || stamp.JobID != execution.ID || stamp.Attempt != execution.Attempt ||
					!stamp.AttemptedAt.Equal(*execution.AttemptedAt) {
					return ErrPublicationAdmissionConflict
				}
				diagnosticSaved, err = writeAutomaticAlbumFailureDiagnostic(ctx, tx, stamp, args.Kind(), args.ApplyOperationID, args.Delivery,
					"position", args.PositionID, *diagnostic)
				if err != nil {
					return err
				}
				if !diagnosticSaved {
					return ErrPublicationAlbumDeliveryStale
				}
			}
		}
		return consumeAutomaticAlbumReadyPosition(ctx, tx, args, execution, reason, nil)
	})
	if err != nil && !errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return err
	}
	if err == nil && diagnosticSaved {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, *diagnostic)
	}
	return repository.finishCurrentAutomaticAlbumPositions(ctx, args.ApplyOperationID, args.Delivery)
}

func completeAutomaticAlbumReadyPositionTx(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, reason string, operationID *uuid.UUID) error {
	err := consumeAutomaticAlbumReadyPosition(ctx, tx, args, execution, reason, operationID)
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return fmt.Errorf("admit first publication: finish automatic album position: %w: %w", err, ErrPublicationAdmissionConflict)
	}
	return err
}

func consumeAutomaticAlbumReadyPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, reason string, operationID *uuid.UUID) error {
	if execution.ID <= 0 || execution.Attempt <= 0 {
		return ErrPublicationAlbumDeliveryStale
	}
	row, err := changeAutomaticAlbumPosition(ctx, tx, args, execution.ID, "done=true,failed=?", reason != "",
		runningAutomaticAlbumPositionJobSQL, runningAutomaticAlbumPositionJobArgs(args, execution))
	if err != nil {
		return err
	}
	if err := recordAutomaticAlbumReadyPositionOutcome(ctx, tx, row, args.PositionID, reason, operationID); err != nil {
		return err
	}
	return recheckAutomaticAlbumPositionAuthority(ctx, tx, row, args.PositionID,
		runningAutomaticAlbumPositionJobSQL, runningAutomaticAlbumPositionJobArgs(args, execution))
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

func closeAutomaticAlbumPositionsTx(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, failed bool) error {
	err := closeAutomaticAlbumPositionsChecked(ctx, tx, row, failed, "true", nil)
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	return err
}

func closeAutomaticAlbumPositionsChecked(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, failed bool, proof string, proofArgs []any) error {
	// Legacy scan summary fields describe the completed album only. All
	// individual blockers are already committed in the position outcomes.
	args := append([]any{row.ApplyOperationID, row.Delivery}, proofArgs...)
	args = append(args, failed, ScanPipelineAutomaticAlbumManualSourceRequired, ScanPipelineAutomaticAlbumManualLyricsRequired,
		failed, ScanPipelineAutomaticAlbumLyricsUnavailable, failed)
	var closed bool
	err := tx.NewRaw(`WITH request AS (
		DELETE FROM publication_automatic_album album WHERE apply_operation_id=? AND album_delivery=? AND (`+proof+`) RETURNING apply_operation_id
	), outcomes AS (
		SELECT reason,release_id,position_id FROM automatic_publication_outcome
		WHERE apply_operation_id IN (SELECT apply_operation_id FROM request) AND state='blocked'
	), manual AS (
		SELECT * FROM outcomes WHERE NOT ? AND reason IN (?,?) ORDER BY position_id LIMIT 1
	), lyrics AS (
		SELECT release_id FROM outcomes WHERE ? AND reason=? LIMIT 1
	), summary AS (UPDATE scan_pipeline_album SET completed_at=clock_timestamp(),failed=?,
		manual_failure_reason=(SELECT reason FROM manual),
		manual_failure_release_id=(SELECT release_id FROM manual),
		manual_failure_position_id=(SELECT position_id FROM manual),
		lyrics_failure_release_id=(SELECT release_id FROM lyrics)
		WHERE apply_operation_id IN (SELECT apply_operation_id FROM request)
	) SELECT EXISTS (SELECT 1 FROM request)`, args...).Scan(ctx, &closed)
	if err != nil {
		return fmt.Errorf("complete automatic album positions: %w", err)
	}
	if !closed {
		return ErrPublicationAlbumDeliveryStale
	}
	return nil
}
