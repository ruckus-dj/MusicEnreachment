package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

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
	EditionID  uuid.UUID `json:"edition_id"`
	PositionID uuid.UUID `json:"position_id"`
	JobID      int64     `json:"job_id"`
	Exhausted  bool      `json:"exhausted,omitempty"`
	Fallback   bool      `json:"fallback,omitempty"`
}

var ErrAutomaticAlbumFirstCoverUnavailable = errors.New("automatic album cover unavailable; review the release cover or retry publication")
var ErrPublicationAlbumArtworkChanged = errors.New("automatic album artwork changed")

// EnqueueAutomaticAlbumFirstCover persists demand, not a result or provider
// owner. A different producer can satisfy it by committing current facts.
func (repository *SetupManagerRepository) EnqueueAutomaticAlbumFirstCover(ctx context.Context, request PublicationAutoAlbumRequest, positionID, editionID uuid.UUID, client RiverInserter) (bool, error) {
	if client == nil || positionID == uuid.Nil {
		return false, errors.New("enqueue automatic first cover: missing position or client")
	}
	requested, failed := false, false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockFirstPublicationAdmissionReadGuards(ctx, tx, false, "dispatch automatic first cover"); err != nil {
			return err
		}
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		if len(scope) == 0 || len(scope) != len(request.Scope) || row.ReleaseID != request.ReleaseID || row.OutputEpoch != request.OutputEpoch {
			return ErrPublicationAdmissionConflict
		}
		for i, position := range scope {
			if !reflect.DeepEqual(position.PublicationAutoAlbumPosition, request.Scope[i]) {
				return ErrPublicationAdmissionConflict
			}
			if position.Prerequisites != nil && !position.consumedCurrent() {
				requested = position.Prerequisites.CurrentData
				return nil
			}
		}
		target := automaticAlbumLyricsDemandAt(scope, positionID)
		if target == nil || target.consumedCurrent() {
			return ErrPublicationAdmissionConflict
		}
		demand := scope[0].FirstCoverDemand
		fallback := false
		if demand != nil && demand.EditionID == editionID && demand.JobID > 0 && !demand.Exhausted {
			state, err := automaticFirstCoverDeliveryState(ctx, tx, row, demand)
			if err != nil {
				return err
			}
			if automaticFirstCoverDeliveryActive(state) {
				requested = true
				return nil
			}
			fallback, demand.Exhausted = nextAutomaticFirstCoverDelivery(state, demand)
			if !demand.Exhausted {
				demand.JobID = 0
			}
		}
		if demand != nil && demand.Exhausted {
			// A derivative repair can be committed without changing the
			// selection. That selection is fenced by admission; protect
			// only the exact derivative, even if its cache row is absent.
			var digest []byte
			err := tx.NewRaw(`SELECT selected_sha256 FROM release_publication_cover
				WHERE release_id=? AND selected_sha256 IS NOT NULL`, row.ReleaseID).Scan(ctx, &digest)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("read current first cover digest: %w", err)
			}
			if len(digest) != 0 {
				if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended(?, 0))`,
					publicationCoverDerivativeWriteKey(digest, PublicationCoverTransformVersion)); err != nil {
					return fmt.Errorf("guard current first cover derivative: %w", err)
				}
			}
		}
		var current *LibraryFirstPublicationContext
		if err := readLibraryFirstPublicationContextTx(ctx, tx, row.ReleaseID, positionID, &current); err != nil {
			return err
		}
		if current.ArtworkEditionMBID != editionID {
			return ErrPublicationAlbumEditionChanged
		}
		ready, err := automaticAlbumCurrentCover(ctx, tx, current)
		if err != nil {
			return err
		}
		if ready {
			// A different producer repaired this decision before dispatch or
			// terminal settlement. The current fact outranks old attempt state.
			return ErrPublicationAlbumArtworkChanged
		}
		if demand != nil && demand.Exhausted && demand.EditionID == editionID {
			if err := recordUnconsumedAutomaticPositionOutcomes(ctx, tx, row, scope, automaticPositionBlocked, string(ScanPipelineAutomaticAlbumCoverUnavailable)); err != nil {
				return err
			}
			if err := settleCurrentFirstCoverFailure(ctx, tx, row); err != nil {
				return err
			}
			failed = true
			requested = true
			return nil
		}
		if err := insertAutomaticFirstCoverDelivery(ctx, tx, row, scope, positionID, editionID, fallback, client); err != nil {
			return err
		}
		requested = true
		return nil
	})
	if err == nil && failed {
		return true, ErrAutomaticAlbumFirstCoverUnavailable
	}
	return requested, err
}

func insertAutomaticFirstCoverDelivery(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition, positionID, editionID uuid.UUID, fallback bool, client RiverInserter) error {
	job, err := client.InsertTx(ctx, tx.Tx, AutomaticAlbumFirstCoverArgs{
		ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery, ReleaseID: row.ReleaseID,
		EditionID: editionID, PositionID: positionID, Fallback: fallback,
	}, &river.InsertOpts{Queue: LibraryReleaseCoversQueue, MaxAttempts: 5, Priority: 1})
	if err != nil {
		return fmt.Errorf("enqueue automatic first cover: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID <= 0 {
		return errors.New("enqueue automatic first cover: missing job identity")
	}
	scope[0].FirstCoverDemand = &automaticFirstCoverDemand{EditionID: editionID, PositionID: positionID, JobID: job.Job.ID, Fallback: fallback}
	if err := saveAutomaticAlbumPrerequisites(ctx, tx, row, scope); err != nil {
		return err
	}
	return handOffAutomaticAlbumJob(ctx, tx, row.ApplyOperationID, job.Job.ID)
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
	var state string
	err := tx.NewRaw(`SELECT state FROM river_job WHERE id=? AND kind=? AND queue=?
		AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'release_id'=? AND args->>'edition_id'=?
		AND args->>'position_id'=? AND COALESCE(args->'fallback','false'::jsonb)=to_jsonb(?::boolean)`,
		demand.JobID, (AutomaticAlbumFirstCoverArgs{}).Kind(), LibraryReleaseCoversQueue,
		row.ApplyOperationID.String(), row.Delivery.String(), row.ReleaseID.String(), demand.EditionID.String(), demand.PositionID.String(), demand.Fallback).Scan(ctx, &state)
	if errors.Is(err, sql.ErrNoRows) {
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
		CROSS JOIN LATERAL (SELECT album.scope->0->'first_cover_demand' AS payload) demand
		LEFT JOIN river_job job ON job.id=(demand.payload->>'job_id')::bigint
		WHERE (demand.payload->>'job_id')::bigint > 0
		AND NOT COALESCE((demand.payload->>'exhausted')::boolean,false)
		AND (job.id IS NULL OR job.state IN ('completed','discarded','cancelled')
			OR job.kind<>? OR job.queue<>?
			OR job.args->>'apply_operation_id' IS DISTINCT FROM album.apply_operation_id::text
			OR job.args->>'delivery' IS DISTINCT FROM album.album_delivery::text
			OR job.args->>'release_id' IS DISTINCT FROM album.release_id::text
			OR job.args->>'edition_id' IS DISTINCT FROM demand.payload->>'edition_id'
			OR job.args->>'position_id' IS DISTINCT FROM demand.payload->>'position_id'
			OR COALESCE(job.args->'fallback','false'::jsonb) IS DISTINCT FROM COALESCE(demand.payload->'fallback','false'::jsonb))
		AND (?=0 OR (demand.payload->>'job_id')::bigint=?)
		ORDER BY album.apply_operation_id`
	var owners []owner
	if err := repository.db.NewRaw(query, (AutomaticAlbumFirstCoverArgs{}).Kind(), LibraryReleaseCoversQueue, jobID, jobID).Scan(ctx, &owners); err != nil {
		return fmt.Errorf("find unresolved automatic first cover deliveries: %w", err)
	}
	var result error
	for _, owner := range owners {
		err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, owner.ApplyID, owner.Delivery)
			if err != nil || row == nil || len(scope) == 0 {
				return err
			}
			demand := scope[0].FirstCoverDemand
			if demand == nil || demand.JobID <= 0 || demand.Exhausted || jobID != 0 && demand.JobID != jobID {
				return nil
			}
			state, err := automaticFirstCoverDeliveryState(ctx, tx, row, demand)
			if err != nil || automaticFirstCoverDeliveryActive(state) {
				return err
			}
			fallback, exhausted := nextAutomaticFirstCoverDelivery(state, demand)
			if !exhausted {
				return insertAutomaticFirstCoverDelivery(ctx, tx, row, scope, demand.PositionID, demand.EditionID, fallback, client)
			}
			demand.Exhausted = exhausted
			if err := saveAutomaticAlbumPrerequisites(ctx, tx, row, scope); err != nil {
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
	_, err := tx.NewRaw(`WITH demand AS (
		DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?
		RETURNING apply_operation_id,release_id
	), settled AS (
		UPDATE scan_pipeline_album album SET completed_at=clock_timestamp(),failed=true,
			artwork_failure_reason=?,artwork_failure_release_id=demand.release_id
		FROM demand WHERE album.apply_operation_id=demand.apply_operation_id AND album.completed_at IS NULL
		RETURNING 1
	)
	SELECT pg_notify(?, '') WHERE EXISTS (SELECT 1 FROM settled)`,
		row.ApplyOperationID, row.Delivery, ScanPipelineAutomaticAlbumCoverUnavailable, PipelineChangeChannel).Exec(ctx)
	if err != nil {
		return fmt.Errorf("settle automatic first cover and scan attribution: %w", err)
	}
	return nil
}

// FinishAutomaticAlbumFirstCover changes only exact delivery bookkeeping. The
// dispatcher re-reads current cover facts even on a terminal notification.
func (repository *SetupManagerRepository) FinishAutomaticAlbumFirstCover(ctx context.Context, args AutomaticAlbumFirstCoverArgs, execution AutomaticAlbumJobExecution, exhausted bool, client RiverInserter) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil || len(scope) == 0 || row.ReleaseID != args.ReleaseID {
			return err
		}
		demand := scope[0].FirstCoverDemand
		if demand == nil || demand.EditionID != args.EditionID || demand.PositionID != args.PositionID || demand.Fallback != args.Fallback ||
			demand.JobID != execution.ID || demand.Exhausted {
			return nil
		}
		var id int64
		err = tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND kind=? AND queue=? AND attempt=?
			AND attempted_at IS NOT DISTINCT FROM ? AND state='running' FOR UPDATE`,
			execution.ID, args.Kind(), LibraryReleaseCoversQueue, execution.Attempt, execution.AttemptedAt).Scan(ctx, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("finish automatic first cover delivery: %w", err)
		}
		if exhausted {
			demand.Exhausted = true
		} else {
			// A resolved producer no longer owns work. If the front or
			// selection changes before dispatch, admit a fresh acquisition
			// without using that producer's job outcome as readiness.
			demand.JobID = 0
		}
		if err := saveAutomaticAlbumPrerequisites(ctx, tx, row, scope); err != nil {
			return err
		}
		return enqueueAutomaticAlbumDispatcherWake(ctx, tx, PublicationAutoAlbumArgs{
			ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery,
		}, client)
	})
}

func enqueueAutomaticAlbumDispatcherWake(ctx context.Context, tx bun.Tx, args PublicationAutoAlbumArgs, client RiverInserter) error {
	if client == nil {
		return errors.New("enqueue automatic album dispatcher wake: missing client")
	}
	job, err := client.InsertTx(ctx, tx.Tx, args, &river.InsertOpts{Queue: PublicationAutoAlbumQueue})
	if err != nil {
		return fmt.Errorf("enqueue automatic album dispatcher wake: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID <= 0 {
		return errors.New("enqueue automatic album dispatcher wake: missing job identity")
	}
	return handOffAutomaticAlbumJob(ctx, tx, args.ApplyOperationID, job.Job.ID)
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

// Wake producers don't lock album rows: the first publication admission
// transaction may already own the album while reading a guarded cover fact.
func (repository *LibraryRepository) wakeAutomaticFirstCoverDemandTx(ctx context.Context, tx bun.Tx, key automaticFirstCoverDemandKey) error {
	if repository.firstCoverWakes == nil {
		return nil
	}
	query := `SELECT album.apply_operation_id,album.album_delivery AS delivery
		FROM publication_automatic_album album
		WHERE jsonb_path_exists(album.scope,'$[*].first_cover_demand')
		AND NOT jsonb_path_exists(album.scope,?::jsonpath)`
	var value any
	switch {
	case key.releaseID != uuid.Nil:
		query += ` AND album.release_id=?`
		value = key.releaseID
	case key.editionID != "":
		query += ` AND (` + releaseMusicBrainzEditionQuery + `album.release_id)=?`
		value = key.editionID
	default:
		query += ` AND EXISTS (SELECT 1 FROM release_publication_cover cover
			WHERE cover.release_id=album.release_id AND cover.selected_sha256=?)`
		value = key.digest
	}
	var demands []PublicationAutoAlbumArgs
	if err := tx.NewRaw(query+` ORDER BY album.apply_operation_id`, automaticAlbumBlockingPrerequisitesPath, value).Scan(ctx, &demands); err != nil {
		return fmt.Errorf("wake automatic first cover demand: %w", err)
	}
	for _, args := range demands {
		if err := enqueueAutomaticAlbumDispatcherWake(ctx, tx, args, repository.firstCoverWakes); err != nil {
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
