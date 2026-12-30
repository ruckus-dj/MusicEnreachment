package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// LibraryFirstCoversQueue lets automatic first-cover work wait for the shared
// CAA request pool without waiting behind a high-cardinality edition gallery.
const LibraryFirstCoversQueue = "library-first-covers"

// Exact legacy jobs still belong to their original demand, including jobs
// already running at upgrade. Only new deliveries use the new queue.
const automaticFirstCoverQueuesSQL = "('" + LibraryFirstCoversQueue + "','" + LibraryReleaseCoversQueue + "')"

type AutomaticAlbumFirstCoverArgs struct {
	ApplyOperationID uuid.UUID `json:"apply_operation_id"`
	Delivery         uuid.UUID `json:"delivery"`
	ReleaseID        uuid.UUID `json:"release_id"`
	EditionID        uuid.UUID `json:"edition_id"` // Nil UUID means an unlinked local edition.
	PositionID       uuid.UUID `json:"position_id"`
	Fallback         bool      `json:"fallback,omitempty"`
}

func (AutomaticAlbumFirstCoverArgs) Kind() string { return "automatic_album_first_cover_v1" }

type automaticFirstCoverDemand struct {
	MediaStage string    `bun:"media_stage"`
	MediaOp    uuid.UUID `bun:"mb_operation_id"`
	MediaTry   int       `bun:"mb_attempt"`
	EditionID  uuid.UUID `bun:"edition_id"`
	PositionID uuid.UUID `bun:"position_id"`
	JobID      int64     `bun:"job_id"`
	Exhausted  bool      `bun:"exhausted"`
	Fallback   bool      `bun:"fallback"`
}

var ErrAutomaticAlbumFirstCoverUnavailable = errors.New("automatic album cover unavailable; review the release cover or retry publication")
var ErrPublicationAlbumArtworkChanged = errors.New("automatic album artwork changed")

// ErrAutomaticAlbumFirstCoverSatisfied means the exact cover prerequisite is
// already usable. The planner can continue without another repair or wake.
var ErrAutomaticAlbumFirstCoverSatisfied = errors.New("automatic album first cover already satisfied")

// EnqueueAutomaticAlbumFirstCover persists demand, not a result or provider
// owner. A different producer can satisfy it by committing current facts.
func (repository *SetupManagerRepository) EnqueueAutomaticAlbumFirstCover(ctx context.Context, request PublicationAutoAlbumRequest, positionID, editionID uuid.UUID, client RiverInserter) (bool, error) {
	if client == nil || positionID == uuid.Nil {
		return false, errors.New("enqueue automatic first cover: missing position or client")
	}
	requested, failed := false, false
	attemptedWrite := false
	var grant *automaticAlbumPrerequisiteRow
	var dispatch func(context.Context, bun.Tx) error
	err := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		if len(scope) != len(request.Scope) || row.ReleaseID != request.ReleaseID || row.OutputEpoch != request.OutputEpoch {
			return automaticAlbumDispatchConflict("cover_demand_grant_changed", albumGrantChange(ctx, row, request, len(scope)))
		}
		if len(scope) == 0 {
			return automaticAlbumDispatchConflict("cover_demand_grant_changed", ErrPublicationAdmissionConflict)
		}
		for i, position := range scope {
			if !reflect.DeepEqual(position.PublicationAutoAlbumPosition, request.Scope[i]) {
				return automaticAlbumDispatchConflict("cover_demand_scope_changed",
					deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, "album_scope", true, true, true))
			}
		}
		grant = row
		plan, err := planAutomaticFirstCoverDemand(ctx, tx, row, scope, positionID, editionID)
		if err != nil || plan.pending {
			requested = plan.pending
			return err
		}
		dispatch = func(ctx context.Context, tx bun.Tx) error {
			if err := recheckAutomaticAlbumDemandAuthority(ctx, tx, row, "cover_demand_transition_grant_changed"); err != nil {
				return err
			}
			live, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, row.ApplyOperationID, row.Delivery)
			if err != nil {
				return err
			}
			// The mutable demand is not the grant. A producer may have
			// finished or another planner may now own the same repair.
			plan, err := planAutomaticFirstCoverDemand(ctx, tx, live, scope, positionID, editionID)
			if err != nil || plan.pending {
				requested = plan.pending
				return err
			}
			attemptedWrite = true
			if plan.exhausted {
				if err := settleCurrentFirstCoverFailure(ctx, tx, live); err != nil {
					return err
				}
				if err := recordUnconsumedAutomaticPositionOutcomes(ctx, tx, live, scope, automaticPositionBlocked, string(ScanPipelineAutomaticAlbumCoverUnavailable)); err != nil {
					return err
				}
				failed = true
			} else if err := insertAutomaticFirstCoverDelivery(ctx, tx, live, positionID, editionID, plan.fallback, client); err != nil {
				return err
			}
			requested = true
			return nil
		}
		return nil
	})
	if err == nil && dispatch != nil {
		err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, dispatch)
	}
	if attemptedWrite && automaticAlbumDemandWriteRace(err) {
		// In particular, RR may lose to the producer's UPDATE after we
		// inserted a repair job. RunInTx has rolled back that job.
		var pending bool
		probeErr := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
			if err := recheckAutomaticAlbumDemandAuthority(ctx, tx, grant, "cover_demand_transition_grant_changed"); err != nil {
				return err
			}
			row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, grant.ApplyOperationID, grant.Delivery)
			if err != nil {
				return err
			}
			plan, err := planAutomaticFirstCoverDemand(ctx, tx, row, scope, positionID, editionID)
			pending = plan.pending
			return err
		})
		if probeErr != nil || pending {
			return pending, probeErr
		}
	}
	if err == nil && failed {
		return true, ErrAutomaticAlbumFirstCoverUnavailable
	}
	return requested, err
}

type automaticFirstCoverDemandPlan struct {
	pending   bool // an existing handoff owns the next step
	fallback  bool
	exhausted bool
}

// No writes or provider calls: a satisfied fact outranks retired repair work.
func planAutomaticFirstCoverDemand(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition, positionID, editionID uuid.UUID) (automaticFirstCoverDemandPlan, error) {
	var plan automaticFirstCoverDemandPlan
	for _, position := range scope {
		if position.Prerequisites != nil && !position.consumedCurrent() {
			return automaticFirstCoverDemandPlan{pending: true}, nil
		}
	}
	if target := automaticAlbumLyricsDemandAt(scope, positionID); target == nil || target.consumedCurrent() {
		return plan, automaticAlbumDispatchConflict("cover_demand_position_unavailable", ErrPublicationAdmissionConflict)
	}
	demand := row.FirstCoverDemand
	if demand != nil && demand.EditionID == editionID {
		plan.exhausted = demand.Exhausted
		if demand.JobID > 0 && !plan.exhausted {
			state, err := automaticFirstCoverDeliveryState(ctx, tx, row, demand)
			if err != nil {
				return plan, err
			}
			if automaticFirstCoverDeliveryActive(state) {
				return automaticFirstCoverDemandPlan{pending: true}, nil
			}
			plan.fallback, plan.exhausted = nextAutomaticFirstCoverDelivery(state, demand)
		}
	}
	var current *LibraryFirstPublicationContext
	if err := readLibraryFirstPublicationContextTx(ctx, tx, row.ReleaseID, positionID, &current); err != nil {
		return plan, err
	}
	if current.Library.ActiveEpoch != row.OutputEpoch {
		return plan, automaticAlbumDispatchConflict("cover_demand_epoch_changed",
			deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, "output_epoch", true, true, true))
	}
	if current.ArtworkEditionMBID != editionID {
		return plan, automaticAlbumDispatchConflict("cover_demand_edition_changed", ErrPublicationAlbumEditionChanged)
	}
	ready, err := automaticAlbumSnapshotCover(ctx, tx, current)
	if ready && err == nil {
		err = ErrAutomaticAlbumFirstCoverSatisfied
	}
	return plan, err
}

func insertAutomaticFirstCoverDelivery(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID, editionID uuid.UUID, fallback bool, client RiverInserter) error {
	job, err := client.InsertTx(ctx, tx.Tx, AutomaticAlbumFirstCoverArgs{
		ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery, ReleaseID: row.ReleaseID,
		EditionID: editionID, PositionID: positionID, Fallback: fallback,
	}, &river.InsertOpts{Queue: LibraryFirstCoversQueue, MaxAttempts: 5, Priority: 1})
	if err != nil {
		return fmt.Errorf("enqueue automatic first cover: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID <= 0 {
		return errors.New("enqueue automatic first cover: missing job identity")
	}
	return replaceAutomaticFirstCoverDemand(ctx, tx, row, automaticFirstCoverDemand{
		EditionID: editionID, PositionID: positionID, JobID: job.Job.ID, Fallback: fallback,
	})
}

func replaceAutomaticFirstCoverDemand(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, next automaticFirstCoverDemand) error {
	old := row.FirstCoverDemand
	if old == nil {
		result, err := tx.NewRaw(`INSERT INTO publication_automatic_album_cover_demand
			(apply_operation_id,album_delivery,position_id,edition_id,job_id,exhausted,fallback)
			SELECT d.apply_operation_id,d.album_delivery,d.position_id,?,NULLIF(?,0),?,?
			FROM (VALUES (?::uuid,?::uuid,?::uuid)) d(apply_operation_id,album_delivery,position_id)
			JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
			WHERE album.release_id=? AND album.output_epoch=? AND `+automaticAlbumDispatchPositionAvailableSQL+`
			ON CONFLICT (apply_operation_id,album_delivery) DO NOTHING`, next.EditionID, next.JobID, next.Exhausted,
			next.Fallback, row.ApplyOperationID, row.Delivery, next.PositionID, row.ReleaseID, row.OutputEpoch).Exec(ctx)
		return checkAutomaticAlbumDispatchWrite(result, err, "register automatic first cover demand")
	}
	result, err := tx.NewRaw(`UPDATE publication_automatic_album_cover_demand demand
		SET position_id=d.position_id,edition_id=?,job_id=NULLIF(?,0),exhausted=?,fallback=?,
			mb_operation_id=NULL,mb_attempt=NULL,mb_checkpoint=NULL
		FROM (VALUES (?::uuid,?::uuid,?::uuid)) d(apply_operation_id,album_delivery,position_id)
		JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
		WHERE demand.apply_operation_id=d.apply_operation_id AND demand.album_delivery=d.album_delivery
			AND album.release_id=? AND album.output_epoch=? AND demand.position_id=? AND demand.edition_id=?
			AND demand.job_id IS NOT DISTINCT FROM NULLIF(?,0) AND demand.exhausted=? AND demand.fallback=?
			AND COALESCE(demand.mb_checkpoint->>'stage','')=?
			AND `+automaticAlbumDispatchPositionAvailableSQL, next.EditionID, next.JobID, next.Exhausted, next.Fallback,
		row.ApplyOperationID, row.Delivery, next.PositionID, row.ReleaseID, row.OutputEpoch, old.PositionID, old.EditionID,
		old.JobID, old.Exhausted, old.Fallback, old.MediaStage).Exec(ctx)
	if err := checkAutomaticAlbumDispatchWrite(result, err, "replace automatic first cover demand"); err != nil {
		return err
	}
	if old.MediaStage != "" {
		return CleanupMediaLookupTx(ctx, tx, old.MediaOp, old.MediaTry)
	}
	return nil
}

func nextAutomaticFirstCoverDelivery(state string, demand *automaticFirstCoverDemand) (fallback, exhausted bool) {
	if state == "" {
		// Deletion proves neither a download failure nor exhaustion.
		return demand.Fallback, false
	}
	// A terminal provider job without a committed outcome still owes the
	// fallback. Local/manual image preparation has no provider fallback.
	if !demand.Fallback && demand.EditionID != uuid.Nil {
		return true, false
	}
	return false, true
}

func automaticFirstCoverDeliveryActive(state string) bool {
	return state != "" && state != "completed" && state != "discarded" && state != "cancelled"
}

func automaticFirstCoverDeliveryState(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, demand *automaticFirstCoverDemand) (string, error) {
	if demand.MediaStage == "waiting" || demand.MediaStage == "ready" {
		return "waiting_for_lookup", nil
	}
	var state string
	err := tx.NewRaw(`SELECT state FROM river_job WHERE id=? AND kind=? AND queue IN `+automaticFirstCoverQueuesSQL+`
		AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'release_id'=? AND args->>'edition_id'=?
		AND args->>'position_id'=? AND COALESCE(args->'fallback','false'::jsonb)=to_jsonb(?::boolean)`,
		demand.JobID, (AutomaticAlbumFirstCoverArgs{}).Kind(),
		row.ApplyOperationID.String(), row.Delivery.String(), row.ReleaseID.String(), demand.EditionID.String(), demand.PositionID.String(), demand.Fallback).Scan(ctx, &state)
	if errors.Is(err, sql.ErrNoRows) {
		if demand.MediaStage == "resume" {
			return "awaiting_recovery", nil
		}
		err = nil
	}
	return state, err
}

// RecoverAutomaticFirstCoverDeliveries repairs terminal notifications lost
// across crashes, cancellation, or River pruning. A zero jobID is catch-up.
func (repository *SetupManagerRepository) RecoverAutomaticFirstCoverDeliveries(ctx context.Context, jobID int64, client RiverInserter) error {
	type owner struct {
		ApplyID  uuid.UUID `bun:"apply_operation_id"`
		Delivery uuid.UUID `bun:"album_delivery"`
	}
	query := `SELECT album.apply_operation_id,album.album_delivery
		FROM publication_automatic_album album
		JOIN publication_automatic_album_cover_demand demand USING (apply_operation_id,album_delivery)
		LEFT JOIN river_job job ON job.id=demand.job_id
		WHERE demand.job_id IS NOT NULL AND NOT demand.exhausted
		AND (job.id IS NULL OR job.state IN ('completed','discarded','cancelled')
			OR job.kind<>? OR job.queue NOT IN ` + automaticFirstCoverQueuesSQL + `
			OR job.args->>'apply_operation_id' IS DISTINCT FROM album.apply_operation_id::text
			OR job.args->>'delivery' IS DISTINCT FROM album.album_delivery::text
			OR job.args->>'release_id' IS DISTINCT FROM album.release_id::text
			OR job.args->>'edition_id' IS DISTINCT FROM demand.edition_id::text
			OR job.args->>'position_id' IS DISTINCT FROM demand.position_id::text
			OR COALESCE(job.args->'fallback','false'::jsonb) IS DISTINCT FROM to_jsonb(demand.fallback))
		AND (?=0 OR demand.job_id=?)
		ORDER BY album.apply_operation_id`
	var owners []owner
	if err := repository.db.NewRaw(query, (AutomaticAlbumFirstCoverArgs{}).Kind(), jobID, jobID).Scan(ctx, &owners); err != nil {
		return fmt.Errorf("find unresolved automatic first cover deliveries: %w", err)
	}
	var result error
	for _, owner := range owners {
		err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
			row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, owner.ApplyID, owner.Delivery)
			if err != nil || row == nil || len(scope) == 0 {
				return err
			}
			demand := row.FirstCoverDemand
			if demand == nil || demand.JobID <= 0 || demand.Exhausted || jobID != 0 && demand.JobID != jobID {
				return nil
			}
			if demand.MediaStage != "" {
				if handled, err := albumMedia.wake(ctx, tx, client, demand.JobID); err != nil || handled {
					return err
				}
			}
			state, err := automaticFirstCoverDeliveryState(ctx, tx, row, demand)
			if err != nil || automaticFirstCoverDeliveryActive(state) {
				return err
			}
			fallback, exhausted := nextAutomaticFirstCoverDelivery(state, demand)
			if !exhausted {
				return insertAutomaticFirstCoverDelivery(ctx, tx, row, demand.PositionID, demand.EditionID, fallback, client)
			}
			next := *demand
			next.Exhausted = exhausted
			if err := replaceAutomaticFirstCoverDemand(ctx, tx, row, next); err != nil {
				return err
			}
			return enqueueAutomaticAlbumDispatcherWake(ctx, tx, PublicationAutoAlbumArgs{
				ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery,
			}, client)
		})
		result = errors.Join(result, err)
	}
	return result
}

func settleCurrentFirstCoverFailure(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow) error {
	demand := row.FirstCoverDemand
	var changed bool
	err := tx.NewRaw(`WITH closed AS (
		DELETE FROM publication_automatic_album album USING publication_automatic_album_cover_demand d
		WHERE album.apply_operation_id=? AND album.album_delivery=? AND album.release_id=? AND album.output_epoch=?
			AND d.apply_operation_id=album.apply_operation_id AND d.album_delivery=album.album_delivery
			AND d.position_id=? AND d.edition_id=? AND COALESCE(d.job_id,0)=? AND d.exhausted=? AND d.fallback=?
			AND `+automaticAlbumDispatchPositionAvailableSQL+`
		RETURNING album.apply_operation_id,album.release_id
	), settled AS (
		UPDATE scan_pipeline_album album SET completed_at=clock_timestamp(),failed=true,
			artwork_failure_reason=?,artwork_failure_release_id=closed.release_id
		FROM closed WHERE album.apply_operation_id=closed.apply_operation_id AND album.completed_at IS NULL
		RETURNING 1
	), notified AS (
		SELECT pg_notify(?, '') FROM settled
	)
	SELECT EXISTS (SELECT 1 FROM closed) FROM (SELECT count(*) FROM notified) notification`,
		row.ApplyOperationID, row.Delivery, row.ReleaseID, row.OutputEpoch, demand.PositionID, demand.EditionID,
		demand.JobID, demand.Exhausted, demand.Fallback, ScanPipelineAutomaticAlbumCoverUnavailable,
		PipelineChangeChannel).Scan(ctx, &changed)
	if err != nil {
		return fmt.Errorf("settle automatic first cover and scan attribution: %w", err)
	}
	if !changed {
		return automaticAlbumDispatchConflict("cover_demand_terminal_write_lost", ErrPublicationAdmissionConflict)
	}
	return nil
}

// FinishAutomaticAlbumFirstCover changes only exact delivery bookkeeping. The
// dispatcher re-reads current cover facts even on a terminal notification.
func (repository *SetupManagerRepository) FinishAutomaticAlbumFirstCover(ctx context.Context, args AutomaticAlbumFirstCoverArgs, execution AutomaticAlbumJobExecution, exhausted bool, client RiverInserter, diagnostic *deliverydiagnostic.DeliveryOutput) error {
	var diagnosticSaved bool
	jobMatch := `SELECT 1 FROM river_job j WHERE j.id=? AND j.kind=? AND j.queue IN ` + automaticFirstCoverQueuesSQL + `
		AND j.attempt=? AND j.attempted_at IS NOT DISTINCT FROM ? AND j.state='running'
		AND j.args->>'apply_operation_id'=? AND j.args->>'delivery'=? AND j.args->>'release_id'=?
		AND j.args->>'edition_id'=? AND j.args->>'position_id'=?
		AND COALESCE(j.args->'fallback','false'::jsonb)=to_jsonb(?::boolean)`
	jobArgs := []any{execution.ID, args.Kind(), execution.Attempt, execution.AttemptedAt,
		args.ApplyOperationID.String(), args.Delivery.String(), args.ReleaseID.String(),
		args.EditionID.String(), args.PositionID.String(), args.Fallback}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		writeArgs := []any{exhausted, exhausted, args.ApplyOperationID, args.Delivery, args.ReleaseID,
			args.EditionID, args.PositionID, args.Fallback, execution.ID}
		// Release exactly the projection detached by the successful CAS.
		var versionOwner *uuid.UUID
		var versionAttempt int
		var positionID uuid.UUID
		err := tx.NewRaw(`UPDATE publication_automatic_album_cover_demand d
			SET exhausted=?,job_id=CASE WHEN ? THEN d.job_id END,
				mb_operation_id=NULL,mb_attempt=NULL,mb_checkpoint=NULL
			FROM publication_automatic_album album
			WHERE d.apply_operation_id=album.apply_operation_id AND d.album_delivery=album.album_delivery
			AND d.apply_operation_id=? AND d.album_delivery=? AND album.release_id=?
			AND d.edition_id=? AND d.position_id=? AND d.fallback=? AND d.job_id=? AND NOT d.exhausted
			AND (d.mb_checkpoint IS NULL OR d.mb_checkpoint->>'stage'='resume')
			AND `+automaticAlbumDispatchPositionAvailableSQL+`
			AND EXISTS (`+jobMatch+`)
			RETURNING d.position_id,old.mb_operation_id,COALESCE(old.mb_attempt,0)`, append(writeArgs, jobArgs...)...).
			Scan(ctx, &positionID, &versionOwner, &versionAttempt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("finish automatic first cover delivery: %w", err)
		}
		if err := recheckAutomaticAlbumAssetExecution(ctx, tx, jobMatch, jobArgs); err != nil {
			return err
		}
		if versionOwner != nil {
			if err := CleanupMediaLookupTx(ctx, tx, *versionOwner, versionAttempt); err != nil {
				return err
			}
		}
		if diagnostic != nil {
			output := *diagnostic
			output.Object = &deliverydiagnostic.WorkObject{Kind: "position", ID: positionID}
			diagnosticSaved, err = writeDetachedFailureDiagnosticTx(ctx, tx.Tx, execution.ID, output)
			if err != nil {
				return err
			}
		}
		return enqueueAutomaticAlbumDispatcherWake(ctx, tx, PublicationAutoAlbumArgs{
			ApplyOperationID: args.ApplyOperationID, Delivery: args.Delivery,
		}, client)
	})
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	if err == nil && diagnosticSaved {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, diagnostic.Facts)
	}
	return err
}

func enqueueAutomaticAlbumDispatcherWake(ctx context.Context, tx bun.Tx, args PublicationAutoAlbumArgs, client RiverInserter) error {
	jobID, err := insertAutomaticAlbumDispatcherWake(ctx, tx, args, client, nil)
	if err != nil {
		return err
	}
	result, err := tx.NewRaw(`UPDATE scan_pipeline_album scan SET job_id=?
		WHERE scan.apply_operation_id=? AND scan.completed_at IS NULL AND scan.job_id<>?
			AND scan.job_id=(SELECT observed.job_id FROM scan_pipeline_album observed
				WHERE observed.apply_operation_id=scan.apply_operation_id)
			AND EXISTS (SELECT 1 FROM publication_automatic_album album
				WHERE album.apply_operation_id=scan.apply_operation_id AND album.album_delivery=?)`,
		jobID, args.ApplyOperationID, jobID, args.Delivery).Exec(ctx)
	if err != nil {
		return fmt.Errorf("hand off exact automatic album dispatcher wake: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read automatic album dispatcher wake attribution count: %w", err)
	}
	if count == 0 {
		// Not all grants have scan attribution. Only a live grant can wake.
		var live bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_automatic_album
			WHERE apply_operation_id=? AND album_delivery=?)`, args.ApplyOperationID, args.Delivery).Scan(ctx, &live); err != nil {
			return err
		}
		if !live {
			return ErrPublicationAlbumDeliveryStale
		}
	}
	return nil
}

func insertAutomaticAlbumDispatcherWake(ctx context.Context, tx bun.Tx, args PublicationAutoAlbumArgs, client RiverInserter, metadata json.RawMessage) (int64, error) {
	if client == nil {
		return 0, errors.New("enqueue automatic album dispatcher wake: missing client")
	}
	job, err := client.InsertTx(ctx, tx.Tx, args, &river.InsertOpts{Queue: PublicationAutoAlbumQueue, Metadata: metadata})
	if err != nil {
		return 0, fmt.Errorf("enqueue automatic album dispatcher wake: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID <= 0 {
		return 0, errors.New("enqueue automatic album dispatcher wake: missing job identity")
	}
	return job.Job.ID, nil
}

func enqueueAutomaticAlbumDispatcherCoverFactWake(ctx context.Context, tx bun.Tx, applyID uuid.UUID, key automaticFirstCoverDemandKey, client RiverInserter) error {
	filter, value := key.demandFilter()
	args := PublicationAutoAlbumArgs{ApplyOperationID: applyID}
	generation := uuid.New()
	for tries := 0; ; tries++ {
		err := tx.NewRaw(`SELECT album.album_delivery`+filter+` AND album.apply_operation_id=?`, value, applyID).Scan(ctx, &args.Delivery)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("resolve current automatic album cover wake demand: %w", err)
		}
		if tries == 4 {
			return fmt.Errorf("automatic album cover wake repeatedly lost its delivery: %w", ErrPublicationAdmissionConflict)
		}
		// Record the actual producer signal on its current demand, whether
		// or not there is a scan to attribute it to. A return can rotate
		// the demand while we write; in that case resolve the new grant.
		var observed uuid.UUID
		err = tx.NewRaw(`UPDATE publication_automatic_album_cover_demand target SET planner_wake_generation=?
			WHERE target.apply_operation_id=? AND target.album_delivery=?
				AND EXISTS (SELECT 1`+filter+` AND album.apply_operation_id=target.apply_operation_id
					AND album.album_delivery=target.album_delivery)
			RETURNING target.planner_wake_generation`,
			generation, applyID, args.Delivery, value).Scan(ctx, &observed)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("record automatic album cover wake generation: %w", err)
		}
		break
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("encode automatic album dispatcher wake: %w", err)
	}
	receipt, err := json.Marshal(map[string]uuid.UUID{"first_cover_wake_generation": generation})
	if err != nil {
		return fmt.Errorf("encode automatic album cover wake generation: %w", err)
	}

	// Attach the fact generation only to a job River has not started. If a
	// concurrent claim wins, the UPDATE rechecks the state and we insert a
	// successor instead. An already-running planner may have read old facts.
	const ready = `state='available' AND attempt=0 AND attempted_at IS NULL AND scheduled_at<=statement_timestamp()`
	var jobID int64
	err = tx.NewRaw(`UPDATE river_job SET metadata=metadata || ?::jsonb
		WHERE id=(SELECT id FROM river_job WHERE queue=? AND kind=? AND args=?::jsonb AND `+ready+`
			ORDER BY id DESC LIMIT 1)
			AND `+ready+` RETURNING id`, string(receipt), PublicationAutoAlbumQueue, args.Kind(), string(encoded)).Scan(ctx, &jobID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		jobID, err = insertAutomaticAlbumDispatcherWake(ctx, tx, args, client, receipt)
		if err != nil {
			return err
		}
	case err != nil:
		return fmt.Errorf("attach cover generation to unstarted automatic album dispatcher: %w", err)
	}
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_album scan SET job_id=?
		WHERE scan.apply_operation_id=? AND scan.completed_at IS NULL AND scan.job_id<>?
			AND EXISTS (SELECT 1 FROM publication_automatic_album album
				WHERE album.apply_operation_id=scan.apply_operation_id AND album.album_delivery=?)`,
		jobID, applyID, jobID, args.Delivery).Exec(ctx); err != nil {
		return fmt.Errorf("hand off automatic album cover wake: %w", err)
	}
	return nil
}

func (repository *LibraryRepository) WithAutomaticFirstCoverWakes(client RiverInserter) *LibraryRepository {
	repository.firstCoverWakes = client
	return repository
}

type automaticFirstCoverDemandKey struct {
	releaseID uuid.UUID
	editionID string
	digest    []byte
}

func (key automaticFirstCoverDemandKey) demandFilter() (string, any) {
	filter := ` FROM publication_automatic_album album
		JOIN publication_automatic_album_cover_demand demand USING (apply_operation_id,album_delivery)
		WHERE NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
			WHERE p.apply_operation_id=album.apply_operation_id AND p.album_delivery=album.album_delivery AND NOT p.done)`
	switch {
	case key.releaseID != uuid.Nil:
		return filter + ` AND album.release_id=?`, key.releaseID
	case key.editionID != "":
		return filter + ` AND (` + releaseMusicBrainzEditionQuery + `album.release_id)=?`, key.editionID
	default:
		return filter + ` AND EXISTS (SELECT 1 FROM release_publication_cover cover
			WHERE cover.release_id=album.release_id AND cover.selected_sha256=?)`, key.digest
	}
}

// Wake producers never reserve album rows. Publish the exact outstanding
// demand generations in apply order when a fact covers multiple albums.
func (repository *LibraryRepository) wakeAutomaticFirstCoverDemandTx(ctx context.Context, tx bun.Tx, key automaticFirstCoverDemandKey) error {
	if key.releaseID != uuid.Nil {
		// A manual choice supersedes the acquisition, even while the old
		// media job still awaits its ACK. Keep the demand for the planner.
		var owners []struct {
			Op      uuid.UUID `bun:"mb_operation_id"`
			Attempt int       `bun:"mb_attempt"`
		}
		if err := tx.NewRaw(`WITH detached AS (
			UPDATE publication_automatic_album_cover_demand d SET
				job_id=NULL,mb_operation_id=NULL,mb_attempt=NULL,mb_checkpoint=NULL
			FROM publication_automatic_album album
			JOIN release_publication_cover c ON c.release_id=album.release_id AND c.mode='manual'
			WHERE album.release_id=? AND d.apply_operation_id=album.apply_operation_id
				AND d.album_delivery=album.album_delivery AND d.job_id IS NOT NULL AND d.mb_operation_id IS NOT NULL
			RETURNING old.mb_operation_id,old.mb_attempt
		) SELECT DISTINCT mb_operation_id,mb_attempt FROM detached ORDER BY mb_operation_id,mb_attempt`, key.releaseID).
			Scan(ctx, &owners); err != nil {
			return err
		}
		for _, owner := range owners {
			if err := CleanupMediaLookupTx(ctx, tx, owner.Op, owner.Attempt); err != nil {
				return err
			}
		}
	}
	if repository.firstCoverWakes == nil {
		return nil
	}
	filter, value := key.demandFilter()
	var applies []uuid.UUID
	if err := tx.NewRaw(`SELECT album.apply_operation_id`+filter+` ORDER BY album.apply_operation_id`, value).Scan(ctx, &applies); err != nil {
		return fmt.Errorf("wake automatic first cover demand: %w", err)
	}
	for _, applyID := range applies {
		if err := enqueueAutomaticAlbumDispatcherCoverFactWake(ctx, tx, applyID, key, repository.firstCoverWakes); err != nil {
			return err
		}
	}
	return nil
}

func (repository *LibraryRepository) writeAutomaticFirstFront(ctx context.Context, edition string, write func(bun.Tx) error) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := write(tx); err != nil {
			return err
		}
		return repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{editionID: edition})
	})
}
