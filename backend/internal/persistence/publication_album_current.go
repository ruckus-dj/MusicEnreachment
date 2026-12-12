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
	"github.com/uptrace/bun"
)

var (
	ErrAutomaticAlbumCurrentCoverNotReady = errors.New("current automatic album cover is not ready")
	ErrAutomaticAlbumCurrentSourceChanged = errors.New("current automatic album selected source changed")
)

// DispatchCurrentAutomaticAlbum records only delivery ownership, not the
// inputs that made the positions runnable. An already initialized legacy
// handoff must finish in its own mode.
func (repository *SetupManagerRepository) DispatchCurrentAutomaticAlbum(ctx context.Context, request PublicationAutoAlbumRequest, positions []uuid.UUID, client RiverInserter) (bool, error) {
	dispatched := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, request.ApplyOperationID, request.Delivery)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrPublicationAlbumDeliveryStale
		}
		if row.OutputEpoch != request.OutputEpoch || row.ReleaseID != request.ReleaseID || len(scope) != len(request.Scope) ||
			!bytes.Equal(row.LocalLayout, request.LocalLayout) {
			return ErrPublicationAdmissionConflict
		}
		for i, position := range scope {
			if !reflect.DeepEqual(position.PublicationAutoAlbumPosition, request.Scope[i]) {
				return ErrPublicationAdmissionConflict
			}
		}
		for _, position := range scope {
			if position.Prerequisites != nil && !position.consumedCurrent() {
				dispatched = position.Prerequisites.CurrentData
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
		for i := range scope {
			position := scope[i].PositionID
			if !selected[position] {
				if !scope[i].consumedCurrent() {
					if err := insertAutomaticAlbumPosition(ctx, tx, row, position, 0, true, false); err != nil {
						return err
					}
					if err := recordAutomaticPositionOutcome(ctx, tx, row, position, automaticPositionSuperseded, "", nil); err != nil {
						return err
					}
				}
				continue
			}
			delete(selected, position)
			if scope[i].consumedCurrent() {
				return ErrPublicationAdmissionConflict
			}
			args := AutomaticAlbumPositionArgs{ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery, PositionID: position}
			job, err := client.InsertTx(ctx, tx.Tx, args, automaticAlbumResumeInsertOpts())
			if err != nil {
				return fmt.Errorf("dispatch current automatic album position: %w", err)
			}
			if job == nil || job.Job == nil || job.Job.ID <= 0 {
				return errors.New("dispatch current automatic album position: missing job identity")
			}
			if err := insertAutomaticAlbumPosition(ctx, tx, row, position, job.Job.ID, false, false); err != nil {
				return err
			}
		}
		if len(selected) != 0 {
			return ErrPublicationAdmissionConflict
		}
		dispatched = true
		return nil
	})
	return dispatched, err
}

// RedispatchCurrentAutomaticAlbumPosition returns unresolved demand to the
// dispatcher. The position job must not prepare assets. Changing the delivery
// invalidates other unstarted positions while preserving admitted publications.
func (repository *SetupManagerRepository) RedispatchCurrentAutomaticAlbumPosition(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, client RiverInserter) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Delivery rotation takes the parent lock first and never upgrades a
		// shared grant lock held by an in-flight child.
		var applyID uuid.UUID
		err := tx.NewRaw(`SELECT apply_operation_id FROM publication_automatic_album
			WHERE apply_operation_id=? AND album_delivery=? FOR UPDATE`, args.ApplyOperationID, args.Delivery).Scan(ctx, &applyID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		row, err := lockRunningAutomaticAlbumPosition(ctx, tx, args, execution)
		if err != nil || row == nil {
			return err
		}
		if client == nil {
			return ErrPublicationAdmissionConflict
		}
		return resumeAutomaticAlbumDispatcher(ctx, tx, client, row.ApplyOperationID, row.Delivery)
	})
}

// ReadAutomaticAlbumConsumedPositions returns admission bookkeeping, separate
// from request identity. The locked dispatch transaction checks it again.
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
	return automaticAlbumCurrentCover(ctx, repository.db, snapshot)
}

func automaticAlbumCurrentCover(ctx context.Context, db bun.IDB, snapshot *LibraryFirstPublicationContext) (bool, error) {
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
	if tx, locked := db.(bun.Tx); locked {
		// The guarded admission/dispatch snapshot already locked the release.
		// Source cover ranking reaches the whole release, not just this
		// position, even though its selected cover row was separately pinned.
		if err := lockPublicationReleaseCoverSources(ctx, tx, input.ReleaseID); err != nil {
			return false, fmt.Errorf("guard saved source cover ranking: %w", err)
		}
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

func automaticAlbumHasSavedSourceCover(ctx context.Context, db bun.IDB, releaseID uuid.UUID) (bool, error) {
	var candidate bool
	err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM release_track position
		JOIN track_source association ON association.track_id=position.track_id
		LEFT JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
		WHERE position.release_id=? AND (result.cover_error IS NOT NULL
			OR (result.cover_observed AND result.cover_data IS NOT NULL)
			OR (association.selected AND result.cover_observed IS DISTINCT FROM true))
	)`, releaseID).Scan(ctx, &candidate)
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

func readAutomaticFirstCoverFront(ctx context.Context, db bun.IDB, editionID uuid.UUID) (automaticFirstCoverFront, error) {
	var front automaticFirstCoverFront
	query := `SELECT r.front_status,r.front_checked_at,r.front_error,r.front_absence_verified,COALESCE(r.front_sha256,i.sha256) AS digest
		FROM cover_art_archive_release r LEFT JOIN cover_art_archive_image i
		ON i.release_mbid=r.release_mbid AND i.image_id=r.front_image_id AND i.original_mime=r.front_image_mime
		WHERE r.release_mbid=?`
	if _, locking := db.(bun.Tx); locking {
		// All CAA writers use this exact unique key. Materializing the
		// default fences a first front observation just like an existing row.
		if _, err := db.ExecContext(ctx, `INSERT INTO cover_art_archive_release(release_mbid) VALUES (?) ON CONFLICT (release_mbid) DO NOTHING`, editionID); err != nil {
			return front, err
		}
		query += ` FOR SHARE OF r`
	}
	err := db.NewRaw(query, editionID).Scan(ctx, &front)
	if errors.Is(err, sql.ErrNoRows) {
		return automaticFirstCoverFront{}, nil
	}
	return front, err
}
