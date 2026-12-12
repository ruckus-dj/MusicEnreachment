package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type automaticFirstLyricsLookup struct {
	PositionID  uuid.UUID `bun:"position_id"`
	Key         string    `bun:"lookup_key"`
	JobID       int64     `bun:"job_id"`
	JobDelivery uuid.UUID `bun:"job_delivery"`
	Exhausted   bool      `bun:"exhausted"`
}

// ErrAutomaticAlbumFirstLyricsUnavailable reports committed fan-in failure.
// Re-publication can be handled manually; no provider absence was recorded.
var ErrAutomaticAlbumFirstLyricsUnavailable = errors.New("automatic album lyrics unavailable; review lyrics manually or retry publication")

// CurrentFirstLyricsLookupKey derives a provider key (or local resolution)
// from a locked, current snapshot. The callback never queries a provider.
type CurrentFirstLyricsLookupKey func(context.Context, *LibraryFirstPublicationContext, map[string]string) (string, error)

// EnqueueAutomaticAlbumFirstLyrics schedules exact lookup work without a
// publication attempt or a prerequisite receipt in the album request.
func (repository *SetupManagerRepository) EnqueueAutomaticAlbumFirstLyrics(ctx context.Context, request PublicationAutoAlbumRequest, lookups []AutomaticAlbumFirstLyricsArgs, currentKey CurrentFirstLyricsLookupKey, client RiverInserter) (bool, error) {
	if client == nil || len(lookups) == 0 {
		return false, errors.New("enqueue automatic album first lyrics: missing dependencies")
	}
	requested := false
	settled := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if currentKey != nil {
			// Any terminal decision must use the exact current requirements,
			// not the request list captured before this transaction.
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
				return err
			}
			if err := lockFirstPublicationPlanningInputs(ctx, tx); err != nil {
				return err
			}
		}
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		if row.OutputEpoch != request.OutputEpoch || row.ReleaseID != request.ReleaseID || len(scope) != len(request.Scope) {
			return ErrPublicationAdmissionConflict
		}
		for i, position := range scope {
			if !reflect.DeepEqual(position.PublicationAutoAlbumPosition, request.Scope[i]) {
				return ErrPublicationAdmissionConflict
			}
		}
		if currentKey != nil {
			positions := make([]uuid.UUID, 0, len(scope))
			for _, position := range scope {
				positions = append(positions, position.PositionID)
			}
			if err := lockFirstPublicationAdmissionReadGuards(ctx, tx, row.ReleaseID, false, positions...); err != nil {
				return err
			}
		}
		for _, position := range scope {
			if position.Prerequisites != nil && !position.consumedCurrent() {
				// Don't reinterpret an initialized legacy handoff. A dispatch
				// replay after position delivery is already handled.
				requested = position.Prerequisites.CurrentData
				return nil
			}
		}
		var exhausted, pending bool
		for _, lookup := range lookups {
			if lookup.ApplyOperationID != request.ApplyOperationID || lookup.Delivery != request.Delivery ||
				len(request.PositionWorkIDs(lookup.PositionID)) == 0 || !validSHA256(lookup.LookupKey) {
				return ErrPublicationAdmissionConflict
			}
			result, err := readPublicationFirstLyricsResult(ctx, tx, lookup.PositionID)
			if err != nil {
				return err
			}
			if result != nil {
				continue
			}
			position := automaticAlbumLyricsDemandAt(scope, lookup.PositionID)
			if position == nil || position.consumedCurrent() {
				return ErrPublicationAdmissionConflict
			}
			if previous := position.FirstLyricsLookup; previous != nil && previous.Key == lookup.LookupKey {
				if !previous.Exhausted {
					active, err := automaticFirstLyricsDeliveryActive(ctx, tx, row.ApplyOperationID, position.PositionID, previous)
					if err != nil {
						return err
					}
					if !active {
						exists, err := automaticFirstLyricsDeliveryExists(ctx, tx, row.ApplyOperationID, position.PositionID, previous)
						if err != nil {
							return err
						}
						previous.Exhausted = exists
						if !exists {
							position.FirstLyricsLookup = nil
						}
						if err := saveAutomaticFirstLyricsLookup(ctx, tx, row, position.PositionID, position.FirstLyricsLookup); err != nil {
							return err
						}
					}
				}
				if position.FirstLyricsLookup != nil {
					exhausted = exhausted || previous.Exhausted
					pending = pending || !previous.Exhausted
					continue
				}
			}
			// The locked exact demand above owns deduplication. River's
			// running-job uniqueness would swallow a replacement wake if a job
			// released its unneeded query but had not yet returned.
			job, err := client.InsertTx(ctx, tx.Tx, lookup, &river.InsertOpts{Queue: publication.AssetsQueue})
			if err != nil {
				return fmt.Errorf("enqueue automatic album first lyrics: %w", err)
			}
			if job == nil || job.Job == nil || job.Job.ID <= 0 {
				return errors.New("enqueue automatic album first lyrics: missing job identity")
			}
			registered := automaticFirstLyricsLookup{Key: lookup.LookupKey, JobID: job.Job.ID, JobDelivery: row.Delivery}
			if err := registerAutomaticFirstLyricsLookup(ctx, tx, row, lookup.PositionID, registered); err != nil {
				return err
			}
			position.FirstLyricsLookup = &registered
			pending = true
		}
		requested = true
		switch {
		case !pending && exhausted:
			var blocked []uuid.UUID
			if currentKey != nil {
				var err error
				blocked, err = confirmExhaustedAutomaticAlbumFirstLyrics(ctx, tx, row, scope, currentKey)
				if err != nil {
					return err
				}
			} else {
				for _, lookup := range lookups {
					position := automaticAlbumLyricsDemandAt(scope, lookup.PositionID)
					if position != nil && position.FirstLyricsLookup != nil && position.FirstLyricsLookup.Key == lookup.LookupKey && position.FirstLyricsLookup.Exhausted {
						blocked = append(blocked, lookup.PositionID)
					}
				}
			}
			if len(blocked) == 0 {
				return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, lookups[0], client)
			}
			if err := settleExhaustedAutomaticAlbumFirstLyrics(ctx, tx, row, scope, blocked); err != nil {
				return err
			}
			for _, position := range scope {
				if !position.consumedCurrent() {
					return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, AutomaticAlbumFirstLyricsArgs{
						ApplyOperationID: row.ApplyOperationID, PositionID: position.PositionID,
					}, client)
				}
			}
			settled = true
		case !pending:
			// Facts arrived after the dispatcher read its inputs. This pass
			// cannot admit them, but the next dispatch reads the results.
			if err := wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, lookups[0], client); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && settled {
		return true, ErrAutomaticAlbumFirstLyricsUnavailable
	}
	return requested, err
}

func confirmExhaustedAutomaticAlbumFirstLyrics(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition, currentKey CurrentFirstLyricsLookupKey) ([]uuid.UUID, error) {
	var settings []AppSetting
	if err := tx.NewSelect().Model(&settings).Scan(ctx); err != nil {
		return nil, fmt.Errorf("confirm exhausted first lyrics settings: %w", err)
	}
	values := make(map[string]string, len(settings))
	for _, setting := range settings {
		values[setting.Name] = setting.Value
	}
	var exhausted []uuid.UUID
	for _, position := range scope {
		if position.consumedCurrent() {
			continue
		}
		var id uuid.UUID
		err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? AND release_id=? FOR UPDATE`, position.PositionID, row.ReleaseID).Scan(ctx, &id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("confirm exhausted first lyrics position: %w", err)
		}
		var snapshot *LibraryFirstPublicationContext
		if err := readGuardedFirstPublicationContext(ctx, tx, row.ReleaseID, position.PositionID, &snapshot); err != nil {
			return nil, err
		}
		if snapshot.Library.ActiveEpoch != row.OutputEpoch || snapshot.Library.Current != nil || snapshot.Library.ActiveAttempt != nil {
			continue
		}
		key, err := currentKey(ctx, snapshot, values)
		if err != nil {
			return nil, err
		}
		if key == "" {
			continue
		}
		result, err := readPublicationFirstLyricsResult(ctx, tx, position.PositionID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			continue
		}
		lookup := position.FirstLyricsLookup
		if lookup == nil || lookup.Key != key || !lookup.Exhausted {
			continue
		}
		exhausted = append(exhausted, position.PositionID)
	}
	return exhausted, nil
}

func automaticAlbumLyricsDemandAt(scope []automaticAlbumScopePosition, positionID uuid.UUID) *automaticAlbumScopePosition {
	for i := range scope {
		if scope[i].PositionID == positionID {
			return &scope[i]
		}
	}
	return nil
}

func settleExhaustedAutomaticAlbumFirstLyrics(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition, blocked []uuid.UUID) error {
	for _, positionID := range blocked {
		position := automaticAlbumLyricsDemandAt(scope, positionID)
		if position.consumedCurrent() {
			continue
		}
		if err := insertAutomaticAlbumPosition(ctx, tx, row, positionID, 0, true, true); err != nil {
			return err
		}
		position.Prerequisites = &automaticAlbumPrerequisites{CurrentData: true, Done: true, Failed: true}
		if err := recordAutomaticPositionOutcome(ctx, tx, row, positionID, automaticPositionBlocked, string(ScanPipelineAutomaticAlbumLyricsUnavailable), nil); err != nil {
			return err
		}
	}
	return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
}

// ExhaustAutomaticAlbumFirstLyrics records a terminal delivery, not a lyrics
// result. The dispatcher alone decides completion across all current keys.
func (repository *SetupManagerRepository) ExhaustAutomaticAlbumFirstLyrics(ctx context.Context, args AutomaticAlbumFirstLyricsArgs, execution AutomaticAlbumJobExecution, client RiverInserter) error {
	return repository.finishAutomaticAlbumFirstLyrics(ctx, args, execution, client, true)
}

// ReleaseAutomaticAlbumFirstLyrics retires a lookup which did not need to
// consult the provider. If that key becomes current again, it can be queued
// anew; releasing an unneeded lookup never clears another writer's budget.
func (repository *SetupManagerRepository) ReleaseAutomaticAlbumFirstLyrics(ctx context.Context, args AutomaticAlbumFirstLyricsArgs, execution AutomaticAlbumJobExecution, client RiverInserter) error {
	return repository.finishAutomaticAlbumFirstLyrics(ctx, args, execution, client, false)
}

func (repository *SetupManagerRepository) finishAutomaticAlbumFirstLyrics(ctx context.Context, args AutomaticAlbumFirstLyricsArgs, execution AutomaticAlbumJobExecution, client RiverInserter, exhausted bool) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := automaticAlbumFirstLyricsDelivery(ctx, tx, args.ApplyOperationID, true)
		if err != nil || delivery == uuid.Nil {
			return err
		}
		row := &automaticAlbumPrerequisiteRow{ApplyOperationID: args.ApplyOperationID, Delivery: delivery}
		lookup, err := lockAutomaticFirstLyricsLookup(ctx, tx, row, args.PositionID)
		if err != nil || lookup == nil {
			return err
		}
		if lookup.JobID != execution.ID || lookup.Key != args.LookupKey || lookup.JobDelivery != args.Delivery {
			return nil
		}
		var id int64
		err = tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND kind=? AND queue=? AND state='running'
			AND attempt=? AND attempted_at IS NOT DISTINCT FROM ? AND args->>'apply_operation_id'=?
			AND args->>'delivery'=? AND args->>'position_id'=? AND args->>'lookup_key'=? FOR UPDATE`,
			execution.ID, args.Kind(), publication.AssetsQueue, execution.Attempt, execution.AttemptedAt,
			args.ApplyOperationID.String(), args.Delivery.String(), args.PositionID.String(), args.LookupKey).Scan(ctx, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("exhaust automatic first lyrics: lock delivery: %w", err)
		}
		result, err := readPublicationFirstLyricsResult(ctx, tx, args.PositionID)
		if err != nil {
			return err
		}
		if result == nil && exhausted {
			lookup.Exhausted = true
		} else {
			lookup = nil
		}
		if err := saveAutomaticFirstLyricsLookup(ctx, tx, row, args.PositionID, lookup); err != nil {
			return err
		}
		return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, args, client)
	})
}

// ReadAutomaticAlbumFirstLyricsRequest follows the current delivery for the
// logical album; an intervening redispatch does not renew lyrics budgets.
func (repository *SetupManagerRepository) ReadAutomaticAlbumFirstLyricsRequest(ctx context.Context, applyID uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	delivery, err := automaticAlbumFirstLyricsDelivery(ctx, repository.db, applyID, false)
	if err != nil || delivery == uuid.Nil {
		return nil, err
	}
	return repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery)
}

func automaticAlbumFirstLyricsDelivery(ctx context.Context, db bun.IDB, applyID uuid.UUID, pin bool) (uuid.UUID, error) {
	var delivery uuid.UUID
	query := `SELECT album_delivery FROM publication_automatic_album WHERE apply_operation_id=?`
	if pin {
		query += ` FOR SHARE`
	}
	err := db.NewRaw(query, applyID).Scan(ctx, &delivery)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	return delivery, err
}

// HasAutomaticAlbumCurrentAssetDemand distinguishes already-routed current
// demand from requests not yet routed to child jobs. It reads no job
// status and says nothing about lyrics readiness.
func (repository *SetupManagerRepository) HasAutomaticAlbumCurrentAssetDemand(ctx context.Context, applyID, delivery uuid.UUID) (bool, error) {
	var pending bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album album WHERE apply_operation_id=? AND album_delivery=?
		AND (EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand d
				WHERE d.apply_operation_id=album.apply_operation_id AND d.album_delivery=album.album_delivery AND d.demanded)
			OR EXISTS (SELECT 1 FROM publication_automatic_album_cover_demand d
				WHERE d.apply_operation_id=album.apply_operation_id AND d.album_delivery=album.album_delivery)
			OR EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=album.apply_operation_id AND p.done))
	)`, applyID, delivery).Scan(ctx, &pending)
	return pending, err
}

// wakeAutomaticAlbumFirstLyricsDispatcher finds durable demand by logical
// album and position. It does not claim the album or take over its planner
// attribution. Inserting a successor is safe even while a dispatcher runs:
// that dispatcher may have read before this result transaction committed.
func wakeAutomaticAlbumFirstLyricsDispatcher(ctx context.Context, tx bun.Tx, args AutomaticAlbumFirstLyricsArgs, client RiverInserter) error {
	if client == nil || args.ApplyOperationID == uuid.Nil || args.PositionID == uuid.Nil {
		return errors.New("wake automatic album after first lyrics: missing dependencies")
	}
	return wakeFirstLyricsConsumers(ctx, tx, args.ApplyOperationID, args.PositionID, uuid.Nil, client)
}

func wakeFirstLyricsConsumers(ctx context.Context, tx bun.Tx, applyID, positionID, epoch uuid.UUID, client RiverInserter) error {
	var demands []struct {
		ApplyID  uuid.UUID `bun:"apply_operation_id"`
		Delivery uuid.UUID `bun:"album_delivery"`
	}
	err := tx.NewRaw(`SELECT apply_operation_id, album_delivery FROM publication_automatic_album album
		WHERE (?::uuid=?::uuid OR apply_operation_id=?)
			AND (?::uuid=?::uuid OR output_epoch=?)
			AND scope @> jsonb_build_array(jsonb_build_object('position_id',?::text))
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
				WHERE p.apply_operation_id=album.apply_operation_id AND p.album_delivery=album.album_delivery)
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=album.apply_operation_id
					AND ((p.done AND p.position_id=?) OR (NOT p.done AND p.album_delivery=album.album_delivery)))
			AND (?::uuid=?::uuid OR NOT EXISTS (
				SELECT 1 FROM river_job job WHERE job.kind=? AND job.queue=?
					AND job.args->>'apply_operation_id'=album.apply_operation_id::text
					AND job.args->>'delivery'=album.album_delivery::text
					AND job.args->>'first_lyrics_position'=?
					AND job.state NOT IN ('cancelled','discarded')
			))
		ORDER BY apply_operation_id`,
		applyID, uuid.Nil, applyID, epoch, uuid.Nil, epoch,
		positionID.String(), positionID, epoch, uuid.Nil,
		(PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue, positionID.String()).Scan(ctx, &demands)
	if err != nil {
		return fmt.Errorf("wake automatic album after first lyrics: read demand: %w", err)
	}
	for _, demand := range demands {
		args := PublicationAutoAlbumArgs{
			ApplyOperationID: demand.ApplyID, Delivery: demand.Delivery,
		}
		options := &river.InsertOpts{Queue: PublicationAutoAlbumQueue}
		if epoch != uuid.Nil {
			args.FirstLyricsPosition = &positionID
			options.UniqueOpts.ByArgs = true
		}
		job, err := client.InsertTx(ctx, tx.Tx, args, options)
		if err != nil {
			return fmt.Errorf("wake automatic album after first lyrics: %w", err)
		}
		if job == nil || job.Job == nil || job.Job.ID <= 0 {
			return errors.New("wake automatic album after first lyrics: missing job identity")
		}
	}
	return nil
}
