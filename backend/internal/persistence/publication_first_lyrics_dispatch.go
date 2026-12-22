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
// from a consistent snapshot. The callback never queries a provider.
type CurrentFirstLyricsLookupKey func(context.Context, *LibraryFirstPublicationContext, map[string]string) (string, error)

// EnqueueAutomaticAlbumFirstLyrics schedules exact lookup work without a
// publication attempt or a prerequisite receipt in the album request.
func (repository *SetupManagerRepository) EnqueueAutomaticAlbumFirstLyrics(ctx context.Context, request PublicationAutoAlbumRequest, lookups []AutomaticAlbumFirstLyricsArgs, currentKey CurrentFirstLyricsLookupKey, client RiverInserter) (bool, error) {
	if client == nil || len(lookups) == 0 {
		return false, errors.New("enqueue automatic album first lyrics: missing dependencies")
	}
	requested := false
	settled := false
	var grant *automaticAlbumPrerequisiteRow
	var transitions []func(context.Context, bun.Tx) error
	err := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		if row.OutputEpoch != request.OutputEpoch || row.ReleaseID != request.ReleaseID || len(scope) != len(request.Scope) {
			return automaticAlbumDispatchConflict("lyrics_demand_grant_changed", ErrPublicationAdmissionConflict)
		}
		for i, position := range scope {
			if !reflect.DeepEqual(position.PublicationAutoAlbumPosition, request.Scope[i]) {
				return automaticAlbumDispatchConflict("lyrics_demand_scope_changed", ErrPublicationAdmissionConflict)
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
		seen := make(map[uuid.UUID]string, len(lookups))
		for _, lookup := range lookups {
			if lookup.ApplyOperationID != request.ApplyOperationID || lookup.Delivery != request.Delivery ||
				len(request.PositionWorkIDs(lookup.PositionID)) == 0 || !validSHA256(lookup.LookupKey) {
				return automaticAlbumDispatchConflict("lyrics_demand_invalid_lookup", ErrPublicationAdmissionConflict)
			}
			if key, exists := seen[lookup.PositionID]; exists {
				if key != lookup.LookupKey {
					return automaticAlbumDispatchConflict("lyrics_demand_conflicting_lookup_keys", ErrPublicationAdmissionConflict)
				}
				continue
			}
			seen[lookup.PositionID] = lookup.LookupKey
			result, err := readPublicationFirstLyricsResult(ctx, tx, lookup.PositionID)
			if err != nil {
				return err
			}
			if result != nil {
				continue
			}
			position := automaticAlbumLyricsDemandAt(scope, lookup.PositionID)
			if position == nil || position.consumedCurrent() {
				return automaticAlbumDispatchConflict("lyrics_demand_position_unavailable", ErrPublicationAdmissionConflict)
			}
			if previous := position.FirstLyricsLookup; previous != nil && previous.Key == lookup.LookupKey {
				reuse := true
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
						if exists {
							old := *previous
							transitions = append(transitions, func(ctx context.Context, tx bun.Tx) error {
								return changeAutomaticFirstLyricsLookup(ctx, tx, row, position.PositionID, old, true)
							})
							previous.Exhausted = true
						} else {
							// Replace a pruned job directly, comparing its exact identity.
							reuse = false
						}
					}
				}
				if reuse {
					exhausted = exhausted || previous.Exhausted
					pending = pending || !previous.Exhausted
					continue
				}
			}
			transitions = append(transitions, func(ctx context.Context, tx bun.Tx) error {
				// The conditional demand write owns deduplication. Losing it
				// also rolls back this River insert.
				job, err := client.InsertTx(ctx, tx.Tx, lookup, &river.InsertOpts{Queue: publication.AssetsQueue})
				if err != nil {
					return fmt.Errorf("enqueue automatic album first lyrics: %w", err)
				}
				if job == nil || job.Job == nil || job.Job.ID <= 0 {
					return errors.New("enqueue automatic album first lyrics: missing job identity")
				}
				registered := automaticFirstLyricsLookup{Key: lookup.LookupKey, JobID: job.Job.ID, JobDelivery: row.Delivery}
				return replaceAutomaticFirstLyricsLookup(ctx, tx, row, lookup.PositionID, position.FirstLyricsLookup, registered)
			})
			pending = true
		}
		requested = true
		grant = row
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
			transitions = append(transitions, func(ctx context.Context, tx bun.Tx) error {
				if currentKey != nil && len(blocked) != 0 {
					latest, err := confirmExhaustedAutomaticAlbumFirstLyrics(ctx, tx, row, scope, currentKey)
					if err != nil {
						return err
					}
					if !reflect.DeepEqual(latest, blocked) {
						return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, lookups[0], client)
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
				return nil
			})
		case !pending:
			// Facts arrived after the dispatcher read its inputs. This pass
			// cannot admit them, but the next dispatch reads the results.
			transitions = append(transitions, func(ctx context.Context, tx bun.Tx) error {
				return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, lookups[0], client)
			})
		}
		return nil
	})
	if err == nil && len(transitions) != 0 {
		err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
			if err := recheckAutomaticAlbumDemandAuthority(ctx, tx, grant, "lyrics_demand_transition_grant_changed"); err != nil {
				return err
			}
			for _, transition := range transitions {
				if err := transition(ctx, tx); err != nil {
					return err
				}
			}
			return nil
		})
		if automaticAlbumDemandWriteRace(err) {
			// All writes in the losing batch have rolled back. Accept only
			// if every lookup now has an owner or a durable result wake.
			handled, probeErr := repository.automaticAlbumLyricsDemandOwned(ctx, grant, lookups)
			if probeErr != nil || handled {
				return handled, probeErr
			}
		}
	}
	if err == nil && settled {
		return true, ErrAutomaticAlbumFirstLyricsUnavailable
	}
	return requested, err
}

func automaticAlbumDemandWriteRace(err error) bool {
	return errors.Is(err, ErrPublicationAdmissionConflict) || deliverydiagnostic.SQLStateOf(err) == "40001"
}

func (repository *SetupManagerRepository) automaticAlbumLyricsDemandOwned(ctx context.Context, grant *automaticAlbumPrerequisiteRow, lookups []AutomaticAlbumFirstLyricsArgs) (bool, error) {
	owned := false
	err := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		if err := recheckAutomaticAlbumDemandAuthority(ctx, tx, grant, "lyrics_demand_transition_grant_changed"); err != nil {
			return err
		}
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, grant.ApplyOperationID, grant.Delivery)
		if err != nil {
			return err
		}
		for _, lookup := range lookups {
			position := automaticAlbumLyricsDemandAt(scope, lookup.PositionID)
			if position == nil {
				return nil
			}
			if position.Prerequisites != nil && position.Prerequisites.CurrentData {
				continue
			}
			if current := position.FirstLyricsLookup; current != nil && current.Key == lookup.LookupKey && !current.Exhausted {
				active, err := automaticFirstLyricsDeliveryActive(ctx, tx, row.ApplyOperationID, position.PositionID, current)
				if err != nil {
					return err
				}
				if active {
					continue
				}
			}
			var woken bool
			// Only the producer's position-specific wake proves it has read
			// (or will read) the result. A generic running planner does not.
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM publication_first_lyrics_result result
				JOIN river_job j ON j.args->>'first_lyrics_position'=result.position_id::text
				WHERE result.position_id=? AND j.kind=? AND j.queue=?
					AND j.args->>'apply_operation_id'=? AND j.args->>'delivery'=?
					AND j.state NOT IN ('cancelled','discarded'))`,
				position.PositionID, (PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue,
				row.ApplyOperationID.String(), row.Delivery.String()).Scan(ctx, &woken); err != nil {
				return fmt.Errorf("read concurrent automatic album lyrics wake: %w", err)
			}
			if !woken {
				return nil
			}
		}
		owned = true
		return nil
	})
	return owned, err
}

func automaticAlbumPlanningSnapshotOptions() *sql.TxOptions {
	return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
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
		var snapshot *LibraryFirstPublicationContext
		err := readLibraryFirstPublicationContextTx(ctx, tx, row.ReleaseID, position.PositionID, &snapshot)
		if errors.Is(err, ErrPublicationPositionNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("confirm exhausted first lyrics position: %w", err)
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

// Dispatch reads use one MVCC snapshot and do not reserve catalog or grant
// rows. Only the exact transition takes write locks.
func readAutomaticAlbumDispatchSnapshot(ctx context.Context, tx bun.Tx, applyID, delivery uuid.UUID) (*automaticAlbumPrerequisiteRow, []automaticAlbumScopePosition, error) {
	var row automaticAlbumPrerequisiteRow
	err := tx.NewRaw(`SELECT apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout
		FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?`, applyID, delivery).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read automatic album dispatch grant: %w", err)
	}
	var scope []automaticAlbumScopePosition
	if err := json.Unmarshal(row.Scope, &scope); err != nil {
		return nil, nil, fmt.Errorf("decode automatic album dispatch scope: %w", err)
	}
	if err := readAutomaticAlbumPositions(ctx, tx, &row, scope); err != nil {
		return nil, nil, err
	}
	if err := readAutomaticAlbumAssetDemands(ctx, tx, &row, scope); err != nil {
		return nil, nil, err
	}
	return &row, scope, nil
}

// d identifies the exact demand or candidate position and album its parent.
const automaticAlbumDispatchPositionAvailableSQL = `
	album.scope @> jsonb_build_array(jsonb_build_object('position_id',d.position_id::text))
	AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
		WHERE p.apply_operation_id=d.apply_operation_id AND p.position_id=d.position_id
		AND (p.done OR p.album_delivery=d.album_delivery))
	AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
		WHERE p.apply_operation_id=d.apply_operation_id AND p.album_delivery=d.album_delivery AND p.position_id=d.position_id)`

func replaceAutomaticFirstLyricsLookup(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, previous *automaticFirstLyricsLookup, next automaticFirstLyricsLookup) error {
	if previous != nil {
		result, err := tx.NewRaw(`UPDATE publication_automatic_album_lyrics_demand d
			SET demanded=true,lookup_key=?,job_id=?,job_delivery=?,exhausted=false
			FROM publication_automatic_album album
			WHERE album.apply_operation_id=d.apply_operation_id AND album.album_delivery=d.album_delivery
				AND d.apply_operation_id=? AND d.album_delivery=? AND d.position_id=?
				AND album.release_id=? AND album.output_epoch=?
				AND d.lookup_key=? AND COALESCE(d.job_id,0)=? AND COALESCE(d.job_delivery,?::uuid)=?::uuid AND d.exhausted=?
				AND NOT EXISTS (SELECT 1 FROM publication_first_lyrics_result WHERE position_id=d.position_id)
				AND `+automaticAlbumDispatchPositionAvailableSQL,
			next.Key, next.JobID, next.JobDelivery, row.ApplyOperationID, row.Delivery, positionID, row.ReleaseID, row.OutputEpoch,
			previous.Key, previous.JobID, uuid.Nil, previous.JobDelivery, previous.Exhausted).Exec(ctx)
		return checkAutomaticAlbumDispatchWrite(result, err, "replace automatic first lyrics lookup")
	}
	// A released lookup keeps its demand row but has no lookup key or job.
	result, err := tx.NewRaw(`INSERT INTO publication_automatic_album_lyrics_demand AS demand
		(apply_operation_id,album_delivery,position_id,demanded,lookup_key,job_id,job_delivery,exhausted)
		SELECT d.apply_operation_id,d.album_delivery,d.position_id,true,?,?,?,false
		FROM (VALUES (?::uuid,?::uuid,?::uuid)) d(apply_operation_id,album_delivery,position_id)
		JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
		WHERE album.release_id=? AND album.output_epoch=? AND `+automaticAlbumDispatchPositionAvailableSQL+`
			AND NOT EXISTS (SELECT 1 FROM publication_first_lyrics_result WHERE position_id=d.position_id)
		ON CONFLICT (apply_operation_id,album_delivery,position_id) DO UPDATE SET
			demanded=true,lookup_key=EXCLUDED.lookup_key,job_id=EXCLUDED.job_id,
			job_delivery=EXCLUDED.job_delivery,exhausted=false
		WHERE demand.lookup_key IS NULL AND demand.job_id IS NULL AND demand.job_delivery IS NULL AND NOT demand.exhausted`,
		next.Key, next.JobID, next.JobDelivery, row.ApplyOperationID, row.Delivery, positionID,
		row.ReleaseID, row.OutputEpoch).Exec(ctx)
	return checkAutomaticAlbumDispatchWrite(result, err, "register automatic first lyrics lookup")
}

func changeAutomaticFirstLyricsLookup(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, old automaticFirstLyricsLookup, exhausted bool) error {
	result, err := tx.NewRaw(`UPDATE publication_automatic_album_lyrics_demand d SET exhausted=?
		FROM publication_automatic_album album
		WHERE album.apply_operation_id=d.apply_operation_id AND album.album_delivery=d.album_delivery
			AND d.apply_operation_id=? AND d.album_delivery=? AND d.position_id=?
			AND album.release_id=? AND album.output_epoch=?
			AND d.lookup_key=? AND d.job_id=? AND d.job_delivery=? AND d.exhausted=?
			AND `+automaticAlbumDispatchPositionAvailableSQL,
		exhausted, row.ApplyOperationID, row.Delivery, positionID, row.ReleaseID, row.OutputEpoch,
		old.Key, old.JobID, old.JobDelivery, old.Exhausted).Exec(ctx)
	return checkAutomaticAlbumDispatchWrite(result, err, "mark automatic first lyrics lookup exhausted")
}

func checkAutomaticAlbumDispatchWrite(result sql.Result, err error, operation string) error {
	if err != nil {
		return automaticAlbumDispatchConflict(operation, fmt.Errorf("%s: %w", operation, err))
	}
	if err := requireRowsAffected(result, 1, operation); err != nil {
		return automaticAlbumDispatchConflict(operation, errors.Join(ErrPublicationAdmissionConflict, err))
	}
	return nil
}

func settleExhaustedAutomaticAlbumFirstLyrics(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition, blocked []uuid.UUID) error {
	for _, positionID := range blocked {
		position := automaticAlbumLyricsDemandAt(scope, positionID)
		if position.consumedCurrent() {
			continue
		}
		if err := insertBlockedAutomaticAlbumDispatchPosition(ctx, tx, row, positionID, position.FirstLyricsLookup); err != nil {
			return err
		}
		position.Prerequisites = &automaticAlbumPrerequisites{CurrentData: true, Done: true, Failed: true}
		if err := recordAutomaticPositionOutcome(ctx, tx, row, positionID, automaticPositionBlocked, string(ScanPipelineAutomaticAlbumLyricsUnavailable), nil); err != nil {
			return err
		}
	}
	return finishAutomaticAlbumDispatchPositions(ctx, tx, row, scope)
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
	const jobMatch = `SELECT 1 FROM river_job j WHERE j.id=? AND j.kind=? AND j.queue=?
		AND j.state='running' AND j.attempt=? AND j.attempted_at IS NOT DISTINCT FROM ?
		AND j.args->>'apply_operation_id'=? AND j.args->>'delivery'=? AND j.args->>'position_id'=? AND j.args->>'lookup_key'=?`
	jobArgs := []any{execution.ID, args.Kind(), publication.AssetsQueue, execution.Attempt, execution.AttemptedAt,
		args.ApplyOperationID.String(), args.Delivery.String(), args.PositionID.String(), args.LookupKey}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The payload can predate a redispatch, but the demand must still own
		// that exact job and belong to the live grant for this position.
		writeArgs := []any{exhausted, args.PositionID, args.ApplyOperationID, args.PositionID,
			args.LookupKey, execution.ID, args.Delivery}
		var positionID uuid.UUID
		err := tx.NewRaw(`WITH decision AS (
			SELECT ? AND NOT EXISTS (SELECT 1 FROM publication_first_lyrics_result WHERE position_id=?) AS exhausted
		)
		UPDATE publication_automatic_album_lyrics_demand d
		SET exhausted=decision.exhausted,lookup_key=CASE WHEN decision.exhausted THEN d.lookup_key END,
			job_id=CASE WHEN decision.exhausted THEN d.job_id END,
			job_delivery=CASE WHEN decision.exhausted THEN d.job_delivery END
		FROM publication_automatic_album album, decision
		WHERE album.apply_operation_id=d.apply_operation_id AND album.album_delivery=d.album_delivery
			AND d.apply_operation_id=? AND d.position_id=? AND d.lookup_key=? AND d.job_id=? AND d.job_delivery=?
			AND NOT d.exhausted AND `+automaticAlbumDispatchPositionAvailableSQL+`
			AND EXISTS (`+jobMatch+`)
		RETURNING d.position_id`, append(writeArgs, jobArgs...)...).Scan(ctx, &positionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("finish automatic first lyrics delivery: %w", err)
		}
		if err := recheckAutomaticAlbumAssetExecution(ctx, tx, jobMatch, jobArgs); err != nil {
			return err
		}
		return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, args, client)
	})
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	return err
}

func recheckAutomaticAlbumAssetExecution(ctx context.Context, tx bun.Tx, jobMatch string, jobArgs []any) error {
	// A demand write can wait on another writer. Recheck the execution in a
	// fresh statement instead of holding a River row lock across the handoff.
	var live bool
	if err := tx.NewRaw(`SELECT EXISTS (`+jobMatch+`)`, jobArgs...).Scan(ctx, &live); err != nil {
		return fmt.Errorf("recheck automatic album asset execution: %w", err)
	}
	if !live {
		return ErrPublicationAlbumDeliveryStale
	}
	return nil
}

// ReadAutomaticAlbumFirstLyricsRequest follows the current delivery for the
// logical album; an intervening redispatch does not renew lyrics budgets.
func (repository *SetupManagerRepository) ReadAutomaticAlbumFirstLyricsRequest(ctx context.Context, applyID uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	var request *PublicationAutoAlbumRequest
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var delivery uuid.UUID
		err := tx.NewRaw(`SELECT album_delivery FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &delivery)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		request, err = readPublicationAutoAlbum(ctx, automaticAlbumReadSnapshot{tx}, applyID, delivery)
		return err
	})
	return request, err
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
