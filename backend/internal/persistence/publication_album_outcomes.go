package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

type automaticPositionOutcome string

const (
	automaticPositionAdmitted   automaticPositionOutcome = "admitted"
	automaticPositionSuperseded automaticPositionOutcome = "superseded"
	automaticPositionBlocked    automaticPositionOutcome = "blocked"
)

// AutomaticPublicationOutcome describes preparation/admission, not file
// publication. Only the linked publication operation owns the write.
type AutomaticPublicationOutcome struct {
	ApplyOperationID       uuid.UUID  `json:"apply_operation_id"`
	ReleaseID              uuid.UUID  `json:"release_id"`
	PositionID             uuid.UUID  `json:"position_id"`
	ReleaseTitle           string     `json:"release_title,omitempty"`
	TrackTitle             string     `json:"track_title,omitempty"`
	State                  string     `json:"state" enum:"admitted,superseded,blocked"`
	Reason                 string     `json:"reason,omitempty"`
	Warning                string     `json:"warning,omitempty"`
	PublicationOperationID *uuid.UUID `json:"publication_operation_id,omitempty"`
	RecordedAt             time.Time  `json:"recorded_at"`
}

func (repository *SetupManagerRepository) ListRecentAutomaticPublicationOutcomes(ctx context.Context) ([]AutomaticPublicationOutcome, error) {
	var outcomes []AutomaticPublicationOutcome
	err := repository.db.NewRaw(`WITH reportable AS (
		SELECT outcome.*,
			CASE WHEN outcome.state='blocked' THEN 0 WHEN outcome.warning<>'' THEN 1 ELSE 2 END AS priority,
			CASE WHEN outcome.warning='' OR outcome.state='blocked' THEN outcome.position_id END AS outcome_target
		FROM automatic_publication_outcome outcome
		JOIN publication_namespace_state namespace ON namespace.singleton AND namespace.output_epoch=outcome.output_epoch
		WHERE outcome.state<>'blocked' OR NOT EXISTS (
			SELECT 1 FROM track_publication current WHERE current.epoch=outcome.output_epoch AND current.position_id=outcome.position_id
		)
	), recent AS (
		SELECT DISTINCT ON (priority,release_id,outcome_target) * FROM reportable
		ORDER BY priority,release_id,outcome_target,recorded_at DESC,apply_operation_id
	) SELECT outcome.apply_operation_id,outcome.release_id,outcome.position_id,
		COALESCE(release.title,'') AS release_title,COALESCE(track.title,'') AS track_title,
		outcome.state,outcome.reason,outcome.warning,outcome.publication_operation_id,outcome.recorded_at
		FROM recent outcome
		JOIN local_release release ON release.id=outcome.release_id
		LEFT JOIN release_track position ON position.id=outcome.position_id AND position.release_id=outcome.release_id
		LEFT JOIN local_track track ON track.id=position.track_id
		WHERE outcome.state<>'blocked' OR position.id IS NOT NULL
		ORDER BY outcome.priority,outcome.recorded_at DESC,outcome.apply_operation_id,outcome.position_id LIMIT 50`).Scan(ctx, &outcomes)
	return outcomes, err
}

func recordAutomaticPositionOutcome(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, state automaticPositionOutcome, reason string, operationID *uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `WITH saved AS (
		INSERT INTO automatic_publication_outcome (apply_operation_id,output_epoch,release_id,position_id,
			state,reason,warning,publication_operation_id)
		VALUES (?,?,?,?,?,?,COALESCE((SELECT CASE WHEN ?='admitted' AND mode='automatic'
			AND automatic_source_cover->>'version'='2' AND warning=? THEN warning END
			FROM release_publication_cover WHERE release_id=?),''),?)
		ON CONFLICT (apply_operation_id,position_id) DO UPDATE SET
			output_epoch=EXCLUDED.output_epoch,release_id=EXCLUDED.release_id,
			state=EXCLUDED.state,reason=EXCLUDED.reason,warning=EXCLUDED.warning,
			publication_operation_id=EXCLUDED.publication_operation_id,recorded_at=EXCLUDED.recorded_at
		WHERE automatic_publication_outcome.state<>'admitted' OR EXCLUDED.state='admitted'
		RETURNING 1
	) SELECT pg_notify(?, '') WHERE EXISTS (SELECT 1 FROM saved)`,
		row.ApplyOperationID, row.OutputEpoch, row.ReleaseID, positionID, state, reason, state,
		AutomaticFirstCoverProviderWarning, row.ReleaseID, operationID, PipelineChangeChannel); err != nil {
		return fmt.Errorf("record automatic publication position outcome: %w", err)
	}
	return nil
}

func recordUnconsumedAutomaticPositionOutcomes(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition, state automaticPositionOutcome, reason string) error {
	for _, position := range scope {
		if !position.consumedCurrent() {
			positionState, positionReason := state, reason
			if state == automaticPositionBlocked {
				var stillUnpublished bool
				if err := tx.NewRaw(`SELECT EXISTS (
					SELECT 1 FROM release_track position WHERE position.id=? AND position.release_id=?
					AND NOT EXISTS (SELECT 1 FROM track_publication current WHERE current.epoch=? AND current.position_id=position.id)
				)`, position.PositionID, row.ReleaseID, row.OutputEpoch).Scan(ctx, &stillUnpublished); err != nil {
					return err
				}
				if !stillUnpublished {
					positionState, positionReason = automaticPositionSuperseded, ""
				}
			}
			if err := recordAutomaticPositionOutcome(ctx, tx, row, position.PositionID, positionState, positionReason, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (repository *SetupManagerRepository) SettleAutomaticAlbumPlanner(ctx context.Context, applyID, delivery uuid.UUID, failed bool, diagnostic *deliverydiagnostic.Facts) error {
	var diagnosticSaved bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		diagnosticSaved, err = settleAutomaticAlbumPlannerTx(ctx, tx, applyID, delivery, failed, diagnostic)
		return err
	})
	if err == nil && diagnosticSaved {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, *diagnostic)
	}
	return err
}

func settleAutomaticAlbumPlannerTx(ctx context.Context, tx bun.Tx, applyID, delivery uuid.UUID, failed bool, diagnostic *deliverydiagnostic.Facts) (bool, error) {
	row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, applyID, delivery)
	if err != nil || row == nil {
		return false, err
	}
	active, allDone, childFailed := classifyCurrentAutomaticAlbumPositions(scope)
	if active {
		return false, nil
	}
	if allDone {
		return false, closeAutomaticAlbumPositionsTx(ctx, tx, row, childFailed)
	}
	state, reason := automaticPositionSuperseded, ""
	var diagnosticSaved bool
	if failed {
		state, reason = automaticPositionBlocked, "automatic_publication_preparation_failed"
		stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
		if diagnostic != nil && tracked {
			// The grant is already locked; don't wait on a River row locked by a competing transaction.
			var jobID int64
			err := tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND kind=? AND queue=? AND state='running'
				AND attempt=? AND attempted_at=? AND args->>'apply_operation_id'=? AND args->>'delivery'=? FOR UPDATE NOWAIT`,
				stamp.JobID, (PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue,
				stamp.Attempt, stamp.AttemptedAt, applyID.String(), delivery.String()).Scan(ctx, &jobID)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("lock automatic album planner job: %w", err)
			}
			diagnosticSaved, err = writeDetachedFailureDiagnosticTx(ctx, tx.Tx, jobID, deliverydiagnostic.DeliveryOutput{
				Facts: *diagnostic, Object: &deliverydiagnostic.WorkObject{Kind: "album_delivery", ID: delivery},
			})
			if err != nil {
				return false, err
			}
		}
	}
	if err := recordUnconsumedAutomaticPositionOutcomes(ctx, tx, row, scope, state, reason); err != nil {
		return false, err
	}
	for _, position := range scope {
		failed = failed || position.Prerequisites != nil && position.Prerequisites.Failed
	}
	return diagnosticSaved, closeAutomaticAlbumPositionsTx(ctx, tx, row, failed)
}
