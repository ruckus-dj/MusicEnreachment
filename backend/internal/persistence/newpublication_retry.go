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
// publication under the same operation and confirmed intent. The operation, its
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
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &currentEpoch); err != nil {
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
		var nativePending, preparedPending bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_ordinary_install_permit WHERE operation_id=?),
			EXISTS(SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=?)`, id, id).
			Scan(ctx, &nativePending, &preparedPending); err != nil {
			return fmt.Errorf("retry publication: read pending installation: %w", err)
		}
		var currentGeneration *uuid.UUID
		readErr := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, positionID).Scan(ctx, &currentGeneration)
		if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
			return fmt.Errorf("retry publication: read current publication generation: %w", readErr)
		}
		if !sameOptionalUUID(currentGeneration, attempt.ExpectedGeneration) {
			return errors.New("retry publication: current publication generation changed")
		}
		if nativePending {
			// Keep the native permit on the same application attempt. Only
			// rebind a missing delivery when the old writer proved quiescent.
			if err := retryOrdinaryPublicationInstallation(ctx, tx, client, operation, attempt); err != nil {
				return err
			}
			if err := validatePublicationOperationOwnership(ctx, tx, id); err != nil {
				return fmt.Errorf("retry publication: %w", err)
			}
			retried = operation
			return nil
		}
		version, err := frozenPublicationInputVersion(attempt.FrozenInputs)
		if err != nil {
			return fmt.Errorf("retry publication: read frozen input version: %w", err)
		}
		var inspectionInput *PublicationInputs
		if version == PublicationSourceRepublishInputsVersion {
			if operation.Stage == "source_republish_recovery_required" {
				return errors.New("retry publication: interrupted source republish requires recovery and cannot be retried")
			}
			if attempt.ResumeMode == PublicationResumeModeInspectSourceRepublishTarget || sourceRepublishCandidateNeedsInspection(attempt) {
				input, err := DecodePublicationInputs(attempt.FrozenInputs)
				if err != nil || !validSourceRepublishPreparation(input) || attempt.ExpectedGeneration == nil ||
					input.SourceRepublish.Current.Generation != *attempt.ExpectedGeneration ||
					input.SourceRepublish.SourceAuthority.PositionID != attempt.PositionID ||
					input.SourceRepublish.SourceAuthority.PublicationGeneration != *attempt.ExpectedGeneration ||
					input.SourceRepublish.SourceAuthority.PublicationEpoch != attempt.Epoch {
					return errors.New("retry publication: source-republish recovery intent changed")
				}
				inspectionInput = &input
			} else if attempt.ResumeMode != PublicationResumeModePrepare {
				return errors.New("retry publication: unsupported publication resume mode")
			}
		} else if attempt.ResumeMode != PublicationResumeModePrepare {
			return errors.New("retry publication: source-republish resume mode requires v4 frozen inputs")
		}
		if operation.RiverJobID == nil {
			return errors.New("retry publication: failed operation has no registered River job")
		}

		var riverJob struct {
			Kind      string `bun:"kind"`
			Queue     string `bun:"queue"`
			State     string `bun:"state"`
			Attempt   int    `bun:"attempt"`
			ArgsMatch bool   `bun:"args_match"`
		}
		err = tx.NewRaw(`SELECT kind,queue,state,attempt,args = jsonb_build_object('operation_id', ?::text) AS args_match
			FROM river_job WHERE id=? FOR UPDATE`, id.String(), *operation.RiverJobID).Scan(ctx, &riverJob)
		if errors.Is(err, sql.ErrNoRows) {
			riverJob.State = "missing"
		} else if err != nil {
			return fmt.Errorf("retry publication: lock previous River job: %w", err)
		}
		if riverJob.State != "missing" && riverJob.State != "completed" && riverJob.State != "cancelled" && riverJob.State != "discarded" {
			return errors.New("retry publication: previous River job is not terminal")
		}
		var claim PublicationExecutionClaim
		claimErr := tx.NewSelect().Model(&claim).Where("operation_id=?", id).For("UPDATE").Scan(ctx)
		if claimErr != nil && !errors.Is(claimErr, sql.ErrNoRows) {
			return fmt.Errorf("retry publication: lock previous execution claim: %w", claimErr)
		}
		if claimErr == nil && (claim.State != "quiescent" || claim.ApplicationAttempt != operation.Attempt ||
			claim.RiverJobID != *operation.RiverJobID || claim.Epoch != attempt.Epoch ||
			claim.RiverAttempt <= 0 || claim.ClaimUUID == uuid.Nil || claim.BootUUID == uuid.Nil || claim.DeliveryToken == "" ||
			riverJob.State != "missing" && (riverJob.Kind != (publication.TrackArgs{}).Kind() ||
				claim.RiverAttempt > riverJob.Attempt)) {
			if preparedPending {
				return ErrPreparedPublicationInstallPending
			}
			return errors.New("retry publication: previous publication writer is not proved quiescent for this delivery")
		}
		if preparedPending {
			if claimErr != nil || attempt.PreparedCandidate == nil || attempt.PreparedCandidate.Validate() != nil ||
				attempt.PreparedCandidate.InputsDigest != PublicationPreparedCandidateInputsDigest(attempt) {
				return ErrPreparedPublicationInstallPending
			}
			// A proven-quiescent delivery can be replaced without editing the
			// permit. The replacement uses the prepared candidate only for F3
			// inspection as long as that exact permit remains outstanding.
			var exact bool
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM publication_prepared_install_permit p
				JOIN app_setting s ON s.setting_name='output_directory' AND s.setting_value=p.install_scope->>'Root'
				WHERE p.operation_id=? AND p.position_id=? AND p.epoch=? AND p.candidate_generation=?
				  AND p.native_authorized AND p.candidate_receipt=?::jsonb
				  AND p.install_scope->>'Root'=? AND p.install_scope #>> '{Target,PositionID}'=p.position_id::text
				  AND p.install_scope #>> '{Target,RelativePath}'=p.result_receipt #>> '{Observation,relative_path}'
				  AND p.install_scope #>> '{Target,RelativePath}'=?
			)`, id, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration,
				string(mustPublicationJSON(attempt.PreparedCandidate)), attempt.PreparedCandidate.OutputPath,
				attempt.PreparedCandidate.Result.Observation.RelativePath).Scan(ctx, &exact); err != nil || !exact {
				return errors.Join(ErrPreparedPublicationInstallPending, err)
			}
			if err := validatePublicationRewriteNamespace(ctx, tx, attempt, attempt.PreparedCandidate.Result.Observation.RelativePath); err != nil {
				return errors.Join(ErrPreparedPublicationInstallPending, err)
			}
		}
		if inspectionInput != nil {
			if claimErr != nil && !recoverableMissingSourceRepublishDelivery(attempt, *inspectionInput) {
				return errors.New("retry publication: source-republish recovery has no exact candidate evidence")
			}
			if claimErr == nil && riverJob.State != "missing" && riverJob.Attempt != claim.RiverAttempt {
				return errors.New("retry publication: terminal source-republish delivery does not match recovery claim")
			}
		}
		held := new(PublicationSourceHold)
		err = tx.NewSelect().Model(held).Where("operation_id=?", id).For("UPDATE").Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			held = nil
		} else if err != nil {
			return fmt.Errorf("retry publication: lock source hold: %w", err)
		} else if held.ApplicationAttempt != operation.Attempt || held.RiverJobID != *operation.RiverJobID || held.Epoch != attempt.Epoch {
			return errors.New("retry publication: source hold does not match the failed delivery")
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
		if _, err := tx.NewRaw(`DELETE FROM publication_execution_claim WHERE operation_id=?`, id).Exec(ctx); err != nil {
			return fmt.Errorf("retry publication: clear obsolete execution claim: %w", err)
		}
		if held != nil {
			if _, err := tx.NewRaw(releasePublicationHoldSQL, id).Exec(ctx); err != nil {
				return fmt.Errorf("retry publication: release previous source-hold identity: %w", err)
			}
		}
		if err := preserveScanPipelineOperationEnd(ctx, tx, operation); err != nil {
			return err
		}
		preparedCandidate := attempt.PreparedCandidate != nil
		if riverJob.State != "missing" && !riverJob.ArgsMatch {
			return errors.New("retry publication: original River delivery arguments do not match")
		}
		var jobID int64
		switch {
		case riverJob.State == "missing":
			retryInput, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil {
				return err
			}
			if retryInput.Audio != nil && (held == nil || !publicationSourceHoldMatchesFrozenAudio(*held, *retryInput.Audio)) {
				return errors.New("retry publication: missing delivery has no retained source hold")
			}
			jobID, err = insertMissingPublicationDelivery(ctx, tx, client, attempt)
			if err != nil {
				return err
			}
		case riverJob.Kind == (publication.AssetsArgs{}).Kind():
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
		case riverJob.Kind == (publication.TrackArgs{}).Kind():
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
			validQueue := riverJob.Queue == trackQueue || preparedCandidate && riverJob.Queue == publication.Queue ||
				trackInput.AudioUpgrade != nil && riverJob.Queue == publication.PreparationQueue
			if !validQueue {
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
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).
			Column("state", "stage", "safe_error", "started_at", "finished_at", "bytes_completed", "bytes_total", "river_job_id", "attempt", "updated_at").
			WherePK()); err != nil {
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
		if err := validateSourceAnalysisOwnership(ctx, tx, operation.ID); err != nil {
			return fmt.Errorf("retry publication: %w", err)
		}
		if err := validatePublicationOperationOwnership(ctx, tx, id); err != nil {
			return fmt.Errorf("retry publication: %w", err)
		}
		retried = operation
		return nil
	})
	if err != nil {
		return nil, err
	}
	return retried, nil
}

func retryOrdinaryPublicationInstallation(ctx context.Context, tx bun.Tx, client RiverInserter, operation *Operation, attempt *TrackPublicationAttempt) error {
	if operation.RiverJobID == nil {
		return ErrOrdinaryPublicationInstallPending
	}
	oldJobID := *operation.RiverJobID
	var minRiverAttempt int
	err := tx.NewRaw(`SELECT CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END
		FROM publication_ordinary_install_permit WHERE operation_id=? AND application_attempt=? AND position_id=?
		AND epoch=? AND candidate_generation=? AND COALESCE(recovery_river_job_id,river_job_id)=?`,
		operation.ID, operation.Attempt, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration,
		oldJobID).Scan(ctx, &minRiverAttempt)
	if err != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	var jobAttempt int
	var jobState string
	var jobQueue string
	var jobMatches bool
	err = tx.NewRaw(`SELECT attempt,state,queue,kind=? AND args=jsonb_build_object('operation_id', ?::text)
		FROM river_job WHERE id=? FOR UPDATE`, (publication.TrackArgs{}).Kind(), operation.ID.String(), oldJobID).
		Scan(ctx, &jobAttempt, &jobState, &jobQueue, &jobMatches)
	missing := errors.Is(err, sql.ErrNoRows)
	if !missing && (err != nil || !jobMatches || jobAttempt < minRiverAttempt ||
		(jobState != "cancelled" && jobState != "discarded" && jobState != "completed")) {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	var claim PublicationExecutionClaim
	err = tx.NewSelect().Model(&claim).Where("operation_id=? AND application_attempt=?", operation.ID, operation.Attempt).For("UPDATE").Scan(ctx)
	if err != nil || claim.RiverJobID != oldJobID || claim.RiverAttempt < minRiverAttempt ||
		(!missing && claim.RiverAttempt > jobAttempt) || claim.Epoch != attempt.Epoch ||
		claim.ClaimUUID == uuid.Nil || claim.BootUUID == uuid.Nil || claim.DeliveryToken == "" ||
		(claim.State != "executing" && claim.State != "quiescent") || (missing && claim.State != "quiescent") {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	oldGuard := PublicationDeliveryGuard{
		OperationID: operation.ID, ApplicationAttempt: operation.Attempt, RiverJobID: oldJobID,
		RiverAttempt: claim.RiverAttempt, Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration,
		ExpectedPositionID: attempt.PositionID,
	}
	record, err := readOrdinaryPublicationInstall(ctx, tx, oldGuard)
	if err != nil || record == nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	input, err := publicationExecutionInputs(attempt)
	if err != nil || !publicationAttemptReadyForTrackDelivery(attempt) || attempt.PreparedCandidate != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	if err := revalidateOrdinaryPublicationRetry(ctx, tx, attempt, input, record); err != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	queue, err := publicationTrackQueue(ctx, tx, operation.ID, attempt, input, false)
	if err != nil || !missing && jobQueue != queue {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	hold := new(PublicationSourceHold)
	err = tx.NewSelect().Model(hold).Where("operation_id=?", operation.ID).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) && input.Audio == nil {
		hold = nil
	} else if err != nil || hold.ApplicationAttempt != operation.Attempt || hold.RiverJobID != oldJobID ||
		hold.Epoch != attempt.Epoch || input.Audio == nil || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio) {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	if hold != nil && (!sameOptionalUUID(hold.ReceiptTrackSourceID, publicationReceiptTrackSourceID(input)) ||
		(hold.ReceiptTrackSourceID == nil) != (hold.ReceiptTrackID == nil)) {
		return ErrOrdinaryPublicationInstallPending
	}
	if err := preserveScanPipelineOperationEnd(ctx, tx, operation); err != nil {
		return err
	}
	if missing {
		inserted, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: operation.ID}, publication.TrackInsertOpts(queue))
		if err != nil || inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 || inserted.Job.ID == oldJobID {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		jobID := inserted.Job.ID
		result, err := tx.ExecContext(ctx, `UPDATE publication_ordinary_install_permit SET recovery_river_job_id=?
			WHERE operation_id=? AND token=? AND application_attempt=? AND position_id=? AND epoch=?
				AND candidate_generation=? AND COALESCE(recovery_river_job_id,river_job_id)=? AND receipt=?::jsonb`,
			jobID, operation.ID, record.Receipt.Token, operation.Attempt, attempt.PositionID, attempt.Epoch,
			attempt.CandidateGeneration, oldJobID, string(mustPublicationJSON(record)))
		if err != nil {
			return fmt.Errorf("rebind ordinary publication installation: %w", err)
		}
		if err := requireRowsAffected(result, 1, "rebind ordinary publication installation"); err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		// The claim and source hold have immediate composite FKs to the
		// operation's delivery. Move both through saved copies atomically.
		if hold != nil {
			if _, err := tx.ExecContext(ctx, releasePublicationHoldSQL, operation.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM publication_execution_claim WHERE operation_id=? AND application_attempt=?`,
			operation.ID, operation.Attempt); err != nil {
			return err
		}
		operation.RiverJobID = &jobID
	} else {
		retrier, ok := client.(RiverRetrier)
		if !ok {
			return ErrOrdinaryPublicationInstallPending
		}
		job, err := retrier.JobRetryTx(ctx, tx.Tx, oldJobID)
		if err != nil || job == nil || job.ID != oldJobID || string(job.State) != "available" {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
	}
	operation.State, operation.Stage = "running", "preparing"
	operation.SafeError, operation.FinishedAt = nil, nil
	if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &operation.UpdatedAt); err != nil {
		return err
	}
	if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "river_job_id", "updated_at").WherePK()); err != nil {
		return err
	}
	if missing {
		claim.RiverJobID, claim.RiverAttempt = *operation.RiverJobID, 1
		if _, err := tx.NewInsert().Model(&claim).Exec(ctx); err != nil {
			return err
		}
		if hold != nil {
			hold.RiverJobID = *operation.RiverJobID
			if _, err := tx.NewInsert().Model(hold).Exec(ctx); err != nil {
				return err
			}
		}
	}
	return validateSourceAnalysisOwnership(ctx, tx, operation.ID)
}

// A retry can only make the original receipt inspectable again. Check its
// database witnesses without treating the candidate as proof of a rename.
func revalidateOrdinaryPublicationRetry(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs, record *ordinaryPublicationInstallRecord) error {
	result := record.Receipt.Result
	target, err := publicationResultFileNode(attempt.NamespaceManifest, result.Observation.RelativePath)
	if err != nil {
		return err
	}
	if err := validatePublicationTargetNamespace(ctx, tx, attempt, target.CanonicalKey, target.RelativePath); err != nil {
		return err
	}
	endpoint := publicationInstallEndpoint{PositionID: attempt.PositionID, CanonicalKey: target.CanonicalKey, RelativePath: target.RelativePath}
	var previous *TrackPublication
	if old := record.Scope.Predecessor; old != nil {
		previous = new(TrackPublication)
		if err := tx.NewSelect().Model(previous).Where("position_id=?", old.PositionID).Scan(ctx); err != nil {
			return err
		}
	}
	scope, err := loadPublicationInstallScope(ctx, tx, attempt, endpoint, input, previous, record.Receipt.OutputRoot)
	if err != nil {
		return err
	}
	if !record.matchesPredecessor(scope) || !sameJSONValue(mustPublicationJSON(record.Scope), mustPublicationJSON(scope)) ||
		attempt.ExecutionStart != nil && (attempt.ExecutionStart.NativeResult == nil || !samePublicationPreparedResult(*attempt.ExecutionStart.NativeResult, result)) ||
		attempt.ManualRewriteStart != nil && !sameJSONValue(mustPublicationJSON(attempt.ManualRewriteStart.Candidate), mustPublicationJSON(result.InstalledOwnership.Identity)) ||
		attempt.SourceRepublishStart != nil && !sameJSONValue(mustPublicationJSON(attempt.SourceRepublishStart.Candidate), mustPublicationJSON(result.InstalledOwnership.Identity)) {
		return ErrPublicationAdmissionConflict
	}
	if input.SourceRepublish != nil || validAudioUpgradeExecution(input) {
		var authority PositionSourceAuthority
		if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
			return err
		}
		if previous == nil || (input.SourceRepublish != nil && !sourceRepublishCurrent(*previous, authority, input, attempt.Epoch)) ||
			(validAudioUpgradeExecution(input) && !audioUpgradeCurrent(*previous, authority, input, attempt.Epoch)) {
			return ErrPublicationAdmissionConflict
		}
	}
	return nil
}

// A missing job does not prove that a rename did or did not happen. Restore
// the route from the command and retain any prepared or exposed-file evidence.
func insertMissingPublicationDelivery(ctx context.Context, tx bun.Tx, client RiverInserter, attempt *TrackPublicationAttempt) (int64, error) {
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return 0, err
	}
	currentFirst := attempt.CurrentFirstScope != nil && publicationFirstAudioCandidateInput(attempt, input)
	var move bool
	if !currentFirst && input.Audio != nil && attempt.ExpectedGeneration == nil {
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=? AND predecessor_position_id<>position_id
		)`, attempt.OperationID).Scan(ctx, &move); err != nil {
			return 0, err
		}
	}
	if !currentFirst && !move && !validAudioUpgradeExecution(input) && !validProviderTagRewrite(input) &&
		!recoverableMissingSourceRepublishDelivery(attempt, input) && !recoverableMissingRewriteDelivery(attempt, input) {
		return 0, errors.New("retry publication: missing delivery has no recoverable publication grant")
	}
	if candidate := attempt.PreparedCandidate; candidate != nil &&
		(candidate.Validate() != nil || candidate.InputsDigest != PublicationPreparedCandidateInputsDigest(attempt)) {
		return 0, errors.New("retry publication: invalid prepared candidate receipt")
	}
	if attempt.PreparedCandidate != nil && !publicationAttemptReadyForTrackDelivery(attempt) {
		return 0, errors.New("retry publication: missing prepared lyrics for candidate installation")
	}
	if !publicationAttemptReadyForTrackDelivery(attempt) {
		inserted, err := client.InsertTx(ctx, tx.Tx, publication.AssetsArgs{OperationID: attempt.OperationID}, nil)
		if err != nil {
			return 0, fmt.Errorf("retry publication: recreate missing asset delivery: %w", err)
		}
		if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
			return 0, errors.New("retry publication: missing replacement asset delivery")
		}
		return inserted.Job.ID, nil
	}
	queue, err := publicationTrackQueue(ctx, tx, attempt.OperationID, attempt, input, attempt.PreparedCandidate != nil)
	if err != nil {
		return 0, err
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: attempt.OperationID}, publication.TrackInsertOpts(queue))
	if err != nil {
		return 0, fmt.Errorf("retry publication: recreate missing track delivery: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
		return 0, errors.New("retry publication: missing replacement track delivery")
	}
	return inserted.Job.ID, nil
}

// Replacement jobs retain the original rewrite witnesses. The worker, not
// the missing River row, determines whether the exact candidate was installed.
func recoverableMissingRewriteDelivery(attempt *TrackPublicationAttempt, admitted PublicationInputs) bool {
	if attempt.ResumeMode != PublicationResumeModePrepare || attempt.IntentKind != "rewrite" ||
		admitted.Rewrite == nil || attempt.ExpectedGeneration == nil ||
		*attempt.ExpectedGeneration != admitted.Rewrite.CurrentGeneration || attempt.PreparedCandidate != nil ||
		attempt.CurrentFirstScope != nil || attempt.ExecutionStart != nil || attempt.SourceRepublishStart != nil {
		return false
	}
	if admitted.AutomaticLyricsRetry != nil {
		return admitted.SupportsExecution() && attempt.ManualRewriteStart == nil &&
			(attempt.PreparedLyrics == nil || attempt.PreparedLyrics.Validate() == nil)
	}
	if !validManualRewriteExecution(admitted) {
		return false
	}
	if attempt.ManualRewriteStart == nil {
		return true
	}
	input, err := publicationExecutionInputs(attempt)
	return err == nil && validManualRewriteExecution(input) &&
		sameJSONValue(mustPublicationJSON(input.Rewrite), mustPublicationJSON(admitted.Rewrite)) &&
		sameJSONValue(mustPublicationJSON(input.ManualLyrics), mustPublicationJSON(admitted.ManualLyrics)) &&
		sameJSONValue(mustPublicationJSON(input.ManualCover), mustPublicationJSON(admitted.ManualCover))
}

func recoverableMissingSourceRepublishDelivery(attempt *TrackPublicationAttempt, admitted PublicationInputs) bool {
	if !validSourceRepublishPreparation(admitted) || admitted.SourceRepublish.OutputRoot == "" ||
		attempt.IntentKind != admitted.IntentKind || attempt.ExpectedGeneration == nil ||
		*attempt.ExpectedGeneration != admitted.SourceRepublish.Current.Generation ||
		admitted.SourceRepublish.SourceAuthority.PositionID != attempt.PositionID ||
		admitted.SourceRepublish.SourceAuthority.PublicationEpoch != attempt.Epoch {
		return false
	}
	if attempt.ResumeMode == PublicationResumeModePrepare && !sourceRepublishCandidateNeedsInspection(attempt) {
		// No exact candidate was recorded. Start reads current inputs under
		// the original command; the missing delivery is not an install grant.
		return attempt.SourceRepublishStart == nil || attempt.SourceRepublishStart.Candidate == nil
	}
	if attempt.ResumeMode != PublicationResumeModePrepare && attempt.ResumeMode != PublicationResumeModeInspectSourceRepublishTarget ||
		!sourceRepublishCandidateNeedsInspection(attempt) {
		return false
	}
	input, err := publicationExecutionInputs(attempt)
	return err == nil && validSourceRepublishPreparation(input) &&
		sameJSONValue(mustPublicationJSON(input.SourceRepublish.Current), mustPublicationJSON(admitted.SourceRepublish.Current)) &&
		input.SourceRepublish.Mode == admitted.SourceRepublish.Mode &&
		input.SourceRepublish.Association == admitted.SourceRepublish.Association &&
		input.SourceRepublish.SourceAuthority == admitted.SourceRepublish.SourceAuthority &&
		input.SourceRepublish.OutputRoot == admitted.SourceRepublish.OutputRoot &&
		input.Audio.AudioFacts.StreamIndex == admitted.Audio.AudioFacts.StreamIndex
}
