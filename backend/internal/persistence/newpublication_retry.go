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
	var released bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		operation := new(Operation)
		if err := tx.NewSelect().Model(operation).Where("id=?", id).Scan(ctx); err != nil {
			return fmt.Errorf("retry publication: read operation: %w", err)
		}
		if operation.Kind != "publish_track_v1" || operation.State != "failed" {
			return errors.New("retry publication: only a failed publication can be retried")
		}
		previous := *operation
		snapshot, err := readPublicationRetrySnapshot(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("retry publication: read frozen attempt: %w", err)
		}
		attempt := snapshot.TrackPublicationAttempt
		positionID, epoch := attempt.PositionID, attempt.Epoch
		var currentEpoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &currentEpoch); err != nil {
			return fmt.Errorf("retry publication: read namespace epoch: %w", err)
		}
		if currentEpoch != epoch {
			return errors.New("retry publication: output namespace changed since admission")
		}
		if (attempt.IntentKind != "audio" && attempt.IntentKind != "rewrite") ||
			len(attempt.FrozenInputs) == 0 || len(attempt.NamespaceManifest) == 0 {
			return errors.New("retry publication: failed attempt is not a retryable simple publication")
		}
		preparedPending := snapshot.PreparedSnapshot != ""
		var currentGeneration *uuid.UUID
		readErr := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, positionID).Scan(ctx, &currentGeneration)
		if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
			return fmt.Errorf("retry publication: read current publication generation: %w", readErr)
		}
		if !sameOptionalUUID(currentGeneration, attempt.ExpectedGeneration) {
			return errors.New("retry publication: current publication generation changed")
		}
		if snapshot.OrdinarySnapshot != "" {
			// Keep the native permit on the same application attempt. Only
			// rebind a missing delivery when the old writer proved quiescent.
			if err := retryOrdinaryPublicationInstallation(ctx, tx, client, operation, snapshot); err != nil {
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

		riverJob, err := readPublicationRetryJob(ctx, tx, id, *operation.RiverJobID)
		if err != nil {
			return fmt.Errorf("retry publication: read previous River job: %w", err)
		}
		if riverJob.State != "missing" && !riverJob.terminal() {
			return errors.New("retry publication: previous River job is not terminal")
		}
		if riverJob.State != "missing" && !riverJob.ArgsMatch {
			return errors.New("retry publication: original River delivery arguments do not match")
		}
		claim, err := readPublicationRetryClaim(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("retry publication: read previous execution claim: %w", err)
		}
		hasClaim := claim.RetrySnapshot != ""
		if hasClaim && !claim.quiescentFor(operation.Attempt, epoch, riverJob) {
			if preparedPending {
				return ErrPreparedPublicationInstallPending
			}
			return errors.New("retry publication: previous publication writer is not proved quiescent for this delivery")
		}
		if preparedPending {
			if !hasClaim || attempt.PreparedCandidate == nil || attempt.PreparedCandidate.Validate() != nil ||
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
				  AND p.application_attempt<=? AND p.token<>? AND to_jsonb(p)=?::jsonb
				  AND p.native_authorized AND p.candidate_receipt=?::jsonb
				  AND p.install_scope->>'Root'=? AND p.install_scope #>> '{Target,PositionID}'=p.position_id::text
				  AND p.install_scope #>> '{Target,RelativePath}'=p.result_receipt #>> '{Observation,relative_path}'
				  AND p.install_scope #>> '{Target,RelativePath}'=?
			)`, id, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration, operation.Attempt, uuid.Nil, snapshot.PreparedSnapshot,
				string(mustPublicationJSON(attempt.PreparedCandidate)), attempt.PreparedCandidate.OutputPath,
				attempt.PreparedCandidate.Result.Observation.RelativePath).Scan(ctx, &exact); err != nil || !exact {
				return errors.Join(ErrPreparedPublicationInstallPending, err)
			}
			if err := checkPublicationRewriteNamespace(ctx, tx, attempt, attempt.PreparedCandidate.Result.Observation.RelativePath); err != nil {
				return errors.Join(ErrPreparedPublicationInstallPending, err)
			}
			snapshot.outputRoot = attempt.PreparedCandidate.OutputPath
		}
		if inspectionInput != nil {
			if !hasClaim && !recoverableMissingSourceRepublishDelivery(attempt, *inspectionInput) {
				return errors.New("retry publication: source-republish recovery has no exact candidate evidence")
			}
			if hasClaim && riverJob.State != "missing" && riverJob.Attempt != claim.RiverAttempt {
				return errors.New("retry publication: terminal source-republish delivery does not match recovery claim")
			}
		}
		held, err := readPublicationRetryHold(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("retry publication: read source hold: %w", err)
		}
		if held != nil && (held.ApplicationAttempt != operation.Attempt || held.RiverJobID != *operation.RiverJobID || held.Epoch != attempt.Epoch) {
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
		if !preparedPending && held == nil && attempt.IntentKind == "rewrite" {
			released, err = snapshot.releaseStaleLyricsRetry(ctx, tx, operation, riverJob, claim)
			if err != nil || released {
				return err
			}
		}
		preparedCandidate := attempt.PreparedCandidate != nil
		var jobID int64
		switch {
		case riverJob.State == "missing":
			retryInput, err := DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil {
				return err
			}
			if retryInput.Audio != nil && (held == nil || !publicationSourceHoldMatchesFrozenAudio(held.PublicationSourceHold, *retryInput.Audio)) {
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
				if result == nil || result.Job == nil || result.Job.ID <= 0 {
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
			if preparedPending {
				validQueue = riverJob.Queue == publication.Queue
			}
			if !validQueue {
				return errors.New("retry publication: original track delivery has an unexpected queue")
			}
		default:
			return errors.New("retry publication: original River delivery has an unexpected kind")
		}
		rearm := jobID == 0
		if rearm {
			jobID = riverJob.ID
		} else if jobID == riverJob.ID {
			return errors.New("retry publication: replacement River job reused the previous identity")
		}
		if err := snapshot.queue(ctx, tx); err != nil {
			return err
		}
		if err := claim.delete(ctx, tx); err != nil {
			return err
		}
		moveHold := !preparedPending || !rearm
		if moveHold {
			if err := held.delete(ctx, tx); err != nil {
				return err
			}
		}
		operation.State = "queued"
		operation.Stage = "queued"
		operation.SafeError = nil
		operation.StartedAt = nil
		operation.FinishedAt = nil
		operation.BytesCompleted = 0
		operation.BytesTotal = nil
		operation.RiverJobID = &jobID
		if !preparedPending {
			operation.Attempt++
		}
		if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &operation.UpdatedAt); err != nil {
			return fmt.Errorf("retry publication: read database clock: %w", err)
		}
		remainingHold := held
		if moveHold {
			remainingHold = nil
		}
		columns := []string{"state", "stage", "safe_error", "started_at", "finished_at", "bytes_completed", "bytes_total", "updated_at"}
		if !preparedPending {
			columns = append(columns, "attempt")
		}
		if !rearm {
			columns = append(columns, "river_job_id")
		}
		if err := snapshot.updateOperation(ctx, tx, previous, operation, riverJob, publicationRetryClaim{}, remainingHold, columns...); err != nil {
			return err
		}
		if rearm {
			if err := riverJob.rearm(ctx, tx, id); err != nil {
				return err
			}
		}
		if moveHold {
			if err := held.transfer(ctx, tx, operation); err != nil {
				return err
			}
		}
		if err := preserveScanPipelineOperationEnd(ctx, tx, &previous); err != nil {
			return err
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
	// Commit retirement before reporting that this frozen request cannot run.
	if released {
		return nil, ErrPublicationAdmissionConflict
	}
	return retried, nil
}

func (claim publicationRetryClaim) quiescentFor(applicationAttempt int, epoch uuid.UUID, riverJob publicationRetryJob) bool {
	if claim.State != "quiescent" || claim.ApplicationAttempt != applicationAttempt ||
		claim.RiverJobID != riverJob.ID || claim.Epoch != epoch ||
		claim.RiverAttempt <= 0 || claim.ClaimUUID == uuid.Nil || claim.BootUUID == uuid.Nil || claim.DeliveryToken == "" {
		return false
	}
	return riverJob.State == "missing" || riverJob.Kind == (publication.TrackArgs{}).Kind() &&
		(claim.RiverAttempt < riverJob.Attempt ||
			claim.RiverAttempt == riverJob.Attempt && samePublicationExecutionTime(claim.RiverAttemptedAt, riverJob.AttemptedAt))
}

func retryOrdinaryPublicationInstallation(ctx context.Context, tx bun.Tx, client RiverInserter, operation *Operation, snapshot *publicationRetrySnapshot) error {
	if operation.RiverJobID == nil || snapshot.PreparedSnapshot != "" {
		return ErrOrdinaryPublicationInstallPending
	}
	previous := *operation
	attempt := snapshot.TrackPublicationAttempt
	oldJobID := *operation.RiverJobID
	var minRiverAttempt int
	var capturedReceipt string
	err := tx.NewRaw(`SELECT CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END,receipt::text
		FROM publication_ordinary_install_permit p WHERE operation_id=? AND application_attempt=? AND position_id=?
		AND epoch=? AND candidate_generation=? AND COALESCE(recovery_river_job_id,river_job_id)=? AND to_jsonb(p)=?::jsonb`,
		operation.ID, operation.Attempt, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration,
		oldJobID, snapshot.OrdinarySnapshot).Scan(ctx, &minRiverAttempt, &capturedReceipt)
	if err != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	job, err := readPublicationRetryJob(ctx, tx, operation.ID, oldJobID)
	missing := job.State == "missing"
	if err != nil || !missing && (!job.ArgsMatch || job.Kind != (publication.TrackArgs{}).Kind() ||
		job.Attempt < minRiverAttempt || !job.terminal()) {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	claim, err := readPublicationRetryClaim(ctx, tx, operation.ID)
	if err != nil || claim.ApplicationAttempt != operation.Attempt || claim.RiverJobID != oldJobID || claim.RiverAttempt < minRiverAttempt ||
		!missing && (claim.RiverAttempt > job.Attempt ||
			claim.RiverAttempt == job.Attempt && !samePublicationExecutionTime(claim.RiverAttemptedAt, job.AttemptedAt)) || claim.Epoch != attempt.Epoch ||
		claim.ClaimUUID == uuid.Nil || claim.BootUUID == uuid.Nil || claim.DeliveryToken == "" ||
		claim.State != "quiescent" {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	oldGuard := PublicationDeliveryGuard{
		OperationID: operation.ID, ApplicationAttempt: operation.Attempt, RiverJobID: oldJobID,
		RiverAttempt: claim.RiverAttempt, Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration,
		ExpectedPositionID: attempt.PositionID,
	}
	record, err := readOrdinaryPublicationInstall(ctx, tx, oldGuard)
	if err != nil || record == nil || !sameJSONValue(mustPublicationJSON(record), []byte(capturedReceipt)) {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	input, err := publicationExecutionInputs(attempt)
	if err != nil || !publicationAttemptReadyForTrackDelivery(attempt) || attempt.PreparedCandidate != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	if err := revalidateOrdinaryPublicationRetry(ctx, tx, snapshot, input, record); err != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	queue, err := publicationTrackQueue(ctx, tx, operation.ID, attempt, input, false)
	if err != nil || !missing && job.Queue != queue {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	hold, err := readPublicationRetryHold(ctx, tx, operation.ID)
	if err != nil || (hold == nil) != (input.Audio == nil) ||
		hold != nil && (hold.ApplicationAttempt != operation.Attempt || hold.RiverJobID != oldJobID ||
			hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(hold.PublicationSourceHold, *input.Audio)) {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	if hold != nil && (!sameOptionalUUID(hold.ReceiptTrackSourceID, publicationReceiptTrackSourceID(input)) ||
		(hold.ReceiptTrackSourceID == nil) != (hold.ReceiptTrackID == nil)) {
		return ErrOrdinaryPublicationInstallPending
	}
	remainingClaim, remainingHold := claim, hold
	if missing {
		inserted, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: operation.ID}, publication.TrackInsertOpts(queue))
		if err != nil || inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 || inserted.Job.ID == oldJobID {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		jobID := inserted.Job.ID
		err = tx.NewRaw(`UPDATE publication_ordinary_install_permit p SET recovery_river_job_id=?
			WHERE operation_id=? AND token=? AND to_jsonb(p)=?::jsonb RETURNING to_jsonb(p)::text`,
			jobID, operation.ID, record.Receipt.Token, snapshot.OrdinarySnapshot).Scan(ctx, &snapshot.OrdinarySnapshot)
		if err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		// The claim and source hold have immediate composite FKs to the
		// operation's delivery. Move both through saved copies atomically.
		if err := claim.delete(ctx, tx); err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		if err := hold.delete(ctx, tx); err != nil {
			return err
		}
		remainingClaim, remainingHold = publicationRetryClaim{}, nil
		operation.RiverJobID = &jobID
	}
	operation.State, operation.Stage = "running", "preparing"
	operation.SafeError, operation.FinishedAt = nil, nil
	if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &operation.UpdatedAt); err != nil {
		return err
	}
	columns := []string{"state", "stage", "safe_error", "finished_at", "updated_at"}
	if missing {
		columns = append(columns, "river_job_id")
	}
	if err := snapshot.updateOperation(ctx, tx, previous, operation, job, remainingClaim, remainingHold, columns...); err != nil {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	if !missing {
		if err := job.rearm(ctx, tx, operation.ID); err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
	}
	if missing {
		claim.RiverJobID, claim.RiverAttempt, claim.RiverAttemptedAt = *operation.RiverJobID, 1, nil
		result, err := tx.NewInsert().Model(&claim.PublicationExecutionClaim).On("CONFLICT DO NOTHING").Exec(ctx)
		if err := publicationRetryWrite(result, err, 1, "transfer exact quiescent publication claim"); err != nil {
			return err
		}
		if err := hold.transfer(ctx, tx, operation); err != nil {
			return err
		}
	}
	if err := preserveScanPipelineOperationEnd(ctx, tx, &previous); err != nil {
		return err
	}
	return validateSourceAnalysisOwnership(ctx, tx, operation.ID)
}

// A retry can only make the original receipt inspectable again. Check its
// database witnesses without treating the candidate as proof of a rename.
func revalidateOrdinaryPublicationRetry(ctx context.Context, tx bun.Tx, snapshot *publicationRetrySnapshot, input PublicationInputs, record *ordinaryPublicationInstallRecord) error {
	attempt := snapshot.TrackPublicationAttempt
	result := record.Receipt.Result
	target, err := publicationResultFileNode(attempt.NamespaceManifest, result.Observation.RelativePath)
	if err != nil {
		return err
	}
	if err := checkPublicationTargetNamespace(ctx, tx, attempt, target.CanonicalKey, target.RelativePath); err != nil {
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
	scope, err := readPublicationRetryInstallScope(ctx, tx, attempt, endpoint, input, previous, record.Receipt.OutputRoot)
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
	snapshot.outputRoot, snapshot.predecessor = scope.Root, previous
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
		attempt.CurrentFirstScope != nil || attempt.SourceRepublishStart != nil ||
		attempt.ExecutionStart != nil && (admitted.AutomaticLyricsRetry == nil || attempt.ExecutionStart.NativeResult != nil) {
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
		input.SourceRepublish.SourceAuthority.equal(admitted.SourceRepublish.SourceAuthority) &&
		input.SourceRepublish.OutputRoot == admitted.SourceRepublish.OutputRoot &&
		input.Audio.AudioFacts.StreamIndex == admitted.Audio.AudioFacts.StreamIndex
}
