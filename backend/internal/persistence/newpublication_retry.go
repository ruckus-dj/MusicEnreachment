package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// RetryPublicationOperationAndEnqueue retries one failed first-audio or rewrite
// publication under the same operation and frozen attempt. The operation, its
// source hold identity transfer, and River delivery are committed atomically.
func (repository *SetupManagerRepository) RetryPublicationOperationAndEnqueue(ctx context.Context, id uuid.UUID, client RiverInserter) (*Operation, error) {
	if client == nil {
		return nil, errors.New("retry publication: River client is required")
	}
	var retried *Operation
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("retry publication: lock output admission gate: %w", err)
		}
		captured := new(Operation)
		if err := tx.NewSelect().Model(captured).Where("id=?", id).Scan(ctx); err != nil {
			return fmt.Errorf("retry publication: read operation: %w", err)
		}
		if captured.Kind != "publish_track_v1" || captured.State != "failed" {
			return errors.New("retry publication: only a failed publication can be retried")
		}
		var positionID, epoch uuid.UUID
		if err := tx.NewRaw(`SELECT position_id,epoch FROM track_publication_attempt WHERE operation_id=?`, id).Scan(ctx, &positionID, &epoch); err != nil {
			return fmt.Errorf("retry publication: read frozen attempt identity: %w", err)
		}
		var currentEpoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR UPDATE`).Scan(ctx, &currentEpoch); err != nil {
			return fmt.Errorf("retry publication: lock namespace epoch: %w", err)
		}
		if currentEpoch != epoch {
			return errors.New("retry publication: output namespace changed since admission")
		}
		var lockedPosition uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE`, positionID).Scan(ctx, &lockedPosition); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("retry publication: publication position no longer exists")
			}
			return fmt.Errorf("retry publication: lock position: %w", err)
		}
		attempt := new(TrackPublicationAttempt)
		if err := tx.NewSelect().Model(attempt).Where("operation_id=?", id).For("UPDATE").Scan(ctx); err != nil {
			return fmt.Errorf("retry publication: lock attempt: %w", err)
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("retry publication: lock operation: %w", err)
		}
		if operation.Kind != "publish_track_v1" || operation.State != "failed" ||
			operation.Attempt != captured.Attempt || !sameScanJobID(operation.RiverJobID, captured.RiverJobID) ||
			attempt.PositionID != positionID || attempt.Epoch != epoch ||
			(attempt.IntentKind != "audio" && attempt.IntentKind != "rewrite") ||
			len(attempt.FrozenInputs) == 0 || len(attempt.NamespaceManifest) == 0 {
			return errors.New("retry publication: failed attempt is not a retryable simple publication")
		}
		version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
		if err != nil {
			return fmt.Errorf("retry publication: read frozen input version: %w", err)
		}
		var recoveryClaim *PublicationExecutionClaim
		if version == PublicationSourceRepublishInputsVersion {
			if operation.Stage == "source_republish_recovery_required" {
				return errors.New("retry publication: interrupted source republish requires recovery and cannot be retried")
			}
			claim := new(PublicationExecutionClaim)
			claimErr := tx.NewSelect().Model(claim).Where("operation_id=?", id).For("UPDATE").Scan(ctx)
			if claimErr != nil && !errors.Is(claimErr, sql.ErrNoRows) {
				return fmt.Errorf("retry publication: read execution recovery state: %w", claimErr)
			}
			if claimErr == nil && claim.State == "recovery_required" {
				return errors.New("retry publication: interrupted source republish requires recovery and cannot be retried")
			}
			if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget {
				input, err := DecodePublicationInputs(attempt.FrozenInputs)
				if err != nil || !validSourceRepublishPreparation(input) || attempt.ExpectedGeneration == nil ||
					input.SourceRepublish.Current.Generation != *attempt.ExpectedGeneration ||
					input.SourceRepublish.SourceAuthority.PositionID != attempt.PositionID ||
					input.SourceRepublish.SourceAuthority.PublicationGeneration != *attempt.ExpectedGeneration ||
					input.SourceRepublish.SourceAuthority.PublicationEpoch != attempt.Epoch || claimErr != nil ||
					(claim.State != "executing" && claim.State != "quiescent") || claim.ApplicationAttempt != operation.Attempt ||
					operation.RiverJobID == nil || claim.RiverJobID != *operation.RiverJobID || claim.Epoch != attempt.Epoch ||
					claim.RiverAttempt <= 0 || claim.ClaimUUID == uuid.Nil || claim.BootUUID == uuid.Nil || claim.DeliveryToken == "" {
					return errors.New("retry publication: source-republish recovery claim is not eligible for guarded retry")
				}
				recoveryClaim = claim
			} else if attempt.ResumeMode != PublicationResumeModePrepare {
				return errors.New("retry publication: unsupported publication resume mode")
			}
		} else if attempt.ResumeMode != PublicationResumeModePrepare {
			return errors.New("retry publication: source-republish resume mode requires v4 frozen inputs")
		}
		var currentGeneration *uuid.UUID
		readErr := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, positionID).Scan(ctx, &currentGeneration)
		if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
			return fmt.Errorf("retry publication: read current publication generation: %w", readErr)
		}
		if !sameOptionalUUID(currentGeneration, attempt.ExpectedGeneration) {
			return errors.New("retry publication: current publication generation changed")
		}

		var held *PublicationSourceHold
		var riverJob struct {
			ID        int64  `bun:"id"`
			Kind      string `bun:"kind"`
			Queue     string `bun:"queue"`
			State     string `bun:"state"`
			Attempt   int    `bun:"attempt"`
			ArgsMatch bool   `bun:"args_match"`
		}
		if operation.RiverJobID != nil {
			err = tx.NewRaw(`SELECT id,kind,queue,state,attempt,args = jsonb_build_object('operation_id', ?::text) AS args_match FROM river_job WHERE id=? FOR UPDATE`, id.String(), *operation.RiverJobID).Scan(ctx, &riverJob)
			if errors.Is(err, sql.ErrNoRows) {
				riverJob.State = "missing"
			} else if err != nil {
				return fmt.Errorf("retry publication: lock previous River job: %w", err)
			}
			if riverJob.State != "missing" && riverJob.State != "completed" && riverJob.State != "cancelled" && riverJob.State != "discarded" {
				return errors.New("retry publication: previous River job is not terminal")
			}
			if recoveryClaim != nil && (riverJob.State == "missing" || riverJob.ID != recoveryClaim.RiverJobID ||
				riverJob.Kind != "publish_track_v1" || riverJob.Attempt != recoveryClaim.RiverAttempt) {
				return errors.New("retry publication: terminal source-republish delivery does not match recovery claim")
			}
			var hold PublicationSourceHold
			err = tx.NewSelect().Model(&hold).Where("operation_id=?", id).For("UPDATE").Scan(ctx)
			if err == nil {
				if hold.ApplicationAttempt != operation.Attempt || hold.RiverJobID != *operation.RiverJobID || hold.Epoch != attempt.Epoch {
					return errors.New("retry publication: source hold does not match the failed delivery")
				}
				held = &hold
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("retry publication: lock source hold: %w", err)
			}
		}
		var receiptMarker *uuid.UUID
		if version == PublicationAudioUpgradeInputsVersion {
			retryInput, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil {
				return fmt.Errorf("retry publication: decode audio-upgrade inputs: %w", err)
			}
			receiptMarker = publicationReceiptTrackSourceID(retryInput)
		}
		if receiptMarker == nil {
			if held != nil && (held.ReceiptTrackSourceID != nil || held.ReceiptTrackID != nil) {
				return errors.New("retry publication: ordinary input retains a receipt source pin")
			}
		} else if held == nil || held.ReceiptTrackSourceID == nil || *held.ReceiptTrackSourceID != *receiptMarker || held.ReceiptTrackID == nil {
			return errors.New("retry publication: source hold does not match the frozen receipt pin")
		}
		if operation.RiverJobID == nil {
			return errors.New("retry publication: failed operation has no registered River job")
		}
		if _, err := tx.NewRaw(`DELETE FROM publication_execution_claim WHERE operation_id=?`, id).Exec(ctx); err != nil {
			return fmt.Errorf("retry publication: clear obsolete execution claim: %w", err)
		}
		if held != nil {
			if _, err := tx.NewRaw(`DELETE FROM publication_source_hold WHERE operation_id=?`, id).Exec(ctx); err != nil {
				return fmt.Errorf("retry publication: release previous source-hold identity: %w", err)
			}
		}
		if err := preserveScanPipelineOperationEnd(ctx, tx, operation); err != nil {
			return err
		}
		if err := recordScanPipelinePublicationManual(ctx, tx, attempt.Epoch, attempt.PositionID, operation); err != nil {
			return err
		}
		preparedCandidate := attempt.PreparedCandidate != nil
		if !riverJob.ArgsMatch {
			return errors.New("retry publication: original River delivery arguments do not match")
		}
		var jobID int64
		switch riverJob.Kind {
		case (publication.AssetsArgs{}).Kind():
			if riverJob.Queue != publication.AssetsQueue || !publicationAttemptNeedsPreparedLyrics(attempt.FrozenInputs) || preparedCandidate {
				return errors.New("retry publication: original asset delivery does not match the attempt")
			}
			if attempt.PreparedLyrics != nil {
				// Assets are already committed: this is a stage handoff, not a
				// retry of the registered asset delivery.
				if err := attempt.PreparedLyrics.Validate(); err != nil {
					return fmt.Errorf("retry publication: invalid prepared lyrics: %w", err)
				}
				trackInput, err := DecodePublicationInputs(attempt.FrozenInputs)
				if err != nil {
					return fmt.Errorf("retry publication: decode frozen install inputs: %w", err)
				}
				queue, err := publicationTrackQueue(ctx, tx, id, attempt, trackInput, false)
				if err != nil {
					return fmt.Errorf("retry publication: resolve install queue: %w", err)
				}
				result, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: id}, publication.TrackInsertOpts(queue))
				if err != nil {
					return fmt.Errorf("retry publication: insert handoff River job: %w", err)
				}
				if result == nil || result.Job == nil {
					return errors.New("retry publication: River handoff job is missing")
				}
				jobID = result.Job.ID
			}
		case (publication.TrackArgs{}).Kind():
			if !publicationAttemptReadyForTrackDelivery(attempt) {
				return errors.New("retry publication: track delivery has no prepared lyrics")
			}
			trackInput, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil {
				return fmt.Errorf("retry publication: decode frozen install inputs: %w", err)
			}
			trackQueue, err := publicationTrackQueue(ctx, tx, id, attempt, trackInput, false)
			if err != nil {
				return fmt.Errorf("retry publication: resolve install queue: %w", err)
			}
			if riverJob.Queue != trackQueue && (!preparedCandidate || riverJob.Queue != publication.Queue) {
				return errors.New("retry publication: original track delivery has an unexpected queue")
			}
		default:
			return errors.New("retry publication: original River delivery has an unexpected kind")
		}
		if jobID == 0 {
			retrier, ok := client.(RiverRetrier)
			if !ok {
				return errors.New("retry publication: transactional River retry is unavailable")
			}
			job, err := retrier.JobRetryTx(ctx, tx.Tx, *operation.RiverJobID)
			if err != nil {
				return fmt.Errorf("retry publication: rearm River job: %w", err)
			}
			if job == nil || job.ID != *operation.RiverJobID || string(job.State) != "available" {
				return errors.New("retry publication: River job was not rearmed")
			}
			jobID = job.ID
		}
		operation.State = "queued"
		operation.Stage = "queued"
		operation.SafeError = nil
		operation.StartedAt = nil
		operation.FinishedAt = nil
		operation.BytesCompleted = 0
		operation.BytesTotal = nil
		operation.RiverJobID = &jobID
		operation.Attempt++
		if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &operation.UpdatedAt); err != nil {
			return fmt.Errorf("retry publication: read database clock: %w", err)
		}
		if _, err := tx.NewUpdate().Model(operation).
			Column("state", "stage", "safe_error", "started_at", "finished_at", "bytes_completed", "bytes_total", "river_job_id", "attempt", "updated_at").
			WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("retry publication: update operation: %w", err)
		}
		if preparedCandidate {
			if _, err := tx.NewRaw(`UPDATE track_publication_attempt SET phase='queued' WHERE operation_id=?`, id).Exec(ctx); err != nil {
				return fmt.Errorf("retry publication: queue frozen attempt: %w", err)
			}
		} else if _, err := tx.NewRaw(`UPDATE track_publication_attempt SET phase='queued' WHERE operation_id=?`, id).Exec(ctx); err != nil {
			return fmt.Errorf("retry publication: queue frozen attempt: %w", err)
		}
		if held != nil {
			held.ApplicationAttempt = operation.Attempt
			held.RiverJobID = jobID
			if _, err := tx.NewInsert().Model(held).Exec(ctx); err != nil {
				return fmt.Errorf("retry publication: transfer source hold: %w", err)
			}
		}
		retried = operation
		return nil
	})
	if err != nil {
		return nil, err
	}
	return retried, nil
}
