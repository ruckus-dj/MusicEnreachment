package persistence

import (
	"context"
	"encoding/json"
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
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	if err == nil && diagnosticSaved {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, *diagnostic)
	}
	return err
}

func settleAutomaticAlbumPlannerTx(ctx context.Context, tx bun.Tx, applyID, delivery uuid.UUID, failed bool, diagnostic *deliverydiagnostic.Facts) (bool, error) {
	row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, applyID, delivery)
	if err != nil || row == nil {
		return false, err
	}
	active, allDone, childFailed := classifyCurrentAutomaticAlbumPositions(scope)
	if active {
		return false, nil
	}
	proof, proofArgs := automaticAlbumDispatchGrantProof(ctx, row)
	if allDone {
		return false, closeAutomaticAlbumPositionsChecked(ctx, tx, row, childFailed, automaticAlbumAllPositionsDone+" AND "+proof, proofArgs)
	}
	state, reason := automaticPositionSuperseded, ""
	var diagnosticSaved bool
	if failed {
		state, reason = automaticPositionBlocked, "automatic_publication_preparation_failed"
		stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
		if diagnostic != nil && tracked {
			diagnosticSaved, err = writeAutomaticAlbumFailureDiagnostic(ctx, tx, stamp, (PublicationAutoAlbumArgs{}).Kind(),
				applyID, delivery, "album_delivery", delivery, *diagnostic)
			if err != nil {
				return false, err
			}
			if !diagnosticSaved {
				return false, ErrPublicationAlbumDeliveryStale
			}
		}
	}
	return diagnosticSaved, settleUnconsumedAutomaticAlbumPositions(ctx, tx, row, scope, state, reason, failed, proof, proofArgs)
}

func writeAutomaticAlbumFailureDiagnostic(ctx context.Context, tx bun.Tx, stamp deliverydiagnostic.ExecutionStamp, kind string,
	applyID, delivery uuid.UUID, objectKind string, objectID uuid.UUID, facts deliverydiagnostic.Facts) (bool, error) {
	if !stamp.Valid() {
		return false, nil
	}
	output := deliverydiagnostic.DeliveryOutput{
		Facts: facts, Failed: true, Object: &deliverydiagnostic.WorkObject{Kind: objectKind, ID: objectID},
	}
	raw, err := json.Marshal(output.SafeFor(stamp))
	if err != nil {
		return false, fmt.Errorf("encode automatic album diagnostic: %w", err)
	}
	result, err := tx.NewRaw(`UPDATE river_job SET metadata=jsonb_set(metadata,'{output}',?::jsonb,true)
		WHERE id=? AND kind=? AND queue=? AND state='running' AND attempt=? AND attempted_at=?
		AND args->>'apply_operation_id'=? AND args->>'delivery'=?
		AND (?<>'position' OR args->>'position_id'=?)`, string(raw), stamp.JobID, kind, PublicationAutoAlbumQueue,
		stamp.Attempt, stamp.AttemptedAt, applyID.String(), delivery.String(), objectKind, objectID.String()).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("write automatic album diagnostic: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("confirm automatic album diagnostic: %w", err)
	}
	return changed == 1, nil
}

func settleUnconsumedAutomaticAlbumPositions(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow,
	scope []automaticAlbumScopePosition, state automaticPositionOutcome, reason string, failed bool, proof string, proofArgs []any) error {
	// Claim each unconsumed position as finished before writing its outcome.
	// A concurrent dispatch competes on the same ledger key, not on a shared
	// album read lock. A lost claim rolls back all outcomes and diagnostics.
	for _, position := range scope {
		if position.consumedCurrent() {
			continue
		}
		args := append([]any{position.PositionID, failed, row.ApplyOperationID, row.Delivery}, proofArgs...)
		result, err := tx.NewRaw(`INSERT INTO publication_automatic_album_position
			(apply_operation_id,position_id,album_delivery,done,failed)
			SELECT album.apply_operation_id,?,album.album_delivery,true,? FROM publication_automatic_album album
			WHERE album.apply_operation_id=? AND album.album_delivery=? AND (`+proof+`)
			ON CONFLICT (apply_operation_id,position_id) DO NOTHING`, args...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("settle unconsumed automatic album position: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("confirm unconsumed automatic album position settlement: %w", err)
		}
		if changed != 1 {
			return ErrPublicationAlbumDeliveryStale
		}
	}
	if err := recordUnconsumedAutomaticPositionOutcomes(ctx, tx, row, scope, state, reason); err != nil {
		return err
	}
	for _, position := range scope {
		failed = failed || position.Prerequisites != nil && position.Prerequisites.Failed
	}
	return closeAutomaticAlbumPositionsChecked(ctx, tx, row, failed, proof, proofArgs)
}
