package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

var (
	ErrAutomaticAlbumCurrentCoverNotReady = errors.New("current automatic album cover is not ready")
	ErrAutomaticAlbumCurrentSourceChanged = errors.New("current automatic album selected source changed")
	ErrAutomaticAlbumCurrentInputsChanged = errors.New("current automatic album inputs changed during admission")
	ErrAutomaticAlbumCurrentPositionBusy  = errors.New("current automatic album position has an unfinished publication")
	// ErrAutomaticAlbumPositionSuperseded means the matching grant is no
	// longer applicable or the position already has a CURRENT publication.
	ErrAutomaticAlbumPositionSuperseded = fmt.Errorf("automatic album position superseded: %w", ErrPublicationAdmissionConflict)
)

// AutomaticAlbumPositionBusy identifies the unfinished publication occupying a position.
type AutomaticAlbumPositionBusy struct {
	OwnerOperationID uuid.UUID
}

func (err AutomaticAlbumPositionBusy) Error() string { return err.Unwrap().Error() }

func (err AutomaticAlbumPositionBusy) Unwrap() error { return ErrAutomaticAlbumCurrentPositionBusy }

func albumGrantChange(ctx context.Context, row *automaticAlbumPrerequisiteRow, request PublicationAutoAlbumRequest, size int) error {
	field := "local_layout"
	switch {
	case row.OutputEpoch != request.OutputEpoch:
		field = "output_epoch"
	case row.ReleaseID != request.ReleaseID:
		field = "album_release"
	case size != len(request.Scope):
		field = "scope_size"
	default:
		return deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, field,
			len(request.LocalLayout) != 0, len(row.LocalLayout) != 0, !bytes.Equal(row.LocalLayout, request.LocalLayout))
	}
	return deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, field, true, true, true)
}

// DispatchCurrentAutomaticAlbum records only delivery ownership, not the
// inputs that made the positions runnable.
func (repository *SetupManagerRepository) DispatchCurrentAutomaticAlbum(ctx context.Context, request PublicationAutoAlbumRequest, positions []uuid.UUID, client RiverInserter) (bool, error) {
	type slot struct {
		positionID uuid.UUID
		runnable   bool
	}
	var plan []slot
	var grant *automaticAlbumPrerequisiteRow
	dispatched := false
	err := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		if row.OutputEpoch != request.OutputEpoch || row.ReleaseID != request.ReleaseID || len(scope) != len(request.Scope) ||
			!bytes.Equal(row.LocalLayout, request.LocalLayout) {
			return automaticAlbumDispatchConflict("position_dispatch_grant_changed", albumGrantChange(ctx, row, request, len(scope)))
		}
		for i, position := range scope {
			if !reflect.DeepEqual(position.PublicationAutoAlbumPosition, request.Scope[i]) {
				return automaticAlbumDispatchConflict("position_dispatch_scope_changed",
					deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, "album_scope", true, true, true))
			}
		}
		for _, position := range scope {
			if position.Prerequisites != nil && !position.consumedCurrent() {
				dispatched = true
				return nil
			}
		}
		if client == nil || len(positions) == 0 {
			return errors.New("dispatch current automatic album: missing positions or River client")
		}
		selected := make(map[uuid.UUID]bool, len(positions))
		for _, position := range positions {
			selected[position] = true
		}
		for _, position := range scope {
			runnable := selected[position.PositionID]
			delete(selected, position.PositionID)
			if position.consumedCurrent() {
				if runnable {
					return automaticAlbumDispatchConflict("position_dispatch_selected_consumed", ErrPublicationAdmissionConflict)
				}
				continue
			}
			plan = append(plan, slot{position.PositionID, runnable})
		}
		if len(selected) != 0 {
			return automaticAlbumDispatchConflict("position_dispatch_selected_outside_scope", ErrPublicationAdmissionConflict)
		}
		grant = row
		return nil
	})
	if err != nil || grant == nil {
		return dispatched, err
	}

	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := recheckAutomaticAlbumDispatchAuthority(ctx, tx, grant); err != nil {
			return err
		}
		for _, slot := range plan {
			if !slot.runnable {
				if err := insertCurrentAutomaticAlbumDispatchPosition(ctx, tx, grant, slot.positionID, 0); err != nil {
					return err
				}
				if err := recordAutomaticPositionOutcome(ctx, tx, grant, slot.positionID, automaticPositionSuperseded, "", nil); err != nil {
					return err
				}
				continue
			}
			args := AutomaticAlbumPositionArgs{ApplyOperationID: grant.ApplyOperationID, Delivery: grant.Delivery, PositionID: slot.positionID}
			job, err := client.InsertTx(ctx, tx.Tx, args, automaticAlbumResumeInsertOpts())
			if err != nil {
				return fmt.Errorf("dispatch current automatic album position: %w", err)
			}
			if job == nil || job.Job == nil || job.Job.ID <= 0 {
				return errors.New("dispatch current automatic album position: missing job identity")
			}
			if err := insertCurrentAutomaticAlbumDispatchPosition(ctx, tx, grant, slot.positionID, job.Job.ID); err != nil {
				return err
			}
		}
		// If a child INSERT waited on its parent FK, use a fresh statement
		// snapshot to reject a grant or planner execution replaced meanwhile.
		return recheckAutomaticAlbumDispatchAuthority(ctx, tx, grant)
	})
	if !errors.Is(err, errAutomaticAlbumPositionRegistrationLost) {
		return err == nil, err
	}

	// ON CONFLICT can see a concurrent insert that our INSERT's snapshot
	// could not. Only inspect the winner after rolling back all our inserts.
	var equivalent bool
	probeErr := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		if err := recheckAutomaticAlbumDispatchAuthority(ctx, tx, grant); err != nil {
			return err
		}
		var owned []struct {
			PositionID uuid.UUID `bun:"position_id"`
			Runnable   bool      `bun:"runnable"`
		}
		if err := tx.NewRaw(`SELECT position_id, position_job_id IS NOT NULL AS runnable
			FROM publication_automatic_album_position WHERE apply_operation_id=? AND album_delivery=?`,
			grant.ApplyOperationID, grant.Delivery).Scan(ctx, &owned); err != nil {
			return fmt.Errorf("read concurrent automatic album position dispatch: %w", err)
		}
		byPosition := make(map[uuid.UUID]bool, len(owned))
		for _, position := range owned {
			byPosition[position.PositionID] = position.Runnable
		}
		for _, slot := range plan {
			if runnable, ok := byPosition[slot.positionID]; !ok || runnable != slot.runnable {
				return nil
			}
		}
		equivalent = true
		return nil
	})
	if probeErr != nil {
		return false, probeErr
	}
	if equivalent {
		return true, nil
	}
	return false, err
}

var errAutomaticAlbumPositionRegistrationLost = fmt.Errorf("automatic album position registration lost: %w", ErrPublicationAdmissionConflict)

type automaticAlbumDispatchConflictError struct {
	reason string
	cause  error
}

func (err automaticAlbumDispatchConflictError) Error() string { return err.cause.Error() }
func (err automaticAlbumDispatchConflictError) Unwrap() error { return err.cause }

func automaticAlbumDispatchConflict(reason string, cause error) error {
	return automaticAlbumDispatchConflictError{reason: reason, cause: cause}
}

// AutomaticAlbumDispatchConflictReason returns only a fixed dispatcher witness
// code, not database errors or input values.
func AutomaticAlbumDispatchConflictReason(err error) string {
	var conflict automaticAlbumDispatchConflictError
	if errors.As(err, &conflict) {
		return conflict.reason
	}
	return ""
}

func automaticAlbumDispatchGrantProof(ctx context.Context, row *automaticAlbumPrerequisiteRow) (string, []any) {
	proof, args := automaticAlbumDispatchGrantWitness(row)
	// River workers carry an exact execution stamp. Direct repository calls
	// have no planner execution and are fenced by the grant and child writes.
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok {
		proof += ` AND EXISTS (SELECT 1 FROM river_job j WHERE j.id=? AND j.kind=? AND j.queue=?
			AND j.state='running' AND j.attempt=? AND j.attempted_at=?
			AND j.args->>'apply_operation_id'=album.apply_operation_id::text AND j.args->>'delivery'=album.album_delivery::text)`
		args = append(args, stamp.JobID, (PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue, stamp.Attempt, stamp.AttemptedAt)
	}
	return proof, args
}

func automaticAlbumDispatchGrantWitness(row *automaticAlbumPrerequisiteRow) (string, []any) {
	var layout any
	if row.LocalLayout != nil {
		layout = string(row.LocalLayout)
	}
	proof := `album.release_id=? AND album.output_epoch=?
		AND album.scope=?::jsonb AND album.local_layout IS NOT DISTINCT FROM ?::jsonb`
	return proof, []any{row.ReleaseID, row.OutputEpoch, string(row.Scope), layout}
}

func insertCurrentAutomaticAlbumDispatchPosition(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, jobID int64) error {
	proof, proofArgs := automaticAlbumDispatchGrantProof(ctx, row)
	args := append([]any{jobID, jobID == 0, row.ApplyOperationID, row.Delivery, positionID}, proofArgs...)
	result, err := tx.NewRaw(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,position_id,album_delivery,position_job_id,done,failed)
		SELECT d.apply_operation_id,d.position_id,d.album_delivery,NULLIF(?,0),?,false
		FROM (VALUES (?::uuid,?::uuid,?::uuid)) d(apply_operation_id,album_delivery,position_id)
		JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
		WHERE `+proof+` AND `+automaticAlbumDispatchPositionAvailableSQL+`
		ON CONFLICT (apply_operation_id,position_id) DO NOTHING`, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("register current automatic album position: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read registered automatic album position change: %w", err)
	}
	if changed != 1 {
		if err := recheckAutomaticAlbumDispatchAuthority(ctx, tx, row); err != nil {
			return err
		}
		return automaticAlbumDispatchConflict("position_dispatch_registration_lost", errAutomaticAlbumPositionRegistrationLost)
	}
	return nil
}

func recheckAutomaticAlbumDispatchAuthority(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow) error {
	proof, proofArgs := automaticAlbumDispatchGrantProof(ctx, row)
	args := append([]any{row.ApplyOperationID, row.Delivery}, proofArgs...)
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_automatic_album album
		WHERE album.apply_operation_id=? AND album.album_delivery=? AND `+proof+`)`, args...).Scan(ctx, &current); err != nil {
		return fmt.Errorf("recheck automatic album dispatch authority: %w", err)
	}
	if !current {
		return ErrPublicationAlbumDeliveryStale
	}
	return nil
}

// Unlike a rotated delivery, a changed witness on the same delivery is a
// conflict, not a stale execution that may be completed without retrying.
func recheckAutomaticAlbumDemandAuthority(ctx context.Context, tx bun.Tx, grant *automaticAlbumPrerequisiteRow, conflictReason string) error {
	err := recheckAutomaticAlbumDispatchAuthority(ctx, tx, grant)
	if !errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return err
	}
	proof, args := automaticAlbumDispatchGrantWitness(grant)
	args = append(args, grant.ApplyOperationID, grant.Delivery)
	var sameGrant bool
	if err := tx.NewRaw(`SELECT `+proof+` FROM publication_automatic_album album WHERE apply_operation_id=? AND album_delivery=?`,
		args...).Scan(ctx, &sameGrant); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPublicationAlbumDeliveryStale
		}
		return fmt.Errorf("recheck automatic album demand grant: %w", err)
	}
	if !sameGrant {
		return automaticAlbumDispatchConflict(conflictReason, deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, "dispatch_grant", true, true, !sameGrant))
	}
	return ErrPublicationAlbumDeliveryStale
}

// RedispatchCurrentAutomaticAlbumPosition returns unresolved demand to the
// dispatcher. The position job must not prepare assets. Changing the delivery
// invalidates other unstarted positions while preserving admitted publications.
func (repository *SetupManagerRepository) RedispatchCurrentAutomaticAlbumPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, client RiverInserter) error {
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		ready, err := readAutomaticAlbumReadyPosition(ctx, tx, args, execution)
		if err != nil || ready == nil {
			return err
		}
		if client == nil {
			return ErrPublicationAdmissionConflict
		}
		nextDelivery, err := advanceAutomaticAlbumDelivery(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || nextDelivery == uuid.Nil {
			return err
		}
		// Rotate parent first, then consume the exact unresolved child. If it
		// lost authority after the probe, undo the rotation and FK cascades.
		retired, err := retireRunningAutomaticAlbumPosition(ctx, tx, args, execution, nextDelivery)
		if err != nil {
			return err
		}
		if !retired {
			return ErrPublicationAlbumDeliveryStale
		}
		if err := finishAutomaticAlbumDispatcherResume(ctx, tx, client, args.ApplyOperationID, args.Delivery, nextDelivery); err != nil {
			return err
		}
		var running bool
		if err := tx.NewRaw(`SELECT `+runningAutomaticAlbumPositionJobSQL, runningAutomaticAlbumPositionJobArgs(args, execution)...).Scan(ctx, &running); err != nil {
			return fmt.Errorf("recheck redispatched automatic album position job: %w", err)
		}
		if !running {
			return ErrPublicationAlbumDeliveryStale
		}
		return nil
	})
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	return err
}

// ReadAutomaticAlbumConsumedPositions returns admission bookkeeping, separate
// from request identity. Dispatch rechecks availability when it writes.
func (repository *SetupManagerRepository) ReadAutomaticAlbumConsumedPositions(ctx context.Context, applyID, delivery uuid.UUID) ([]uuid.UUID, error) {
	var positions []uuid.UUID
	err := repository.db.NewRaw(`SELECT ledger.position_id FROM publication_automatic_album album
		JOIN publication_automatic_album_position ledger USING (apply_operation_id)
		WHERE album.apply_operation_id=? AND album.album_delivery=? AND ledger.done`,
		applyID, delivery).Scan(ctx, &positions)
	return positions, err
}

// ReadAutomaticAlbumCurrentCover proves that the effective selection can be
// used as-is, without preparing artwork. A missing row is not a provider
// answer. Unlinked releases can omit artwork only with no saved source image.
func (repository *SetupManagerRepository) ReadAutomaticAlbumCurrentCover(ctx context.Context, snapshot *LibraryFirstPublicationContext) (bool, error) {
	var ready bool
	err := repository.db.RunInTx(ctx, automaticAlbumPlanningSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		var err error
		ready, err = automaticAlbumSnapshotCover(ctx, tx, snapshot)
		return err
	})
	return ready, err
}

func automaticAlbumSnapshotCover(ctx context.Context, db bun.IDB, snapshot *LibraryFirstPublicationContext) (bool, error) {
	if snapshot == nil || snapshot.EffectiveCoverInput.ReleaseID == uuid.Nil {
		return false, nil
	}
	input := snapshot.EffectiveCoverInput
	switch input.State {
	case "value":
		if input.Generation == nil || input.Derivative.State != PublicationCoverDerivativeReady {
			return false, nil
		}
		if input.Mode == "manual" {
			return true, nil
		}
	case "absent":
		if input.Mode != "automatic" {
			// A pending manual selection alone is not effective no-cover.
			return false, nil
		}
	default:
		return false, nil
	}
	var needsFallbackProof bool
	if snapshot.ArtworkEditionMBID != uuid.Nil {
		front, err := readAutomaticFirstCoverFront(ctx, db, snapshot.ArtworkEditionMBID)
		if err != nil {
			return false, fmt.Errorf("read current automatic album front: %w", err)
		}
		if front.Status == CoverArtArchiveFrontPresent && input.State == "value" && len(front.Digest) != 0 && bytes.Equal(front.Digest, input.SHA256) {
			return true, nil
		}
		// Downloading a front later does not change a committed fallback
		// selection. Applying that image is a separate release-cover action.
		needsFallbackProof = !automaticFirstFrontDefinitivelyAbsent(front)
	}
	if input.State == "value" || needsFallbackProof {
		decision, err := readAutomaticFirstSourceCoverDecision(ctx, db, input.ReleaseID)
		if err != nil || decision == nil || decision.EditionMBID != snapshot.ArtworkEditionMBID ||
			needsFallbackProof && decision.Version != AutomaticSourceCoverProviderFallback {
			return false, err
		}
		facts, err := readReleaseCoverRankingFacts(ctx, db, input.ReleaseID)
		if err != nil {
			return false, err
		}
		if input.State == "value" {
			return decision.SelectedGeneration == *input.Generation && automaticFirstSourceCoverMatches(*decision, facts, input.SHA256, input.MIME), nil
		}
		if decision.SelectedGeneration != uuid.Nil || decision.CandidateSetSHA256 != releaseCoverRankingFactsSHA256(facts) {
			return false, nil
		}
		return true, nil
	}
	candidate, err := automaticAlbumHasSavedSourceCover(ctx, db, input.ReleaseID)
	return !candidate, err
}

const automaticAlbumSavedSourceCoverExists = `EXISTS (
		SELECT 1 FROM release_track position
		JOIN track_source association ON association.track_id=position.track_id
		LEFT JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
		WHERE position.release_id=? AND (result.cover_error IS NOT NULL
			OR (result.cover_observed AND result.cover_data IS NOT NULL)
			OR (association.selected AND result.cover_observed IS DISTINCT FROM true))
	)`

func automaticAlbumHasSavedSourceCover(ctx context.Context, db bun.IDB, releaseID uuid.UUID) (bool, error) {
	var candidate bool
	err := db.NewRaw(`SELECT `+automaticAlbumSavedSourceCoverExists, releaseID).Scan(ctx, &candidate)
	if err != nil {
		return false, fmt.Errorf("read current automatic album source cover: %w", err)
	}
	return candidate, nil
}

type automaticFirstCoverFront struct {
	Status          string     `bun:"front_status"`
	Time            *time.Time `bun:"front_checked_at"`
	Digest          []byte     `bun:"digest"`
	Error           *string    `bun:"front_error"`
	AbsenceVerified bool       `bun:"front_absence_verified"`
}

const automaticFirstCoverFrontDigest = `COALESCE(r.front_sha256,i.sha256)`

const automaticFirstCoverFrontRows = `FROM cover_art_archive_release r LEFT JOIN cover_art_archive_image i
		ON i.release_mbid=r.release_mbid AND i.image_id=r.front_image_id AND i.original_mime=r.front_image_mime
		WHERE r.release_mbid=?`

func readAutomaticFirstCoverFront(ctx context.Context, db bun.IDB, editionID uuid.UUID) (automaticFirstCoverFront, error) {
	var front automaticFirstCoverFront
	err := db.NewRaw(`SELECT r.front_status,r.front_checked_at,r.front_error,
		COALESCE(r.front_absence_providers @> `+enabledCoverProvidersSQL+`, false) AS front_absence_verified,`+
		automaticFirstCoverFrontDigest+` AS digest `+automaticFirstCoverFrontRows, editionID).Scan(ctx, &front)
	if errors.Is(err, sql.ErrNoRows) {
		return automaticFirstCoverFront{}, nil
	}
	return front, err
}
